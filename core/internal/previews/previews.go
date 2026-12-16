// Package previews holds the rules for unpaid previews (PREVIEW_ENABLED): who may
// preview what, and deleting previews that were replaced, logged out of or expired.
package previews

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"time"

	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"

	"github.com/simonlewi/levelmix/core/internal/audio"
	"github.com/simonlewi/levelmix/core/internal/credits"
	"github.com/simonlewi/levelmix/pkg/storage"
)

const (
	// MaxPendingPreviews is how many unpaid previews a user may hold at once. Starting
	// one more replaces the oldest.
	MaxPendingPreviews = 1

	// DailyBudgetSeconds is how much audio a non-paying user may preview per rolling 24 h.
	DailyBudgetSeconds = 3 * 3600

	// Size caps for non-paying users. Paying users get credits.MaxCreditFileBytes.
	MaxMP3Bytes      = int64(300 * 1024 * 1024)
	MaxLosslessBytes = int64(2560 * 1024 * 1024) // 2.5 GB: a 2 h 24-bit/48 kHz stereo WAV fits

	// TypeExpire is the Asynq task that deletes expired previews.
	TypeExpire = "previews:expire"

	// cancelFlagTTL outlives the slowest upload and preview build of a running job.
	cancelFlagTTL = time.Hour
)

// ErrBudget is returned when a non-paying user's 24 h preview budget is used up.
var ErrBudget = errors.New("You can preview up to 3 hours of audio per day. Buy credits to preview more.")

// Purchases says whether a user ever bought credits.
type Purchases interface {
	HasPurchase(ctx context.Context, userID string) (bool, error)
}

type Manager struct {
	files     storage.AudioStorage
	meta      storage.MetadataStorage
	purchases Purchases
	cancel    func(ctx context.Context, fileID string) // stops a running job in the worker
	now       func() time.Time
}

// NewManager returns a Manager. rdb sets the worker's cancel flag for jobs that are
// still running; the worker itself passes nil (it only deletes finished previews).
func NewManager(files storage.AudioStorage, meta storage.MetadataStorage, purchases Purchases, rdb *redis.Client) *Manager {
	m := &Manager{files: files, meta: meta, purchases: purchases, now: time.Now}
	m.cancel = func(ctx context.Context, fileID string) {
		if rdb == nil {
			return
		}
		if err := rdb.Set(ctx, "cancel:"+fileID, "true", cancelFlagTTL).Err(); err != nil {
			log.Printf("[WARN] previews: cancel flag for file %s: %v", fileID, err)
		}
	}
	return m
}

// IsPaying reports whether user has bought credits or is on a paid tier.
func (m *Manager) IsPaying(ctx context.Context, user *storage.User) (bool, error) {
	if user.SubscriptionTier >= 2 {
		return true, nil
	}
	return m.purchases.HasPurchase(ctx, user.ID)
}

// FileError checks a file's format and size against the preview caps.
func FileError(filename string, size int64, paying bool) error {
	if size < 1024 {
		return fmt.Errorf("file too small (min 1KB)")
	}
	if len(filename) > 255 {
		return fmt.Errorf("Filename too long (max 255 characters)")
	}
	format := strings.ToLower(strings.TrimPrefix(filepath.Ext(filename), "."))
	if format != "mp3" && format != "wav" && format != "flac" {
		return fmt.Errorf("Only MP3, WAV, and FLAC files are supported")
	}
	switch {
	case paying:
		if size > credits.MaxCreditFileBytes {
			return fmt.Errorf("file too large (max 5GB)")
		}
	case format == "mp3":
		if size > MaxMP3Bytes {
			return fmt.Errorf("MP3 files up to 300MB can be previewed. Buy credits to preview larger files.")
		}
	default:
		if size > MaxLosslessBytes {
			return fmt.Errorf("WAV and FLAC files up to 2.5GB can be previewed. Buy credits to preview larger files.")
		}
	}
	return nil
}

// CheckBudget returns ErrBudget when previewing seconds more would take a non-paying
// user over DailyBudgetSeconds in the last 24 h.
func (m *Manager) CheckBudget(ctx context.Context, userID string, seconds int) error {
	used, err := m.meta.PreviewSecondsSince(ctx, userID, m.now().Add(-24*time.Hour))
	if err != nil {
		return fmt.Errorf("preview budget: %w", err)
	}
	if used+seconds > DailyBudgetSeconds {
		log.Printf("previews: user %s over daily budget (%ds used, %ds more)", userID, used, seconds)
		return ErrBudget
	}
	return nil
}

