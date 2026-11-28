// Package credits implements prepaid credit balances on top of storage.CreditStorage.
// It holds no SQL; atomicity and idempotency come from CreditStorage.ApplyEntry.
package credits

import (
	"context"
	"errors"
	"fmt"

	"github.com/simonlewi/levelmix/pkg/storage"
)

// UnitsPerCredit: 1 credit = 180 units (3 min audio or 1 min video).
const UnitsPerCredit = 180

// Ledger entry kinds (must match the CHECK constraint on credit_ledger.kind).
const (
	KindPurchase     = "purchase"
	KindReserve      = "reserve"
	KindRelease      = "release"
	KindGrant        = "grant"
	KindTaskReward   = "task_reward"
	KindRefundManual = "refund_manual"
	KindAdjust       = "adjust"
)

var ErrUnknownPack = errors.New("unknown credit pack")

type Service struct {
	store storage.CreditStorage
}

func NewService(store storage.CreditStorage) *Service {
	return &Service{store: store}
}

// JobRef is the ledger ref for one billing cycle of a job.
func JobRef(jobID string, creditCycle int) string {
	return fmt.Sprintf("%s:%d", jobID, creditCycle)
}

// Cost returns the units charged for durationSec seconds of mediaType.
// Rates are read from credit_rates on every call so they can change without a deploy.
func (s *Service) Cost(ctx context.Context, mediaType string, durationSec int) (int64, error) {
	if durationSec < 0 {
		return 0, fmt.Errorf("negative duration %d", durationSec)
	}
	rates, err := s.store.GetRates(ctx)
	if err != nil {
		return 0, fmt.Errorf("load credit rates: %w", err)
	}
	rate, ok := rates[mediaType]
	if !ok {
		return 0, fmt.Errorf("no credit rate for media type %q", mediaType)
	}
	return int64(durationSec) * rate, nil
}

// Reserve takes units from the balance for ref. Repeating it for the same ref is a no-op.
// Returns storage.ErrInsufficientCredits (nothing written) when the balance is too low.
func (s *Service) Reserve(ctx context.Context, userID, ref string, units int64) error {
	if units <= 0 {
		return fmt.Errorf("reserve units must be positive, got %d", units)
	}
	_, _, err := s.store.ApplyEntry(ctx, storage.CreditEntry{
		UserID:         userID,
		Kind:           KindReserve,
		Ref:            ref,
		IdempotencyKey: "reserve:" + ref,
		DeltaUnits:     -units,
	})
	return err
}

// Release gives back what was reserved for ref. No-op if there is no reservation
// or it was already released.
func (s *Service) Release(ctx context.Context, userID, ref string) error {
	reserve, err := s.store.GetEntryByKey(ctx, "reserve:"+ref)
	if err != nil {
		return fmt.Errorf("look up reservation %s: %w", ref, err)
	}
	if reserve == nil {
		return nil
	}
	if reserve.UserID != userID {
		return fmt.Errorf("reservation %s belongs to another user", ref)
	}
	_, _, err = s.store.ApplyEntry(ctx, storage.CreditEntry{
		UserID:         userID,
		Kind:           KindRelease,
		Ref:            ref,
		IdempotencyKey: "release:" + ref,
		DeltaUnits:     -reserve.DeltaUnits,
	})
	return err
}

// Grant adds units outside a purchase (grant, task_reward, adjust). key makes it idempotent.
func (s *Service) Grant(ctx context.Context, userID string, units int64, kind, key, note string) error {
	if units <= 0 {
		return fmt.Errorf("grant units must be positive, got %d", units)
	}
	switch kind {
	case KindGrant, KindTaskReward, KindAdjust:
	default:
		return fmt.Errorf("invalid grant kind %q", kind)
	}
	_, _, err := s.store.ApplyEntry(ctx, storage.CreditEntry{
		UserID:         userID,
		Kind:           kind,
		IdempotencyKey: key,
		Note:           note,
		DeltaUnits:     units,
	})
	return err
}

// CreditPurchase adds a pack's units for a completed Stripe Checkout Session.
// Idempotent per session, so webhook replays credit once.
func (s *Service) CreditPurchase(ctx context.Context, userID, packID, sessionID string) error {
	if sessionID == "" {
		return errors.New("empty checkout session id")
	}
	pack, err := s.store.GetPack(ctx, packID)
	if err != nil {
		return fmt.Errorf("load credit pack %s: %w", packID, err)
	}
	if pack == nil {
		return fmt.Errorf("%w: %s", ErrUnknownPack, packID)
	}
	_, _, err = s.store.ApplyEntry(ctx, storage.CreditEntry{
		UserID:         userID,
		Kind:           KindPurchase,
		ProviderRef:    sessionID,
		IdempotencyKey: "stripe:" + sessionID,
		Note:           "pack " + pack.ID,
		DeltaUnits:     pack.Units,
	})
	return err
}
