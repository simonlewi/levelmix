package handlers

import (
	"context"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/simonlewi/levelmix/core/internal/audio"
	"github.com/simonlewi/levelmix/core/internal/credits"
	"github.com/simonlewi/levelmix/core/internal/previews"
	"github.com/simonlewi/levelmix/pkg/storage"
)

// Preview system (PREVIEW_ENABLED). Every function here is only reached when
// h.previews != nil, which also means h.credits != nil.

// EnablePreviews turns on previews: uploads are processed unpaid and charged at unlock.
func (h *UploadHandler) EnablePreviews(m *previews.Manager) {
	h.previews = m
}

// presignPreviewGate applies the preview caps before upload. When it returns false
// it has already written the response.
func (h *UploadHandler) presignPreviewGate(c *gin.Context, user *storage.User, filename string, size int64) bool {
	paying, err := h.previews.IsPaying(c.Request.Context(), user)
	if err != nil {
		log.Printf("GetPresignedUploadURL: paying check for %s: %v", user.ID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to check your account"})
		return false
	}
	if err := previews.FileError(filename, size, paying); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return false
	}
	return true
}

// startPreview checks a confirmed upload against the preview caps and makes room for
// it. It returns whether the user pays (priority queue). When ok is false it has
// already written the response; the caller only cleans up.
func (h *UploadHandler) startPreview(c *gin.Context, user *storage.User, file *storage.AudioFile, key string) (paying, ok bool) {
	ctx := c.Request.Context()
	paying, err := h.previews.IsPaying(ctx, user)
	if err != nil {
		log.Printf("ConfirmUpload: paying check for %s: %v", user.ID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to check your account"})
		return false, false
	}
	if err := previews.FileError(file.OriginalFilename, file.FileSize, paying); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return false, false
	}
	dur, err := h.probeUploadedDuration(ctx, file, key)
	if err != nil {
		log.Printf("ConfirmUpload: duration probe failed for %s: %v", file.ID, err)
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "Could not read the length of this audio file. Please check the file and try again."})
		return false, false
	}
	if !h.previewRoom(c, user.ID, paying, dur) {
		return false, false
	}
	return paying, true
}

// previewRoom checks the 24 h budget and replaces the oldest pending preview when the
// limit is reached. When it returns false it has already written the response.
func (h *UploadHandler) previewRoom(c *gin.Context, userID string, paying bool, seconds int) bool {
	return h.checkPreviewBudget(c, userID, paying, seconds) && h.makePreviewRoom(c, userID)
}

// checkPreviewBudget applies the 24 h budget to non-paying users. When it returns
// false it has already written the response.
func (h *UploadHandler) checkPreviewBudget(c *gin.Context, userID string, paying bool, seconds int) bool {
	if paying {
		return true
	}
	err := h.previews.CheckBudget(c.Request.Context(), userID, seconds)
	switch {
	case err == nil:
		return true
	case errors.Is(err, previews.ErrBudget):
		c.JSON(http.StatusPaymentRequired, gin.H{"error": err.Error(), "buy_credits_url": "/pricing"})
	default:
		log.Printf("preview: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to check your preview limit"})
	}
	return false
}

