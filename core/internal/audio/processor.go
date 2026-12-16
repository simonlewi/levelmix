package audio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
	"github.com/simonlewi/levelmix/core/internal/credits"
	"github.com/simonlewi/levelmix/pkg/storage"
)

type Processor struct {
	audioStorage    storage.AudioStorage
	metadataStorage storage.MetadataStorage
	redisClient     *redis.Client
	mu              sync.Mutex

	// refundCredits releases a credit-paid job's reservation. nil unless CREDITS_ENABLED.
	refundCredits func(ctx context.Context, userID, jobID string, cycle int) error
}

// EnableCreditRefunds makes the worker release credits when a credit-paid job fails for good.
func (p *Processor) EnableCreditRefunds(refund func(ctx context.Context, userID, jobID string, cycle int) error) {
	p.refundCredits = refund
}

// handleFinalFailure runs once a task will not be retried again (retries exhausted
// or SkipRetry). For credit-paid jobs it marks the job failed if needed and refunds.
func (p *Processor) handleFinalFailure(ctx context.Context, t *asynq.Task) {
	if p.refundCredits == nil || t.Type() != TypeAudioProcess {
		return
	}
	var task ProcessTask
	if err := json.Unmarshal(t.Payload(), &task); err != nil || task.BillingSource != credits.SourceCredits {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if job, err := p.metadataStorage.GetJob(ctx, task.JobID); err != nil {
		log.Printf("[ERROR] credits: load job %s after final failure: %v", task.JobID, err)
	} else if job.Status != "failed" && job.Status != "cancelled" && job.Status != "completed" {
		msg := "Processing failed"
		job.Status = "failed"
		job.ErrorMessage = &msg
		if err := p.metadataStorage.UpdateJob(ctx, job); err != nil {
			log.Printf("[ERROR] credits: mark job %s failed: %v", job.ID, err)
		}
		p.updateProgress(ctx, task.FileID, 0, "failed")
	}

	if err := p.refundCredits(ctx, task.UserID, task.JobID, task.CreditCycle); err != nil {
		log.Printf("[ERROR] credits: refund job %s cycle %d: %v", task.JobID, task.CreditCycle, err)
		return
	}
	log.Printf("[INFO] credits: refunded job %s cycle %d after final failure", task.JobID, task.CreditCycle)
}

func NewProcessor(audioStorage storage.AudioStorage, metadataStorage storage.MetadataStorage, redisURL string) *Processor {
	var redisClient *redis.Client
	if redisURL != "" {
		redisClient = redis.NewClient(&redis.Options{
			Addr:         redisURL,
			Password:     os.Getenv("REDIS_PASSWORD"),
			DialTimeout:  5 * time.Second,
			ReadTimeout:  3 * time.Second,
			WriteTimeout: 3 * time.Second,
			PoolSize:     10,
			MinIdleConns: 5,
			MaxRetries:   3,
		})

		// Test Redis connection
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := redisClient.Ping(ctx).Err(); err != nil {
			log.Printf("[WARN] Redis unavailable, progress updates disabled: %v", err)
			redisClient = nil
		}
	}

	// Adjust FFmpeg concurrency based on CPU cores
	cpuCount := runtime.NumCPU()
	ffmpegConcurrency := cpuCount
	if ffmpegConcurrency > 4 {
		ffmpegConcurrency = 4 // Cap at 4 to prevent resource exhaustion
	}
	if ffmpegConcurrency < 2 {
		ffmpegConcurrency = 2
	}
	SetFFmpegConcurrency(ffmpegConcurrency)

	log.Printf("[INFO] Processor initialized (CPUs: %d, FFmpeg concurrency: %d)", cpuCount, ffmpegConcurrency)

	return &Processor{
		audioStorage:    audioStorage,
		metadataStorage: metadataStorage,
		redisClient:     redisClient,
	}
}

func (p *Processor) updateProgress(ctx context.Context, jobID string, progress int, status string) {
	if p.redisClient == nil {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	key := fmt.Sprintf("progress:%s", jobID)
	data := map[string]interface{}{
		"progress":   progress,
		"status":     status,
		"updated_at": time.Now().Unix(),
	}

	pipe := p.redisClient.Pipeline()
	pipe.HMSet(ctx, key, data)
	pipe.Expire(ctx, key, 30*time.Minute)

	if _, err := pipe.Exec(ctx); err != nil {
		// Only log if debug mode - progress updates failing isn't critical
		if debugMode {
			log.Printf("[DEBUG] Progress update failed for job %s: %v", jobID, err)
		}
	}
}

func (p *Processor) setSilenceTrimmed(ctx context.Context, jobID string, trimmed bool) {
	if p.redisClient == nil {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	key := fmt.Sprintf("progress:%s", jobID)
	if trimmed {
		p.redisClient.HSet(ctx, key, "silence_trimmed", "true")
	}
}

func (p *Processor) HandleAudioProcess(ctx context.Context, t *asynq.Task) (err error) {
	// Panic recovery
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic recovered: %v", r)
			log.Printf("[ERROR] Panic in audio processing: %v", r)
		}
	}()

	// Set overall timeout for the entire job (handles up to 5GB files / ~8 hours of audio)
	jobTimeout := 60 * time.Minute
	ctx, cancel := context.WithTimeout(ctx, jobTimeout)
	defer cancel()

	var task ProcessTask
	if err := json.Unmarshal(t.Payload(), &task); err != nil {
		return fmt.Errorf("failed to unmarshal task: %w", err)
	}

	startTime := time.Now()
	log.Printf("[INFO] Job %s started (mode: %s, target: %.1f LUFS)",
		task.JobID, task.ProcessingMode, task.TargetLUFS)

	// Handle backward compatibility
	if task.FastMode && task.ProcessingMode == "" {
		task.ProcessingMode = ModeFast
	}
	if task.ProcessingMode == "" {
		task.ProcessingMode = ModePrecise
	}

	if err := p.validateTask(task); err != nil {
		return fmt.Errorf("task validation failed: %w", err)
	}

	job, err := p.metadataStorage.GetJob(ctx, task.JobID)
	if err != nil {
		return fmt.Errorf("failed to retrieve job %s: %w", task.JobID, err)
	}

	if reason := staleTaskReason(task, job); reason != "" {
		log.Printf("[INFO] Job %s skipped: %s", task.JobID, reason)
		return nil
	}

	// Track cleanup operations
	var cleanupFiles []string
	defer func() {
		for _, file := range cleanupFiles {
			if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
				if debugMode {
					log.Printf("[DEBUG] Cleanup failed for %s: %v", file, err)
				}
			}
		}
	}()

	p.updateProgress(ctx, task.FileID, 1, "processing")

	now := time.Now()
	job.Status = "processing"
	job.StartedAt = &now
	if err := p.metadataStorage.UpdateJob(ctx, job); err != nil {
		// Non-critical, continue processing
		if debugMode {
			log.Printf("[DEBUG] Failed to update job status: %v", err)
		}
	}

	// Get audio file info
	audioFile, err := p.getAudioFileWithTimeout(ctx, task.FileID)
	if err != nil {
		return p.failJob(ctx, job, task.FileID, fmt.Errorf("failed to get audio file info: %w", err))
	}

	// Download file
	p.updateProgress(ctx, task.FileID, 5, "downloading")
	inputFile, err := p.downloadFileForProcessing(ctx, task.FileID, audioFile.Format)
	if err != nil {
		return p.failJob(ctx, job, task.FileID, fmt.Errorf("failed to download file: %w", err))
	}
	cleanupFiles = append(cleanupFiles, inputFile)

	// Verify downloaded file
	if info, err := os.Stat(inputFile); err != nil || info.Size() == 0 {
		return p.failJob(ctx, job, task.FileID, fmt.Errorf("downloaded file is invalid or empty"))
	}

	if debugMode {
		if info, _ := os.Stat(inputFile); info != nil {
			log.Printf("[DEBUG] Input file ready: %s (%.2f MB)", inputFile, float64(info.Size())/(1024*1024))
		}
	}

	var silenceInfo *SilenceInfo
	if si, err := DetectSilence(inputFile); err != nil {
		log.Printf("[WARN] Silence detection failed, continuing without trim: %v", err)
	} else {
		silenceInfo = si
		if si.NeedsTrimming() {
			p.setSilenceTrimmed(ctx, task.FileID, true)
			log.Printf("[INFO] Silence detected: trimming %.2fs from start, %.2fs from end",
				si.TrimStart, si.TotalDuration-si.TrimEnd)
		}
	}

	if audioFile.DurationSeconds == nil {
		duration, err := getDuration(inputFile)
		if err != nil {
			log.Printf("[WARN] Failed to get audio duration for %s: %v", task.FileID, err)
		} else {
			durationInt := int(duration)
			audioFile.DurationSeconds = &durationInt
			log.Printf("[INFO] Detected audio duration: %d seconds (%.1f minutes)", durationInt, duration/60)
			// Update the duration in the database so it's available for stats tracking
			if err := p.metadataStorage.UpdateAudioFileDuration(ctx, task.FileID, durationInt); err != nil {
				log.Printf("[WARN] Failed to update audio file duration in DB: %v", err)
			}
		}
	}

	// Determine output format and options
	outputFormat := p.determineOutputFormat(task.IsPremium, audioFile.Format)
	outputFile := p.getOutputFilePath(task.FileID, task.JobID, outputFormat)
	cleanupFiles = append(cleanupFiles, outputFile)
	outputOptions := p.getOutputOptions(task.IsPremium, audioFile.Format)

	// Update progress based on mode
	var statusMsg string
	switch task.ProcessingMode {
	case ModeFast:
		statusMsg = "fast_analyzing"
	case ModePrecise:
		statusMsg = "precise_analyzing"
	default:
		statusMsg = "analyzing"
	}
	p.updateProgress(ctx, task.FileID, 15, statusMsg)

	// Process with timeout monitoring
	processingCtx, processingCancel := context.WithTimeout(ctx, 20*time.Minute)
	defer processingCancel()

	processDone := make(chan error, 1)
	go func() {
		processDone <- ProcessAudioWithMode(inputFile, outputFile, task.TargetLUFS, outputOptions, task.ProcessingMode, silenceInfo, task.NoiseReduction)
	}()

	// Update progress during normalization phase
	progressTicker := time.NewTicker(2 * time.Second)
	defer progressTicker.Stop()

	currentProgress := 15
	for {
		select {
		case err := <-processDone:
			if err != nil {
				return p.failJob(ctx, job, task.FileID, fmt.Errorf("audio processing failed: %w", err))
			}
			// Processing complete, break out of loop
			goto ProcessingComplete
		case <-processingCtx.Done():
			return p.failJob(ctx, job, task.FileID, fmt.Errorf("processing timed out after 20 minutes"))
		case <-progressTicker.C:
			// Check for cancellation
			if p.isCancelled(ctx, task.FileID) {
				return p.cancelJob(ctx, job, task.FileID)
			}
			// Incrementally update progress from 15% to 80% during processing
			if currentProgress < 80 {
				currentProgress += 1
				p.updateProgress(ctx, task.FileID, currentProgress, "normalizing")
			}
		}
	}

ProcessingComplete:
	p.updateProgress(ctx, task.FileID, 85, "normalizing")

	// Verify output file
	if info, err := os.Stat(outputFile); err != nil || info.Size() == 0 {
		return p.failJob(ctx, job, task.FileID, fmt.Errorf("processed file is invalid or empty"))
	}

	p.updateProgress(ctx, task.FileID, 90, "uploading")

	// Upload with timeout (handles up to 5GB files)
	uploadCtx, uploadCancel := context.WithTimeout(ctx, 10*time.Minute)
	defer uploadCancel()

	if err := p.uploadProcessedFile(uploadCtx, task.FileID, outputFile, outputFormat); err != nil {
		return p.failJob(ctx, job, task.FileID, fmt.Errorf("failed to upload processed file: %w", err))
	}

	if task.IsPreview {
		p.updateProgress(ctx, task.FileID, 95, "uploading")
		if err := p.storePreview(ctx, task, inputFile, outputFile, silenceInfo); err != nil {
			return p.failJob(ctx, job, task.FileID, fmt.Errorf("failed to build preview: %w", err))
		}
	}

	// A preview replaced or logged out of while it ran is already expired and its
	// files deleted: remove what this run uploaded instead of completing it.
	if task.IsPreview && p.isCancelled(ctx, task.FileID) {
		for _, key := range append(PreviewKeys(task.FileID, task.JobID), p.audioStorage.GetProcessedKey(task.FileID, outputFormat)) {
			if err := p.audioStorage.Delete(ctx, key); err != nil {
				log.Printf("[WARN] Failed to delete %s of cancelled preview: %v", key, err)
			}
		}
		return p.cancelJob(ctx, job, task.FileID)
	}

	// Mark as completed
	job.OutputFormat = outputFormat
	completedNow := time.Now()
	job.Status = "completed"
	job.CompletedAt = &completedNow

	if err := p.metadataStorage.UpdateJob(ctx, job); err != nil {
		// Non-critical error
		if debugMode {
			log.Printf("[DEBUG] Failed to update job to completed: %v", err)
		}
	}

	p.updateProgress(ctx, task.FileID, 100, "completed")

	if err := p.metadataStorage.UpdateStatus(ctx, task.FileID, "completed"); err != nil {
		if debugMode {
			log.Printf("[DEBUG] Failed to update file status: %v", err)
		}
	}

	// Update user stats if applicable. A preview counts when it is unlocked.
	if task.UserID != "" && !task.IsPreview {
		p.updateUserStats(ctx, task.UserID, job)
	}

	// Log success with timing
	duration := time.Since(startTime)
	log.Printf("[INFO] Job %s completed in %.1fs", task.JobID, duration.Seconds())

	return nil
}

