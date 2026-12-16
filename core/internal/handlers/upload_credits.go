package handlers

import (
	"context"
	"errors"
	"fmt"
	"log"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/simonlewi/levelmix/core/internal/audio"
	"github.com/simonlewi/levelmix/core/internal/credits"
	"github.com/simonlewi/levelmix/pkg/storage"
)

// Credit billing for uploads. Every function here is only reached when h.credits != nil.

// creditFileError checks a file against the credit-paid limits (formats, 5GB, same sanity checks as validateFile).
func creditFileError(filename string, size int64) error {
	if size < 1024 {
		return fmt.Errorf("file too small (min 1KB)")
	}
	if len(filename) > 255 {
		return fmt.Errorf("Filename too long (max 255 characters)")
	}
	if !credits.CreditEligible(getFileExtension(filename), size) {
		return credits.ErrNotCreditEligible
	}
	return nil
}

// presignCreditsFallback runs when the tier checks reject a file before upload. It returns
// true when the user may upload and pay with credits (the exact cost is set at confirm,
// once the duration is known). With an empty balance it answers 402 itself.
func (h *UploadHandler) presignCreditsFallback(c *gin.Context, user *storage.User, filename string, size int64) bool {
	if h.credits == nil {
		return false
	}
	if err := creditFileError(filename, size); err != nil {
		// Subscriptions are no longer sold, so don't show the tier "Upgrade" message.
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return false
	}
	balance, err := h.credits.Balance(c.Request.Context(), user.ID)
	if err != nil {
		log.Printf("GetPresignedUploadURL: credit balance for %s: %v", user.ID, err)
		return false
	}
	if balance <= 0 {
		h.respondNotEnoughCredits(c, user.ID, 0)
		return false
	}
	log.Printf("GetPresignedUploadURL: user %s continues with credits (balance %d units)", user.ID, balance)
	return true
}

// resolveConfirmBilling decides who pays for an uploaded file. When it returns false
// it has already written the response; the caller only cleans up.
func (h *UploadHandler) resolveConfirmBilling(c *gin.Context, user *storage.User, file *storage.AudioFile, key string) (credits.BillingDecision, bool) {
	ctx := c.Request.Context()
	header := &multipart.FileHeader{Filename: file.OriginalFilename, Size: file.FileSize}
	legacyAllowed := h.validateFile(header, user.SubscriptionTier) == nil && h.checkUploadLimits(c, user) == nil

	in := credits.BillingInput{
		UserID:        user.ID,
		Tier:          user.SubscriptionTier,
		LegacyAllowed: legacyAllowed,
		Format:        file.Format,
		SizeBytes:     file.FileSize,
	}
	if !legacyAllowed {
		if err := creditFileError(file.OriginalFilename, file.FileSize); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return credits.BillingDecision{}, false
		}
		dur, err := h.probeUploadedDuration(ctx, file, key)
		if err != nil {
			log.Printf("ConfirmUpload: duration probe failed for %s: %v", file.ID, err)
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "Could not read the length of this audio file. Please check the file and try again."})
			return credits.BillingDecision{}, false
		}
		in.DurationSec = dur
	}

	decision, err := h.credits.ResolveBilling(ctx, in)
	switch {
	case err == nil:
		log.Printf("ConfirmUpload: file %s billed via %s (%d units)", file.ID, decision.Source, decision.CostUnits)
		return decision, true
	case errors.Is(err, storage.ErrInsufficientCredits):
		h.respondNotEnoughCredits(c, user.ID, decision.CostUnits)
	case errors.Is(err, credits.ErrNotCreditEligible):
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	default:
		log.Printf("ConfirmUpload: resolve billing for %s: %v", file.ID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to check your credits"})
	}
	return decision, false
}

// probeUploadedDuration reads the duration straight from S3 and stores it, so the
// worker does not probe again.
func (h *UploadHandler) probeUploadedDuration(ctx context.Context, file *storage.AudioFile, key string) (int, error) {
	url, err := h.storage.GetPresignedDownloadURL(ctx, key, file.OriginalFilename, getContentTypeFromFormat(file.Format), 10*time.Minute)
	if err != nil {
		return 0, fmt.Errorf("presign: %w", err)
	}
	dur, err := audio.ProbeDuration(ctx, url, file.Format)
	if err != nil {
		return 0, err
	}
	file.DurationSeconds = &dur
	if err := h.metadata.UpdateAudioFileDuration(ctx, file.ID, dur); err != nil {
		log.Printf("ConfirmUpload: failed to store duration for %s: %v", file.ID, err)
	}
	return dur, nil
}