// makePreviewRoom replaces the user's oldest pending preview when the limit is
// reached. When it returns false it has already written the response.
func (h *UploadHandler) makePreviewRoom(c *gin.Context, userID string) bool {
	if err := h.previews.MakeRoom(c.Request.Context(), userID); err != nil {
		log.Printf("preview: replace pending preview of %s: %v", userID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to replace your previous preview"})
		return false
	}
	return true
}

// RerunPreview processes an uploaded file again with another preset.
// POST /api/preview/:id/rerun (id = file ID), form fields preset, processing_mode, noise_reduction.
func (h *UploadHandler) RerunPreview(c *gin.Context) {
	ctx := c.Request.Context()
	fileID := c.Param("id")

	old, err := h.metadata.GetJobByFileID(ctx, fileID)
	if err != nil || !ownsJob(c, old) || !old.IsPreview {
		c.JSON(http.StatusNotFound, gin.H{"error": "Preview not found"})
		return
	}
	user := requestUser(c)
	switch {
	case old.UnlockedAt != nil:
		c.JSON(http.StatusConflict, gin.H{"error": "This file is already unlocked"})
		return
	case old.Status == "expired":
		c.JSON(http.StatusGone, gin.H{"error": "This preview has expired. Upload the file again."})
		return
	case old.Status != "completed" && old.Status != "failed":
		c.JSON(http.StatusConflict, gin.H{"error": "This file is still being processed"})
		return
	}

	preset := c.PostForm("preset")
	targetLUFS, err := presetTargetLUFS(preset)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid preset selected"})
		return
	}
	modeStr := c.PostForm("processing_mode")
	if modeStr == "" {
		modeStr = "fast"
	}
	mode, err := audio.ValidateProcessingMode(modeStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid processing mode selected"})
		return
	}
	noiseReduction := c.PostForm("noise_reduction") == "true"

	file, err := h.metadata.GetAudioFile(ctx, fileID)
	if err != nil || file.DurationSeconds == nil {
		log.Printf("RerunPreview: file %s: %v", fileID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load the file"})
		return
	}
	paying, err := h.previews.IsPaying(ctx, user)
	if err != nil {
		log.Printf("RerunPreview: paying check for %s: %v", user.ID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to check your account"})
		return
	}
	// The budget counts the old job too: re-runs are previewed audio. Check it before
	// the old preview's files are deleted.
	if !h.checkPreviewBudget(c, user.ID, paying, *file.DurationSeconds) {
		return
	}
	if err := h.previews.DeleteOutputs(ctx, old); err != nil {
		log.Printf("RerunPreview: delete outputs of job %s: %v", old.ID, err)
	}
	if !h.makePreviewRoom(c, user.ID) {
		return
	}

	jobID := generateID()
	job := &storage.ProcessingJob{
		ID:             jobID,
		AudioFileID:    fileID,
		UserID:         user.ID,
		Status:         "queued",
		TargetLUFS:     &targetLUFS,
		CreatedAt:      time.Now(),
		IsPreview:      true,
		Preset:         preset,
		ProcessingMode: string(mode),
		NoiseReduction: noiseReduction,
	}
	if err := h.metadata.CreateJob(ctx, job); err != nil {
		log.Printf("RerunPreview: create job for %s: %v", fileID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to create processing job"})
		return
	}
	if err := h.metadata.UpdateStatus(ctx, fileID, "queued"); err != nil {
		log.Printf("RerunPreview: mark file %s queued: %v", fileID, err)
	}
	if err := h.queue.EnqueueProcessing(ctx, audio.ProcessTask{
		JobID:          jobID,
		FileID:         fileID,
		TargetLUFS:     targetLUFS,
		UserID:         user.ID,
		IsPremium:      true,
		IsPreview:      true,
		Priority:       paying,
		ProcessingMode: mode,
		NoiseReduction: noiseReduction,
	}); err != nil {
		log.Printf("RerunPreview: enqueue job %s: %v", jobID, err)
		msg := "Failed to queue processing"
		job.Status, job.ErrorMessage = "failed", &msg
		if err := h.metadata.UpdateJob(ctx, job); err != nil {
			log.Printf("RerunPreview: mark job %s failed: %v", jobID, err)
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": msg})
		return
	}
	log.Printf("RerunPreview: file %s re-run as job %s (preset %q)", fileID, jobID, preset)
	c.Data(http.StatusOK, "text/html", []byte(h.generateProcessingHTML(fileID, jobID)))
}

// UnlockPreview charges for a ready preview and opens its download.
// POST /api/preview/:id/unlock (id = job ID). A repeated unlock never charges twice.
func (h *UploadHandler) UnlockPreview(c *gin.Context) {
	ctx := c.Request.Context()
	job, err := h.metadata.GetJob(ctx, c.Param("id"))
	if err != nil || !ownsJob(c, job) || !job.IsPreview {
		c.JSON(http.StatusNotFound, gin.H{"error": "Preview not found"})
		return
	}
	user := requestUser(c)
	resultsURL := "/results/" + job.AudioFileID
	if job.UnlockedAt != nil {
		c.JSON(http.StatusOK, gin.H{"results_url": resultsURL})
		return
	}
	if previewExpired(job, time.Now()) {
		c.JSON(http.StatusGone, gin.H{"error": "This preview has expired. Upload the file again."})
		return
	}
	if job.Status != "completed" || job.DecodedDurationSeconds == nil {
		c.JSON(http.StatusConflict, gin.H{"error": "This preview is not ready yet"})
		return
	}
	seconds := *job.DecodedDurationSeconds

	if user.SubscriptionTier >= 2 && h.checkUploadLimits(c, user) == nil {
		h.finishUnlock(c, job, credits.SourceSubscription, seconds)
		return
	}

	cost, err := h.credits.Cost(ctx, credits.MediaAudio, seconds)
	if err != nil {
		log.Printf("UnlockPreview: cost for job %s: %v", job.ID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to unlock"})
		return
	}
	// The reserve key is per job and cycle, so a second click charges nothing more.
	if err := h.credits.ChargeForJob(ctx, user.ID, job.ID, job.CreditCycle, cost); err != nil {
		if errors.Is(err, storage.ErrInsufficientCredits) {
			h.respondNotEnoughCreditsTo(c, user.ID, cost, "/pricing?return=/preview/"+job.AudioFileID)
			return
		}
		log.Printf("UnlockPreview: reserve %d units for job %s: %v", cost, job.ID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to charge credits"})
		return
	}
	h.finishUnlock(c, job, credits.SourceCredits, seconds)
}

// finishUnlock marks the job unlocked and counts its time. If another request
// unlocked it first, it only answers; if the preview expired meanwhile, a credit
// charge is given back.
func (h *UploadHandler) finishUnlock(c *gin.Context, job *storage.ProcessingJob, source string, seconds int) {
	ctx := c.Request.Context()
	resultsURL := "/results/" + job.AudioFileID
	ok, err := h.metadata.MarkUnlocked(ctx, job.ID, source, time.Now())
	if err != nil {
		// A credit charge stays reserved: the next click unlocks without charging again,
		// and if the preview expires instead the credits sweeper gives it back.
		log.Printf("UnlockPreview: mark job %s unlocked: %v", job.ID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to unlock"})
		return
	}
	if !ok {
		cur, err := h.metadata.GetJob(ctx, job.ID)
		if err == nil && cur.UnlockedAt != nil {
			c.JSON(http.StatusOK, gin.H{"results_url": resultsURL})
			return
		}
		if source == credits.SourceCredits {
			h.refundJob(ctx, job.UserID, job.ID, job.CreditCycle)
		}
		c.JSON(http.StatusGone, gin.H{"error": "This preview has expired. Upload the file again."})
		return
	}

	audio.RecordProcessingTime(ctx, h.metadata, job.UserID, seconds, source == credits.SourceSubscription)
	log.Printf("UnlockPreview: job %s unlocked via %s (%ds)", job.ID, source, seconds)
	c.JSON(http.StatusOK, gin.H{"results_url": resultsURL})
}

// addPreviewURL tells the processing page to open the preview of an unpaid preview job.
func addPreviewURL(job *storage.ProcessingJob, response gin.H) {
	if lockedPreview(job) {
		response["previewUrl"] = "/preview/" + job.AudioFileID
	}
}

// requestUser is the logged-in user. Only call it after ownsJob passed, which
// guarantees there is one.
func requestUser(c *gin.Context) *storage.User {
	u, _ := c.Get("user")
	user, _ := u.(*storage.User)
	return user
}

// previewExpired reports whether an unpaid preview is gone or past its expiry.
func previewExpired(job *storage.ProcessingJob, now time.Time) bool {
	return job.Status == "expired" || (job.PreviewExpiresAt != nil && !now.Before(*job.PreviewExpiresAt))
}

// lockedPreview reports whether job is a preview that was not paid for: its full
// processed file must not be served.
func lockedPreview(job *storage.ProcessingJob) bool {
	return job.IsPreview && job.UnlockedAt == nil
}

// ShowPreview renders the preview page. GET /preview/:id (id = file ID)
func (h *UploadHandler) ShowPreview(c *gin.Context) {
	ctx := c.Request.Context()
	fileID := c.Param("id")
	job, err := h.metadata.GetJobByFileID(ctx, fileID)
	if err != nil || !ownsJob(c, job) || !job.IsPreview {
		c.HTML(http.StatusNotFound, "error.html", gin.H{"error": "File not found"})
		return
	}
	user := requestUser(c)
	file, err := h.metadata.GetAudioFile(ctx, fileID)
	if err != nil {
		c.HTML(http.StatusNotFound, "error.html", gin.H{"error": "File not found"})
		return
	}

	data := gin.H{
		"CurrentPage":    "preview",
		"PageTitle":      "Preview",
		"fileID":         fileID,
		"jobID":          job.ID,
		"fileName":       file.OriginalFilename,
		"preset":         job.Preset,
		"processingMode": job.ProcessingMode,
		"noiseReduction": job.NoiseReduction,
		"status":         job.Status,
		// An unlocked preview keeps its page (player plus download); expiry is for unpaid ones.
		"unlocked": job.UnlockedAt != nil,
		"expired":  job.UnlockedAt == nil && previewExpired(job, time.Now()),
	}
	if job.PreviewExpiresAt != nil {
		data["expiresAt"] = job.PreviewExpiresAt.UTC().Format(time.RFC3339)
	}
	if job.UnlockedAt == nil && job.Status == "completed" && job.DecodedDurationSeconds != nil {
		h.addUnlockPrice(ctx, c, user, *job.DecodedDurationSeconds, data)
	}
	c.HTML(http.StatusOK, "preview.html", GetTemplateData(c, data))
}

// addUnlockPrice adds what unlocking costs the user: covered by their plan, or a
// credit cost next to their balance.
func (h *UploadHandler) addUnlockPrice(ctx context.Context, c *gin.Context, user *storage.User, seconds int, data gin.H) {
	if user.SubscriptionTier >= 2 && h.checkUploadLimits(c, user) == nil {
		data["coveredByPlan"] = true
		return
	}
	cost, err := h.credits.Cost(ctx, credits.MediaAudio, seconds)
	if err != nil {
		log.Printf("ShowPreview: cost: %v", err)
		return
	}
	balance, err := h.credits.Balance(ctx, user.ID)
	if err != nil {
		log.Printf("ShowPreview: balance for %s: %v", user.ID, err)
	}
	data["costUnits"] = cost
	data["costText"] = formatCredits(cost)
	data["balanceUnits"] = balance
	data["balanceText"] = formatCredits(balance)
}

// PreviewPeaks serves peaks.json. GET /api/preview/:id/peaks (id = file ID)
func (h *UploadHandler) PreviewPeaks(c *gin.Context) {
	h.servePreviewFile(c, audio.PreviewPeaksFile, "application/json")
}

// PreviewClip serves one 128 kbps clip. GET /api/preview/:id/clip/:which (original|processed)
func (h *UploadHandler) PreviewClip(c *gin.Context) {
	switch c.Param("which") {
	case "original":
		h.servePreviewFile(c, audio.PreviewOriginalClipFile, "audio/mpeg")
	case "processed":
		h.servePreviewFile(c, audio.PreviewProcessedClipFile, "audio/mpeg")
	default:
		c.JSON(http.StatusNotFound, gin.H{"error": "Not found"})
	}
}

// servePreviewFile streams a preview file of the file's newest job to its owner.
// It streams instead of redirecting to S3 so the page can fetch() it without the
// bucket allowing cross-origin GETs.
func (h *UploadHandler) servePreviewFile(c *gin.Context, name, contentType string) {
	ctx := c.Request.Context()
	fileID := c.Param("id")
	job, err := h.metadata.GetJobByFileID(ctx, fileID)
	if err != nil || !ownsJob(c, job) || !job.IsPreview || job.Status != "completed" ||
		(job.UnlockedAt == nil && previewExpired(job, time.Now())) {
		c.JSON(http.StatusNotFound, gin.H{"error": "Not found"})
		return
	}
	body, err := h.storage.Download(ctx, audio.PreviewKey(fileID, job.ID, name))
	if err != nil {
		log.Printf("preview: download %s of job %s: %v", name, job.ID, err)
		c.JSON(http.StatusNotFound, gin.H{"error": "Not found"})
		return
	}
	defer body.Close()
	c.Header("Cache-Control", "private, max-age=600")
	c.DataFromReader(http.StatusOK, -1, contentType, body, nil)
}

// AddRerunData prefills the upload page for "Try another preset": with
// ?file=<file ID> of the user's own unpaid preview that can be re-run, the page
// shows that file as loaded and posts to the re-run endpoint. Anything else
// leaves the normal upload page.
func (h *UploadHandler) AddRerunData(c *gin.Context, data gin.H) {
	fileID := c.Query("file")
	if h.previews == nil || fileID == "" {
		return
	}
	ctx := c.Request.Context()
	job, err := h.metadata.GetJobByFileID(ctx, fileID)
	if err != nil || !ownsJob(c, job) || !lockedPreview(job) || previewExpired(job, time.Now()) ||
		(job.Status != "completed" && job.Status != "failed") {
		return
	}
	file, err := h.metadata.GetAudioFile(ctx, fileID)
	if err != nil {
		return
	}
	rerun := gin.H{
		"fileID":         fileID,
		"fileName":       file.OriginalFilename,
		"preset":         job.Preset,
		"processingMode": job.ProcessingMode,
		"noiseReduction": job.NoiseReduction,
	}
	if file.DurationSeconds != nil {
		rerun["duration"] = *file.DurationSeconds
	}
	data["rerun"] = rerun
}