// storePreview builds the preview files, uploads them and records the decoded
// duration and expiry on the job.
func (p *Processor) storePreview(ctx context.Context, task ProcessTask, inputFile, outputFile string, silence *SilenceInfo) error {
	dir, err := os.MkdirTemp("/tmp/levelmix", "levelmix_preview_*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	res, err := buildPreview(ctx, inputFile, outputFile, silence.OutputStart(), dir)
	if err != nil {
		return err
	}
	if err := p.audioStorage.UploadObject(ctx, PreviewKey(task.FileID, task.JobID, PreviewPeaksFile),
		bytes.NewReader(res.PeaksJSON), "application/json"); err != nil {
		return err
	}
	for name, path := range map[string]string{
		PreviewOriginalClipFile:  res.OriginalClip,
		PreviewProcessedClipFile: res.ProcessedClip,
	} {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		err = p.audioStorage.UploadObject(ctx, PreviewKey(task.FileID, task.JobID, name), f, "audio/mpeg")
		f.Close()
		if err != nil {
			return err
		}
	}
	log.Printf("[INFO] Job %s preview ready (decoded %ds)", task.JobID, res.DecodedSeconds)
	return p.metadataStorage.SetPreviewReady(ctx, task.JobID, res.DecodedSeconds, time.Now().Add(PreviewTTL))
}

// staleTaskReason says why a task must not run, or "" if it may. A task can outlive
// its job: cancelled while queued, failed and refunded by the credits sweeper, or
// replaced by a manual retry under a newer credit cycle. Running it would process
// work the user was refunded for, or process the same job twice.
func staleTaskReason(task ProcessTask, job *storage.ProcessingJob) string {
	switch job.Status {
	case "failed", "cancelled", "completed", "expired":
		return "job already " + job.Status
	}
	if task.BillingSource == credits.SourceCredits && task.CreditCycle < job.CreditCycle {
		return fmt.Sprintf("credit cycle %d replaced by %d", task.CreditCycle, job.CreditCycle)
	}
	return ""
}

func (p *Processor) failJob(ctx context.Context, job *storage.ProcessingJob, fileID string, err error) error {
	log.Printf("[ERROR] Job %s failed: %v", job.ID, err)

	// Only the last attempt is a real failure. While asynq will run the task again,
	// the job stays "queued" so a manual retry can't start a second run alongside it.
	status := "failed"
	if retryPending(ctx) {
		status = "queued"
	}

	errMsg := err.Error()
	job.Status = status
	job.ErrorMessage = &errMsg

	updateCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	if updateErr := p.metadataStorage.UpdateJob(updateCtx, job); updateErr != nil {
		if debugMode {
			log.Printf("[DEBUG] Failed to update job status to %s: %v", status, updateErr)
		}
	}

	p.updateProgress(updateCtx, fileID, 0, status)

	return err
}

func (p *Processor) isCancelled(ctx context.Context, fileID string) bool {
	if p.redisClient == nil {
		return false
	}

	cancelKey := fmt.Sprintf("cancel:%s", fileID)
	result, err := p.redisClient.Get(ctx, cancelKey).Result()
	if err != nil {
		return false
	}

	return result == "true"
}

func (p *Processor) cancelJob(ctx context.Context, job *storage.ProcessingJob, fileID string) error {
	log.Printf("[INFO] Job %s cancelled by user", job.ID)

	cancelMsg := "Job cancelled by user"
	job.Status = "cancelled"
	job.ErrorMessage = &cancelMsg
	now := time.Now()
	job.CompletedAt = &now

	updateCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	if updateErr := p.metadataStorage.UpdateJob(updateCtx, job); updateErr != nil {
		if debugMode {
			log.Printf("[DEBUG] Failed to update job status to cancelled: %v", updateErr)
		}
	}

	p.updateProgress(updateCtx, fileID, 0, "cancelled")

	if err := p.metadataStorage.UpdateStatus(updateCtx, fileID, "cancelled"); err != nil {
		if debugMode {
			log.Printf("[DEBUG] Failed to update file status to cancelled: %v", err)
		}
	}

	// Clean up uploaded file from S3
	audioFile, err := p.metadataStorage.GetAudioFile(updateCtx, fileID)
	if err == nil {
		uploadKey := p.audioStorage.GetUploadKey(fileID, audioFile.Format)
		if err := p.audioStorage.Delete(updateCtx, uploadKey); err != nil {
			log.Printf("[WARN] Failed to delete cancelled file from S3: %v", err)
		} else {
			log.Printf("[INFO] Deleted cancelled file %s from S3", uploadKey)
		}
	}

	// Return SkipRetry to prevent asynq from retrying this task
	return asynq.SkipRetry
}

func (p *Processor) getAudioFileWithTimeout(ctx context.Context, fileID string) (*storage.AudioFile, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	return p.metadataStorage.GetAudioFile(ctx, fileID)
}

func (p *Processor) updateUserStats(ctx context.Context, userID string, job *storage.ProcessingJob) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Get the audio file to access duration
	audioFile, err := p.metadataStorage.GetAudioFile(ctx, job.AudioFileID)
	if err != nil {
		log.Printf("[ERROR] Failed to get audio file for stats update: %v", err)
		return
	}

	// Use audio file duration instead of job execution time
	if audioFile.DurationSeconds != nil && *audioFile.DurationSeconds > 0 {
		// Credit-paid jobs only count toward the lifetime total.
		RecordProcessingTime(ctx, p.metadataStorage, userID, *audioFile.DurationSeconds, job.BillingSource != credits.SourceCredits)
	} else {
		log.Printf("[WARN] Audio file %s has no duration, cannot update stats", job.AudioFileID)
	}
}

