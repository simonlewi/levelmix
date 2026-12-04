package credits

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/simonlewi/levelmix/pkg/storage"
)

// Billing sources stored in processing_jobs.billing_source.
const (
	SourceLegacy       = "legacy"
	SourceSubscription = "subscription"
	SourceFreeQuota    = "free_quota"
	SourceCredits      = "credits"
)

const MediaAudio = "audio"

// MaxCreditFileBytes is the size limit for credit-paid jobs (same as paid tiers).
const MaxCreditFileBytes = int64(5 * 1024 * 1024 * 1024)

// ErrNotCreditEligible: the file cannot be processed even when paying with credits.
var ErrNotCreditEligible = errors.New("only MP3, WAV and FLAC files up to 5GB are supported")

// CreditEligible reports whether a file may be paid with credits (format and size only).
func CreditEligible(format string, sizeBytes int64) bool {
	switch strings.ToLower(strings.TrimPrefix(format, ".")) {
	case "mp3", "wav", "flac":
		return sizeBytes > 0 && sizeBytes <= MaxCreditFileBytes
	}
	return false
}

// BillingInput is what ResolveBilling needs to decide who pays for a job.
type BillingInput struct {
	UserID string // "" = anonymous; anonymous uploads never use credits
	Tier   int    // users.subscription_tier
	// LegacyAllowed is true when the existing tier checks (format/size gate and
	// monthly quota) accept the file. Those checks are not re-implemented here.
	LegacyAllowed bool
	Format        string
	SizeBytes     int64
	DurationSec   int
}

// BillingDecision is the result of ResolveBilling. CostUnits is set for credits,
// and also when the user lacks credits, so the UI can show what the file costs.
type BillingDecision struct {
	Source    string
	CostUnits int64
}

// ResolveBilling decides once, at job creation, how a job is paid:
// subscription or free quota when the existing checks pass, else credits when the
// balance covers the cost, else storage.ErrInsufficientCredits.
func (s *Service) ResolveBilling(ctx context.Context, in BillingInput) (BillingDecision, error) {
	if in.LegacyAllowed {
		if in.Tier >= 2 {
			return BillingDecision{Source: SourceSubscription}, nil
		}
		return BillingDecision{Source: SourceFreeQuota}, nil
	}
	if !CreditEligible(in.Format, in.SizeBytes) {
		return BillingDecision{}, ErrNotCreditEligible
	}
	if in.DurationSec <= 0 {
		return BillingDecision{}, fmt.Errorf("unknown duration for credit billing")
	}
	cost, err := s.Cost(ctx, MediaAudio, in.DurationSec)
	if err != nil {
		return BillingDecision{}, err
	}
	if in.UserID == "" {
		return BillingDecision{CostUnits: cost}, storage.ErrInsufficientCredits
	}
	balance, err := s.store.GetBalance(ctx, in.UserID)
	if err != nil {
		return BillingDecision{}, fmt.Errorf("load balance: %w", err)
	}
	if balance < cost {
		return BillingDecision{CostUnits: cost}, storage.ErrInsufficientCredits
	}
	return BillingDecision{Source: SourceCredits, CostUnits: cost}, nil
}

// ChargeForJob and RefundForJob are the only places an audio job's credits are
// charged or refunded. When the preview system moves the charge to unlock time,
// only these and their callers should change.

// ChargeForJob reserves units for one billing cycle of a job.
func (s *Service) ChargeForJob(ctx context.Context, userID, jobID string, cycle int, units int64) error {
	return s.Reserve(ctx, userID, JobRef(jobID, cycle), units)
}

// RefundForJob releases what was reserved for one billing cycle of a job (no-op if nothing was).
func (s *Service) RefundForJob(ctx context.Context, userID, jobID string, cycle int) error {
	return s.Release(ctx, userID, JobRef(jobID, cycle))
}

// ChargedForJob returns the units a job's billing cycle currently holds: the reserved
// amount, or 0 when nothing was reserved or it was refunded.
func (s *Service) ChargedForJob(ctx context.Context, jobID string, cycle int) (int64, error) {
	ref := JobRef(jobID, cycle)
	reserve, err := s.store.GetEntryByKey(ctx, "reserve:"+ref)
	if err != nil || reserve == nil {
		return 0, err
	}
	release, err := s.store.GetEntryByKey(ctx, "release:"+ref)
	if err != nil || release != nil {
		return 0, err
	}
	return -reserve.DeltaUnits, nil
}

// Balance returns the user's balance in units.
func (s *Service) Balance(ctx context.Context, userID string) (int64, error) {
	return s.store.GetBalance(ctx, userID)
}

// RecentEntries returns the user's latest ledger entries, newest first.
func (s *Service) RecentEntries(ctx context.Context, userID string, n int) ([]storage.CreditEntry, error) {
	return s.store.ListEntries(ctx, userID, n, 0)
}

// Packs returns the active credit packs in display order.
func (s *Service) Packs(ctx context.Context) ([]storage.CreditPack, error) {
	return s.store.ListPacks(ctx)
}
