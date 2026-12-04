package credits

import (
	"context"
	"errors"
	"testing"

	"github.com/simonlewi/levelmix/pkg/storage"
)

func TestResolveBilling(t *testing.T) {
	const mb = int64(1024 * 1024)
	ctx := context.Background()
	store := newFakeStore()
	store.balances["rich"] = 10_000
	store.balances["poor"] = 100
	svc := NewService(store)

	cases := []struct {
		name     string
		in       BillingInput
		want     string
		wantCost int64
		wantErr  error
	}{
		{"subscriber with quota", BillingInput{UserID: "poor", Tier: 2, LegacyAllowed: true, Format: "wav", SizeBytes: 900 * mb, DurationSec: 3600}, SourceSubscription, 0, nil},
		{"pro subscriber with quota", BillingInput{UserID: "poor", Tier: 3, LegacyAllowed: true, Format: "flac", SizeBytes: mb, DurationSec: 60}, SourceSubscription, 0, nil},
		{"subscriber over quota with credits", BillingInput{UserID: "rich", Tier: 2, Format: "wav", SizeBytes: mb, DurationSec: 600}, SourceCredits, 600, nil},
		{"subscriber over quota without credits", BillingInput{UserID: "poor", Tier: 2, Format: "wav", SizeBytes: mb, DurationSec: 600}, "", 600, storage.ErrInsufficientCredits},
		{"free mp3 within limits", BillingInput{UserID: "poor", Tier: 1, LegacyAllowed: true, Format: "mp3", SizeBytes: 10 * mb, DurationSec: 600}, SourceFreeQuota, 0, nil},
		{"free wav with credits", BillingInput{UserID: "rich", Tier: 1, Format: "WAV", SizeBytes: 400 * mb, DurationSec: 1200}, SourceCredits, 1200, nil},
		{"free wav without credits", BillingInput{UserID: "poor", Tier: 1, Format: "wav", SizeBytes: mb, DurationSec: 1200}, "", 1200, storage.ErrInsufficientCredits},
		{"free balance exactly covers cost", BillingInput{UserID: "poor", Tier: 1, Format: "mp3", SizeBytes: mb, DurationSec: 100}, SourceCredits, 100, nil},
		{"anonymous never uses credits", BillingInput{Tier: 1, Format: "wav", SizeBytes: mb, DurationSec: 60}, "", 60, storage.ErrInsufficientCredits},
		{"unsupported format", BillingInput{UserID: "rich", Tier: 1, Format: "ogg", SizeBytes: mb, DurationSec: 60}, "", 0, ErrNotCreditEligible},
		{"over 5GB", BillingInput{UserID: "rich", Tier: 1, Format: "wav", SizeBytes: MaxCreditFileBytes + 1, DurationSec: 60}, "", 0, ErrNotCreditEligible},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := svc.ResolveBilling(ctx, tc.in)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if got.Source != tc.want || got.CostUnits != tc.wantCost {
				t.Fatalf("got %+v, want source=%q cost=%d", got, tc.want, tc.wantCost)
			}
		})
	}
}

func TestChargeAndRefundForJob(t *testing.T) {
	ctx := context.Background()
	store := newFakeStore()
	store.balances["u"] = 1000
	svc := NewService(store)

	if err := svc.ChargeForJob(ctx, "u", "job1", 0, 600); err != nil {
		t.Fatal(err)
	}
	if err := svc.RefundForJob(ctx, "u", "job1", 0); err != nil {
		t.Fatal(err)
	}
	// manual retry: new cycle reserves again
	if err := svc.ChargeForJob(ctx, "u", "job1", 1, 600); err != nil {
		t.Fatal(err)
	}
	// refunding the old cycle again changes nothing
	if err := svc.RefundForJob(ctx, "u", "job1", 0); err != nil {
		t.Fatal(err)
	}
	if b := store.balances["u"]; b != 400 {
		t.Fatalf("balance = %d, want 400", b)
	}

	for _, tc := range []struct {
		cycle int
		want  int64
	}{{0, 0}, {1, 600}, {2, 0}} { // refunded, charged, never reserved
		got, err := svc.ChargedForJob(ctx, "job1", tc.cycle)
		if err != nil || got != tc.want {
			t.Fatalf("ChargedForJob cycle %d = %d, %v; want %d", tc.cycle, got, err, tc.want)
		}
	}
}