// MakeRoom deletes the user's oldest pending previews until one more fits under
// MaxPendingPreviews.
func (m *Manager) MakeRoom(ctx context.Context, userID string) error {
	pending, err := m.meta.ListPendingPreviews(ctx, userID)
	if err != nil {
		return fmt.Errorf("list pending previews: %w", err)
	}
	for i := 0; i <= len(pending)-MaxPendingPreviews; i++ {
		if err := m.Delete(ctx, pending[i]); err != nil {
			return err
		}
	}
	return nil
}

// DeletePending deletes all of the user's pending previews (logout). Errors are logged.
func (m *Manager) DeletePending(ctx context.Context, userID string) {
	pending, err := m.meta.ListPendingPreviews(ctx, userID)
	if err != nil {
		log.Printf("[ERROR] previews: list pending for user %s: %v", userID, err)
		return
	}
	for _, job := range pending {
		if err := m.Delete(ctx, job); err != nil {
			log.Printf("[ERROR] previews: delete job %s: %v", job.ID, err)
		}
	}
}

// Delete removes an unpaid preview: it stops the worker if the job still runs, marks
// job and file expired, and deletes the upload, the processed file and the preview
// files. The rows stay for the 24 h budget and support. Paid jobs are never touched,
// and running it twice is harmless.
func (m *Manager) Delete(ctx context.Context, job *storage.ProcessingJob) error {
	return m.remove(ctx, job, false)
}

// DeleteOutputs is Delete without touching the upload or the file's status: the file
// is processed again with another preset.
func (m *Manager) DeleteOutputs(ctx context.Context, job *storage.ProcessingJob) error {
	return m.remove(ctx, job, true)
}

func (m *Manager) remove(ctx context.Context, job *storage.ProcessingJob, keepUpload bool) error {
	// Expire first: once expired the job can no longer be unlocked, and if it was
	// unlocked a moment ago this refuses and nothing is deleted.
	ok, err := m.meta.ExpirePreview(ctx, job.ID)
	if err != nil {
		return fmt.Errorf("expire preview %s: %w", job.ID, err)
	}
	if !ok {
		return nil
	}
	if job.Status == "queued" || job.Status == "processing" {
		m.cancel(ctx, job.AudioFileID)
	}

	file, err := m.meta.GetAudioFile(ctx, job.AudioFileID)
	if err != nil {
		return fmt.Errorf("load file %s: %w", job.AudioFileID, err)
	}
	keys := audio.PreviewKeys(job.AudioFileID, job.ID)
	keys = append(keys, m.files.GetProcessedKey(file.ID, file.Format))
	if job.OutputFormat != "" && !strings.EqualFold(job.OutputFormat, file.Format) {
		keys = append(keys, m.files.GetProcessedKey(file.ID, job.OutputFormat))
	}
	if !keepUpload {
		keys = append(keys, m.files.GetUploadKey(file.ID, file.Format))
	}
	var firstErr error
	for _, k := range keys {
		if err := m.files.Delete(ctx, k); err != nil {
			log.Printf("[WARN] previews: delete %s: %v", k, err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	if !keepUpload {
		if err := m.meta.UpdateStatus(ctx, file.ID, "expired"); err != nil {
			log.Printf("[WARN] previews: mark file %s expired: %v", file.ID, err)
		}
	}
	log.Printf("[INFO] previews: deleted preview job %s (file %s, upload kept: %v)", job.ID, file.ID, keepUpload)
	return firstErr
}

// Expire deletes every preview whose time is up: ready ones past preview_expires_at,
// and failed ones (whose upload would otherwise wait for the 30-day lifecycle) after
// audio.PreviewTTL. One failure does not stop the others.
func (m *Manager) Expire(ctx context.Context) (int, error) {
	now := m.now()
	jobs, err := m.meta.ListExpiredPreviews(ctx, now, now.Add(-audio.PreviewTTL))
	if err != nil {
		return 0, fmt.Errorf("list expired previews: %w", err)
	}
	deleted := 0
	for _, job := range jobs {
		if err := m.Delete(ctx, job); err != nil {
			log.Printf("[ERROR] previews: expire job %s: %v", job.ID, err)
			continue
		}
		deleted++
	}
	return deleted, nil
}

// HandleExpireTask is the Asynq handler for TypeExpire.
func (m *Manager) HandleExpireTask(ctx context.Context, _ *asynq.Task) error {
	n, err := m.Expire(ctx)
	if n > 0 {
		log.Printf("[INFO] previews: expired %d preview(s)", n)
	}
	return err
}