// RecordProcessingTime adds seconds of processed audio to the user's lifetime total,
// and to this month's total when monthly is true.
func RecordProcessingTime(ctx context.Context, meta storage.MetadataStorage, userID string, seconds int, monthly bool) {
	stats, err := meta.GetUserStats(ctx, userID)
	if err != nil {
		stats = &storage.UserUploadStats{
			UserID:                     userID,
			ProcessingTimeThisMonth:    0,
			MonthResetAt:               getMonthStart(time.Now()),
			TotalUploads:               0,
			TotalProcessingTimeSeconds: 0,
			UploadsThisWeek:            0,
			WeekResetAt:                time.Now(),
		}
	}

	// Check for monthly reset before updating
	currentMonthStart := getMonthStart(time.Now())
	if stats.MonthResetAt.Before(currentMonthStart) {
		log.Printf("[INFO] Monthly reset during stats update for user %s", userID)
		stats.ProcessingTimeThisMonth = 0
		stats.MonthResetAt = currentMonthStart
	}

	stats.TotalProcessingTimeSeconds += seconds
	if monthly {
		stats.ProcessingTimeThisMonth += seconds
	}

	log.Printf("[INFO] Updated stats for user %s: +%ds audio processed (Monthly: %ds, Total: %ds)",
		userID, seconds, stats.ProcessingTimeThisMonth, stats.TotalProcessingTimeSeconds)

	if err := meta.UpdateUserStats(ctx, stats); err != nil {
		log.Printf("[ERROR] Failed to update user stats: %v", err)
	}
}