// rechargeForRetry starts a new billing cycle for a credit-paid job and reserves its
// cost again. When it returns false it has already written the response.
func (h *UploadHandler) rechargeForRetry(c *gin.Context, job *storage.ProcessingJob, fileID string) (int, bool) {
	ctx := c.Request.Context()
	file, err := h.metadata.GetAudioFile(ctx, fileID)
	if err != nil || file.DurationSeconds == nil || *file.DurationSeconds <= 0 {
		log.Printf("RetryJob: no duration for credit job %s (file %s): %v", job.ID, fileID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to retry job"})
		return 0, false
	}
	cost, err := h.credits.Cost(ctx, credits.MediaAudio, *file.DurationSeconds)
	if err != nil {
		log.Printf("RetryJob: cost for job %s: %v", job.ID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to retry job"})
		return 0, false
	}
	cycle, err := h.creditCycles.BumpCreditCycle(ctx, job.ID)
	if err != nil {
		log.Printf("RetryJob: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to retry job"})
		return 0, false
	}
	if err := h.credits.ChargeForJob(ctx, job.UserID, job.ID, cycle, cost); err != nil {
		if errors.Is(err, storage.ErrInsufficientCredits) {
			h.respondNotEnoughCredits(c, job.UserID, cost)
			return 0, false
		}
		log.Printf("RetryJob: reserve for job %s cycle %d: %v", job.ID, cycle, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to retry job"})
		return 0, false
	}
	return cycle, true
}

func (h *UploadHandler) refundJob(ctx context.Context, userID, jobID string, cycle int) {
	if err := h.credits.RefundForJob(ctx, userID, jobID, cycle); err != nil {
		log.Printf("[ERROR] credits: refund job %s cycle %d for user %s: %v", jobID, cycle, userID, err)
	}
}

// respondNotEnoughCredits answers 402 with a message the upload page shows next to a
// Buy credits button. cost is 0 when the file has not been measured yet.
func (h *UploadHandler) respondNotEnoughCredits(c *gin.Context, userID string, cost int64) {
	h.respondNotEnoughCreditsTo(c, userID, cost, "/pricing")
}

// respondNotEnoughCreditsTo is respondNotEnoughCredits with the Buy credits link set.
func (h *UploadHandler) respondNotEnoughCreditsTo(c *gin.Context, userID string, cost int64, buyURL string) {
	balance, err := h.credits.Balance(c.Request.Context(), userID)
	if err != nil {
		log.Printf("credits: balance for %s: %v", userID, err)
	}
	msg := "This file needs credits. Buy credits to continue."
	if cost > 0 {
		msg = fmt.Sprintf("Not enough credits. This file needs %s; you have %s.", describeUnits(cost), formatCredits(balance))
	}
	c.JSON(http.StatusPaymentRequired, gin.H{
		"error":           msg,
		"buy_credits_url": buyURL,
		"cost_units":      cost,
		"balance_units":   balance,
	})
}

// formatCredits shows units as credits with at most one decimal ("40 credits", "3.4 credits").
func formatCredits(units int64) string {
	s := strconv.FormatFloat(float64(units)/credits.UnitsPerCredit, 'f', 1, 64)
	s = strings.TrimSuffix(s, ".0")
	if s == "1" || s == "-1" {
		return s + " credit"
	}
	return s + " credits"
}

// describeUnits is "N credits (m:ss)" for an audio job's cost, with the exact
// length that is charged (audio: 1 unit per second).
func describeUnits(units int64) string {
	return fmt.Sprintf("%s (%s)", formatCredits(units), formatLength(units))
}

// formatLength is seconds as m:ss, or h:mm:ss from one hour.
func formatLength(seconds int64) string {
	h, m, s := seconds/3600, seconds/60%60, seconds%60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}

// AddUploadPageCreditData adds what the upload page needs to estimate a file's credit
// cost before submit. No-op when credits are disabled.
func (h *UploadHandler) AddUploadPageCreditData(c *gin.Context, user *storage.User, data gin.H) {
	if h.credits == nil || user == nil {
		return
	}
	ctx := c.Request.Context()
	balance, err := h.credits.Balance(ctx, user.ID)
	if err != nil {
		log.Printf("upload page: credit balance for %s: %v", user.ID, err)
	}
	rate, err := h.credits.Cost(ctx, credits.MediaAudio, 1)
	if err != nil {
		log.Printf("upload page: audio credit rate: %v", err)
		rate = 1
	}
	used := 0
	if stats, err := h.metadata.GetUserStats(ctx, user.ID); err == nil && !stats.MonthResetAt.Before(getMonthStart(time.Now())) {
		used = stats.ProcessingTimeThisMonth
	}
	remaining := getProcessingTimeLimit(user.SubscriptionTier) - used
	if remaining < 0 {
		remaining = 0
	}

	data["CreditsEnabled"] = true
	data["creditBalanceUnits"] = balance
	data["creditAudioRate"] = rate
	data["freeSecondsRemaining"] = remaining
}

// addCreditsUsed adds creditsUsedUnits to a status response for a completed,
// credit-paid job, so the download view can show what it cost.
func (h *UploadHandler) addCreditsUsed(ctx context.Context, job *storage.ProcessingJob, response gin.H) {
	if job.BillingSource != credits.SourceCredits {
		return
	}
	units, err := h.credits.ChargedForJob(ctx, job.ID, job.CreditCycle)
	if err != nil {
		log.Printf("status: credits used for job %s: %v", job.ID, err)
		return
	}
	if units > 0 {
		response["creditsUsedUnits"] = units
	}
}
