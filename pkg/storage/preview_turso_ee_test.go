//go:build ee

package storage_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/joho/godotenv"

	ee_storage "github.com/simonlewi/levelmix-enterprise/storage"
	"github.com/simonlewi/levelmix/pkg/storage"
)

// TestPreviewStorageTurso checks the preview storage methods against the DEV Turso
// database from the repo's .env.dev. It refuses any URL without "-dev".
//
//	go test -tags ee ./pkg/storage/
func TestPreviewStorageTurso(t *testing.T) {
	if err := godotenv.Overload("../../.env.dev"); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("load .env.dev: %v", err)
	}
	url, token := os.Getenv("TURSO_DB_URL"), os.Getenv("TURSO_AUTH_TOKEN")
	if url == "" || token == "" {
		t.Skip("no dev Turso credentials (.env.dev)")
	}
	if !strings.Contains(url, "-dev") {
		t.Fatalf("refusing to run against non-dev database")
	}
	ts, err := ee_storage.NewTursoStorage(url, token)
	if err != nil {
		t.Fatalf("open dev DB: %v", err)
	}
	db, err := sql.Open("libsql", url+"?authToken="+token)
	if err != nil {
		t.Fatalf("open dev DB: %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	userID := uuid.NewString()
	now := time.Now()
	if err := ts.CreateUser(ctx, &storage.User{
		ID: userID, Email: "preview-test-" + userID + "@example.invalid",
		AuthProvider: "email", SubscriptionTier: 1, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	var fileIDs []string
	t.Cleanup(func() {
		for _, f := range fileIDs {
			db.Exec(`DELETE FROM processing_jobs WHERE audio_file_id = ?`, f)
			db.Exec(`DELETE FROM audio_files WHERE id = ?`, f)
		}
		db.Exec(`DELETE FROM credit_ledger WHERE user_id = ?`, userID)
		db.Exec(`DELETE FROM credit_accounts WHERE user_id = ?`, userID)
		if err := ts.DeleteUser(ctx, userID); err != nil {
			t.Errorf("cleanup user: %v", err)
		}
	})

	// newPreview creates a file of durationSec and a preview job on it created at createdAt.
	newPreview := func(t *testing.T, durationSec int, status string, createdAt time.Time) *storage.ProcessingJob {
		t.Helper()
		fileID := uuid.NewString()
		uid := userID
		if err := ts.CreateAudioFile(ctx, &storage.AudioFile{
			ID: fileID, UserID: &uid, OriginalFilename: "t.wav", FileSize: 2048,
			Format: "wav", Status: "uploaded", LUFSTarget: -14, CreatedAt: createdAt,
		}); err != nil {
			t.Fatalf("CreateAudioFile: %v", err)
		}
		fileIDs = append(fileIDs, fileID)
		if err := ts.UpdateAudioFileDuration(ctx, fileID, durationSec); err != nil {
			t.Fatalf("UpdateAudioFileDuration: %v", err)
		}
		lufs := -14.0
		job := &storage.ProcessingJob{
			ID: uuid.NewString(), AudioFileID: fileID, UserID: userID, Status: status,
			TargetLUFS: &lufs, CreatedAt: createdAt,
			IsPreview: true, Preset: "streaming", ProcessingMode: "precise", NoiseReduction: true,
		}
		if err := ts.CreateJob(ctx, job); err != nil {
			t.Fatalf("CreateJob: %v", err)
		}
		return job
	}
	ids := func(jobs []*storage.ProcessingJob) map[string]bool {
		m := map[string]bool{}
		for _, j := range jobs {
			m[j.ID] = true
		}
		return m
	}

	t.Run("create, ready and read back", func(t *testing.T) {
		job := newPreview(t, 200, "completed", now)
		got, err := ts.GetJob(ctx, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !got.IsPreview || got.Preset != "streaming" || got.ProcessingMode != "precise" || !got.NoiseReduction {
			t.Fatalf("preview fields = %+v", got)
		}
		if got.UnlockedAt != nil || got.PreviewExpiresAt != nil || got.DecodedDurationSeconds != nil {
			t.Fatalf("new job has unlock/expiry/decoded set: %+v", got)
		}

		expires := now.Add(2 * time.Hour)
		if err := ts.SetPreviewReady(ctx, job.ID, 203, expires); err != nil {
			t.Fatal(err)
		}
		// UpdateJob must not clear what SetPreviewReady wrote.
		got.Status = "completed"
		if err := ts.UpdateJob(ctx, got); err != nil {
			t.Fatal(err)
		}
		got, err = ts.GetJobByFileID(ctx, job.AudioFileID)
		if err != nil {
			t.Fatal(err)
		}
		if got.DecodedDurationSeconds == nil || *got.DecodedDurationSeconds != 203 {
			t.Fatalf("decoded = %v", got.DecodedDurationSeconds)
		}
		if got.PreviewExpiresAt == nil || got.PreviewExpiresAt.Sub(expires).Abs() > time.Second {
			t.Fatalf("expires = %v, want %v", got.PreviewExpiresAt, expires)
		}

		jobs, err := ts.GetUserJobs(ctx, userID, 50, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, j := range jobs {
			if j.ID == job.ID && (!j.IsPreview || j.Preset != "streaming") {
				t.Fatalf("GetUserJobs preview fields = %+v", j)
			}
		}
	})

	t.Run("unlock once", func(t *testing.T) {
		job := newPreview(t, 60, "completed", now)
		ok, err := ts.MarkUnlocked(ctx, job.ID, "credits", now)
		if err != nil || !ok {
			t.Fatalf("first MarkUnlocked = %v, %v; want true", ok, err)
		}
		ok, err = ts.MarkUnlocked(ctx, job.ID, "subscription", now)
		if err != nil || ok {
			t.Fatalf("second MarkUnlocked = %v, %v; want false", ok, err)
		}
		got, err := ts.GetJob(ctx, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.UnlockedAt == nil || got.BillingSource != "credits" {
			t.Fatalf("unlocked=%v source=%q", got.UnlockedAt, got.BillingSource)
		}
		// A paid job is never expired.
		if ok, err := ts.ExpirePreview(ctx, job.ID); err != nil || ok {
			t.Fatalf("ExpirePreview on unlocked = %v, %v; want false", ok, err)
		}
		if got, _ := ts.GetJob(ctx, job.ID); got.Status != "completed" {
			t.Fatalf("unlocked job status = %q", got.Status)
		}
	})

	t.Run("expired or unfinished preview cannot be unlocked", func(t *testing.T) {
		job := newPreview(t, 60, "completed", now)
		if ok, err := ts.ExpirePreview(ctx, job.ID); err != nil || !ok {
			t.Fatalf("ExpirePreview = %v, %v; want true", ok, err)
		}
		if ok, err := ts.MarkUnlocked(ctx, job.ID, "credits", now); err != nil || ok {
			t.Fatalf("MarkUnlocked on expired = %v, %v; want false", ok, err)
		}
		running := newPreview(t, 60, "processing", now)
		if ok, err := ts.MarkUnlocked(ctx, running.ID, "credits", now); err != nil || ok {
			t.Fatalf("MarkUnlocked on processing = %v, %v; want false", ok, err)
		}
	})

	t.Run("pending, budget and expiry", func(t *testing.T) {
		// Timestamps in another zone must compare correctly against UTC.
		plus5 := time.FixedZone("+05", 5*3600)
		old := newPreview(t, 1000, "completed", now.Add(-25*time.Hour).In(plus5))
		queued := newPreview(t, 300, "queued", now.Add(-time.Hour).In(plus5))
		ready := newPreview(t, 400, "completed", now.Add(-30*time.Minute))
		failed := newPreview(t, 500, "failed", now.Add(-20*time.Minute))
		paid := newPreview(t, 700, "completed", now.Add(-10*time.Minute))
		if _, err := ts.MarkUnlocked(ctx, paid.ID, "credits", now); err != nil {
			t.Fatal(err)
		}

		pending, err := ts.ListPendingPreviews(ctx, userID)
		if err != nil {
			t.Fatal(err)
		}
		got := ids(pending)
		for _, j := range []*storage.ProcessingJob{old, queued, ready} {
			if !got[j.ID] {
				t.Errorf("pending is missing %s", j.ID)
			}
		}
		if got[failed.ID] || got[paid.ID] {
			t.Errorf("pending includes a failed or unlocked job")
		}
		// Oldest first.
		pos := map[string]int{}
		for i, j := range pending {
			pos[j.ID] = i
		}
		if !(pos[old.ID] < pos[queued.ID] && pos[queued.ID] < pos[ready.ID]) {
			t.Errorf("pending not oldest first: %v", pos)
		}

		// Last 24 h, not unlocked: queued 300 + ready 400 + failed 500, plus 200 and 60+60
		// from the earlier subtests (expired and processing count too). old and paid are out.
		secs, err := ts.PreviewSecondsSince(ctx, userID, now.Add(-24*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		if want := 300 + 400 + 500 + 200 + 60 + 60; secs != want {
			t.Errorf("PreviewSecondsSince = %d, want %d", secs, want)
		}

		if err := ts.SetPreviewReady(ctx, ready.ID, 400, now.Add(-time.Minute).In(plus5)); err != nil {
			t.Fatal(err)
		}
		if err := ts.SetPreviewReady(ctx, old.ID, 1000, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := ts.SetPreviewReady(ctx, paid.ID, 700, now.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		// failed was last updated 20 min ago; oldFailed 3 h ago (UTC, as the driver's
		// CURRENT_TIMESTAMP default writes it).
		oldFailed := newPreview(t, 100, "failed", now.Add(-3*time.Hour))
		if _, err := db.Exec(`UPDATE processing_jobs SET updated_at = ? WHERE id = ?`,
			now.Add(-3*time.Hour).UTC().Format("2006-01-02 15:04:05"), oldFailed.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE processing_jobs SET updated_at = ? WHERE id = ?`,
			now.Add(-20*time.Minute).In(plus5), failed.ID); err != nil {
			t.Fatal(err)
		}
		expired, err := ts.ListExpiredPreviews(ctx, now, now.Add(-2*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		got = ids(expired)
		if !got[ready.ID] || !got[oldFailed.ID] {
			t.Errorf("expired preview or old failed preview not listed")
		}
		if got[old.ID] || got[paid.ID] || got[queued.ID] || got[failed.ID] {
			t.Errorf("listed a preview that is not expired, is unlocked, not ready or failed recently")
		}
	})

	t.Run("has purchase", func(t *testing.T) {
		has, err := ts.HasPurchase(ctx, userID)
		if err != nil || has {
			t.Fatalf("HasPurchase before = %v, %v", has, err)
		}
		if _, _, err := ts.ApplyEntry(ctx, storage.CreditEntry{
			UserID: userID, DeltaUnits: 7200, Kind: "purchase",
			IdempotencyKey: "test-purchase:" + userID,
		}); err != nil {
			t.Fatal(err)
		}
		has, err = ts.HasPurchase(ctx, userID)
		if err != nil || !has {
			t.Fatalf("HasPurchase after = %v, %v", has, err)
		}
	})
}