func (p *Processor) determineOutputFormat(isPremium bool, inputFormat string) string {
	if !isPremium {
		return "mp3"
	}
	return strings.ToLower(inputFormat)
}

func (p *Processor) validateTask(task ProcessTask) error {
	if task.JobID == "" {
		return fmt.Errorf("job ID is required")
	}
	if task.FileID == "" {
		return fmt.Errorf("file ID is required")
	}
	if task.TargetLUFS < -50 || task.TargetLUFS > 0 {
		return fmt.Errorf("target LUFS must be between -50 and 0, got %f", task.TargetLUFS)
	}
	return nil
}

func (p *Processor) downloadFileForProcessing(ctx context.Context, fileID, format string) (string, error) {
	// Check disk space first
	if err := checkDiskSpace(); err != nil {
		return "", fmt.Errorf("disk space check failed: %w", err)
	}

	ext := ".mp3"
	switch strings.ToLower(format) {
	case "wav":
		ext = ".wav"
	case "flac":
		ext = ".flac"
	}

	tempFile, err := os.CreateTemp("/tmp/levelmix", "levelmix_input_*"+ext)
	if err != nil {
		return "", fmt.Errorf("failed to create temp file: %w", err)
	}
	tempFileName := tempFile.Name()
	tempFile.Close()

	// Set download timeout (handles up to 5GB files)
	downloadCtx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()

	// Get the correct key with extension
	uploadKey := p.audioStorage.GetUploadKey(fileID, format)

	// Try optimized multipart download with timeout
	err = p.audioStorage.DownloadToFile(downloadCtx, uploadKey, tempFileName)
	if err == nil {
		// Verify the downloaded file
		if info, err := os.Stat(tempFileName); err == nil && info.Size() > 0 {
			if debugMode {
				log.Printf("[DEBUG] Downloaded %s (%.2f MB)", uploadKey, float64(info.Size())/(1024*1024))
			}
			return tempFileName, nil
		}
	}
	// Only log fallback in debug mode
	if debugMode {
		log.Printf("[DEBUG] Multipart download failed, using stream: %v", err)
	}

	// Fallback to stream download
	reader, err := p.audioStorage.Download(downloadCtx, uploadKey)
	if err != nil {
		os.Remove(tempFileName)
		return "", fmt.Errorf("failed to download from S3: %w", err)
	}
	defer reader.Close()

	outFile, err := os.Create(tempFileName)
	if err != nil {
		os.Remove(tempFileName)
		return "", fmt.Errorf("failed to create output file: %w", err)
	}
	defer outFile.Close()

	written, err := io.Copy(outFile, reader)
	if err != nil {
		os.Remove(tempFileName)
		return "", fmt.Errorf("failed to copy file content: %w", err)
	}

	if written == 0 {
		os.Remove(tempFileName)
		return "", fmt.Errorf("downloaded file is empty")
	}

	return tempFileName, nil
}

