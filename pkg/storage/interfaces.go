// pkg/storage/interfaces.go
package storage

import (
	"context"
	"errors"
	"io"
	"time"
)

type ObjectInfo struct {
	Size         int64
	LastModified time.Time
	ContentType  string
}

// AudioStorage handles file storage operations
type AudioStorage interface {
	Upload(ctx context.Context, key string, reader io.Reader, format string) error
	Download(ctx context.Context, key string) (io.ReadCloser, error)
	Delete(ctx context.Context, key string) error
	GetPresignedURL(ctx context.Context, key string, duration time.Duration, format string) (string, error)
	GetUploadKey(fileID string, format string) string
	GetProcessedKey(fileID string, format string) string
	GetObjectInfo(ctx context.Context, key string) (*ObjectInfo, error)
	GetPresignedUploadURL(ctx context.Context, key string, contentType string, duration time.Duration) (string, error)
	DownloadToFile(ctx context.Context, key string, localPath string) error
	UploadProcessed(ctx context.Context, fileID string, reader io.Reader, format string) error
	GetPresignedDownloadURL(ctx context.Context, key string, downloadFilename string, contentType string, duration time.Duration) (string, error)
	// UploadObject stores reader under exactly key (Upload and UploadProcessed pick their own keys).
	UploadObject(ctx context.Context, key string, reader io.Reader, contentType string) error
}

// MetadataStorage handles database operations
type MetadataStorage interface {
	// Audio file operations
	CreateAudioFile(ctx context.Context, file *AudioFile) error
	GetAudioFile(ctx context.Context, fileID string) (*AudioFile, error)
	UpdateStatus(ctx context.Context, fileID string, status string) error
	UpdateAudioFileDuration(ctx context.Context, fileID string, durationSeconds int) error
	DeleteAudioFile(ctx context.Context, fileID string) error

	// Job operations
	CreateJob(ctx context.Context, job *ProcessingJob) error
	GetJob(ctx context.Context, jobID string) (*ProcessingJob, error)
	GetJobByFileID(ctx context.Context, fileID string) (*ProcessingJob, error)
	UpdateJobStatus(ctx context.Context, jobID, status string, errorMsg *string) error
	UpdateJob(ctx context.Context, job *ProcessingJob) error

	// Preview operations
	// SetPreviewReady stores what the worker measured and when the unpaid preview expires.
	SetPreviewReady(ctx context.Context, jobID string, decodedDurationSeconds int, expiresAt time.Time) error
	// ListPendingPreviews returns the user's unpaid previews that are queued, processing or completed, oldest first.
	ListPendingPreviews(ctx context.Context, userID string) ([]*ProcessingJob, error)
	// PreviewSecondsSince sums audio_files.duration_seconds of the user's preview jobs
	// created at or after since that were not unlocked.
	PreviewSecondsSince(ctx context.Context, userID string, since time.Time) (int, error)
	// ListExpiredPreviews returns unpaid previews to delete: completed ones whose
	// preview_expires_at is at or before now, and failed ones last updated at or before failedBefore.
	ListExpiredPreviews(ctx context.Context, now, failedBefore time.Time) ([]*ProcessingJob, error)
	// MarkUnlocked sets unlocked_at and billing_source only if the job is completed and
	// not unlocked yet. It returns false otherwise (already unlocked, or expired).
	MarkUnlocked(ctx context.Context, jobID, billingSource string, at time.Time) (bool, error)
	// ExpirePreview sets status 'expired' on an unpaid preview job. It returns false when
	// the job is unlocked (or not a preview), so a paid job is never expired.
	ExpirePreview(ctx context.Context, jobID string) (bool, error)

	// User operations
	CreateUser(ctx context.Context, user *User) error
	GetUser(ctx context.Context, userID string) (*User, error)
	GetUserByEmail(ctx context.Context, email string) (*User, error)
	UpdateUser(ctx context.Context, user *User) error
	UpdateUserName(ctx context.Context, userID string, name string) error
	DeleteUser(ctx context.Context, userID string) error

	// Email verification operations (soft, non-gating)
	SetEmailVerified(ctx context.Context, userID string) error
	StoreVerificationToken(ctx context.Context, userID, token string, expiresAt time.Time) error
	GetUserIDByVerificationToken(ctx context.Context, token string) (string, error) // rejects expired tokens
	DeleteVerificationToken(ctx context.Context, token string) error
	// Marketing consent operations (GDPR-compliant email marketing opt-in)
	SetMarketingConsent(ctx context.Context, userID string, consent bool) error
	GetMarketingConsentedUsers(ctx context.Context) ([]*User, error)

	// User stats operations
	CreateUserStats(ctx context.Context, stats *UserUploadStats) error
	GetUserStats(ctx context.Context, userID string) (*UserUploadStats, error)
	UpdateUserStats(ctx context.Context, stats *UserUploadStats) error

	// User jobs
	GetUserJobs(ctx context.Context, userID string, limit, offset int) ([]*ProcessingJob, error)

	// Cookie consent operations (GDPR compliance)
	StoreCookieConsent(ctx context.Context, record CookieConsentRecord) error
	GetLatestConsent(ctx context.Context, userID string) (*CookieConsentRecord, error)
	GetUserConsentHistory(ctx context.Context, userID string) ([]*CookieConsentRecord, error)
	DeleteUserConsentData(ctx context.Context, userID string) error
	DeleteOldConsents(ctx context.Context, cutoffTime time.Time) error
}

// CreditEntry is one row of the credit ledger.
type CreditEntry struct {
	UserID, Kind, Ref, ProviderRef, IdempotencyKey, Note string
	DeltaUnits                                           int64
	CreatedAt                                            time.Time // set by storage on read
}

var ErrInsufficientCredits = errors.New("insufficient credits")

// CreditStorage handles the prepaid credit balance and its ledger.
// Kept separate from MetadataStorage so existing mocks are unaffected.
type CreditStorage interface {
	GetBalance(ctx context.Context, userID string) (int64, error)
	// Atomic: insert ledger row + adjust balance in ONE transaction.
	// applied=false (no error) when idempotency_key already exists.
	// ErrInsufficientCredits when delta<0 and balance too low (nothing written).
	ApplyEntry(ctx context.Context, e CreditEntry) (applied bool, newBalance int64, err error)
	// GetEntryByKey returns (nil, nil) when no entry has that key.
	GetEntryByKey(ctx context.Context, key string) (*CreditEntry, error)
	ListEntries(ctx context.Context, userID string, limit, offset int) ([]CreditEntry, error)
	GetRates(ctx context.Context) (map[string]int64, error)
	ListPacks(ctx context.Context) ([]CreditPack, error)
	// GetPack returns (nil, nil) when the pack does not exist.
	GetPack(ctx context.Context, id string) (*CreditPack, error)
	ListOpenReservations(ctx context.Context, olderThan time.Time) ([]CreditEntry, error) // reserve w/o matching release, excluding jobs completed in that cycle and deleted users
	HasPurchase(ctx context.Context, userID string) (bool, error)                         // any 'purchase' ledger entry
}

// StorageFactory creates storage instances
type StorageFactory interface {
	CreateAudioStorage() (AudioStorage, error)
	CreateMetadataStorage() (MetadataStorage, error)
}