func (p *Processor) uploadProcessedFile(ctx context.Context, fileID, filePath, outputFormat string) error {
	// Verify file exists and has content before upload
	info, err := os.Stat(filePath)
	if err != nil {
		return fmt.Errorf("processed file not found: %w", err)
	}
	if info.Size() == 0 {
		return fmt.Errorf("processed file is empty")
	}

	file, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("failed to open processed file: %w", err)
	}
	defer file.Close()

	// Set upload timeout
	uploadCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	err = p.audioStorage.UploadProcessed(uploadCtx, fileID, file, outputFormat)
	if err != nil {
		return fmt.Errorf("upload failed: %w", err)
	}

	return nil
}

func (p *Processor) getOutputOptions(isPremium bool, inputFormat string) OutputOptions {
	outputFormat := p.determineOutputFormat(isPremium, inputFormat)

	switch strings.ToLower(outputFormat) {
	case "wav":
		return OutputOptions{
			Codec: "pcm_s16le",
			ExtraOptions: []string{
				"-ar", "44100",
				"-ac", "2",
			},
		}

	case "mp3":
		if isPremium {
			return OutputOptions{
				Codec:   "libmp3lame",
				Bitrate: "320k",
				ExtraOptions: []string{
					"-q:a", "0",
				},
			}
		}
		return OutputOptions{
			Codec:   "libmp3lame",
			Bitrate: "320k",
		}

	default:
		return OutputOptions{
			Codec:   "libmp3lame",
			Bitrate: "320k",
		}
	}
}

func (p *Processor) getOutputFilePath(fileID, jobID, outputFormat string) string {
	outputExt := ".mp3"

	switch strings.ToLower(outputFormat) {
	case "wav":
		outputExt = ".wav"
	case "mp3":
		outputExt = ".mp3"
	}

	return filepath.Join("/tmp/levelmix", fmt.Sprintf("levelmix_output_%s_%s%s", fileID, jobID, outputExt))
}

// TrialReminderHandler is implemented by payment handlers to avoid a circular import.
type TrialReminderHandler interface {
	HandleTrialReminderTask(ctx context.Context, t *asynq.Task) error
}

func NewWorker(redisAddr string, processor *Processor, trialHandler TrialReminderHandler) (*asynq.Server, *asynq.ServeMux) {
	maxConcurrency := runtime.NumCPU() * 2

	// Cap concurrency to prevent resource exhaustion
	if maxConcurrency > 16 {
		maxConcurrency = 16
	}
	if maxConcurrency < 2 {
		maxConcurrency = 2
	}

	standardPriority := maxConcurrency * 2 / 10
	if standardPriority == 0 {
		standardPriority = 1
	}

	premiumPriority := maxConcurrency * 3 / 10
	if premiumPriority == 0 {
		premiumPriority = 1
	}

	fastPriority := maxConcurrency * 5 / 10
	if fastPriority < 2 {
		fastPriority = 2
	}

	log.Printf("[INFO] Worker initialized (concurrency: %d, queues: fast=%d, premium=%d, standard=%d)",
		maxConcurrency,
		fastPriority,
		premiumPriority,
		standardPriority)

	srv := asynq.NewServer(
		asynq.RedisClientOpt{
			Addr:         redisAddr,
			Password:     os.Getenv("REDIS_PASSWORD"),
			DialTimeout:  10 * time.Second,
			ReadTimeout:  3 * time.Second,
			WriteTimeout: 3 * time.Second,
		},
		asynq.Config{
			Concurrency: maxConcurrency,
			Queues: map[string]int{
				QueueFast:          maxConcurrency * 5 / 10, // 50% for fast processing
				QueuePremium:       maxConcurrency * 3 / 10, // 30% for premium
				QueueStandard:      standardPriority,        // 20% for standard
				QueueNotifications: 1,                       // lowest weight; never competes with audio
			},
			StrictPriority: true, // Fast -> Premium -> Standard

			// Only log actual errors, not retries
			ErrorHandler: asynq.ErrorHandlerFunc(func(ctx context.Context, task *asynq.Task, err error) {
				retried, _ := asynq.GetRetryCount(ctx)
				maxRetry, _ := asynq.GetMaxRetry(ctx)

				// Only log if it's the final failure
				if retried >= maxRetry {
					log.Printf("[ERROR] Task permanently failed - Type: %s, Error: %v",
						task.Type(), err)
				}

				// asynq archives the task (no more retries) in exactly these cases.
				if retried >= maxRetry || errors.Is(err, asynq.SkipRetry) {
					processor.handleFinalFailure(ctx, task)
				}
			}),

			// Exponential backoff for retries
			RetryDelayFunc: func(n int, e error, t *asynq.Task) time.Duration {
				return time.Duration(n) * 30 * time.Second
			},
		},
	)

	mux := asynq.NewServeMux()

	// Add panic recovery wrapper
	mux.HandleFunc(TypeAudioProcess, func(ctx context.Context, t *asynq.Task) error {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[ERROR] Panic recovered in worker: %v", r)
			}
		}()
		return processor.HandleAudioProcess(ctx, t)
	})

	if trialHandler != nil {
		mux.HandleFunc("trial:ending_reminder", trialHandler.HandleTrialReminderTask)
	}

	return srv, mux
}

func StartWorker(srv *asynq.Server, mux *asynq.ServeMux) error {
	log.Println("[INFO] Starting audio processing worker...")

	// Handle graceful shutdown
	go func() {
		sigterm := make(chan os.Signal, 1)
		signal.Notify(sigterm, syscall.SIGINT, syscall.SIGTERM)
		<-sigterm
		log.Println("[INFO] Shutdown signal received, stopping worker gracefully...")
		srv.Shutdown()
	}()

	if err := srv.Run(mux); err != nil {
		log.Printf("[ERROR] Worker failed to run: %v", err)
		return err
	}

	return nil
}

func getMonthStart(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, t.Location())
}

// retryPending reports whether asynq will run the current task again after this
// attempt fails. Outside an asynq handler (no retry metadata) it returns false.
func retryPending(ctx context.Context) bool {
	retried, ok1 := asynq.GetRetryCount(ctx)
	maxRetry, ok2 := asynq.GetMaxRetry(ctx)
	return ok1 && ok2 && retried < maxRetry
}
