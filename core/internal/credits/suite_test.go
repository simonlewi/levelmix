package credits

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/simonlewi/levelmix/pkg/storage"
)

// testEnv is a CreditStorage plus a way to get a fresh user with an empty balance.
type testEnv struct {
	store   storage.CreditStorage
	newUser func(t *testing.T) string
}

// runSuite runs the PR 1 credit scenarios against any CreditStorage.
func runSuite(t *testing.T, env testEnv) {
	ctx := context.Background()
	svc := NewService(env.store)

	balance := func(t *testing.T, userID string) int64 {
		t.Helper()
		b, err := env.store.GetBalance(ctx, userID)
		if err != nil {
			t.Fatalf("GetBalance: %v", err)
		}
		return b
	}
	entries := func(t *testing.T, userID string) []storage.CreditEntry {
		t.Helper()
		es, err := env.store.ListEntries(ctx, userID, 100, 0)
		if err != nil {
			t.Fatalf("ListEntries: %v", err)
		}
		return es
	}
	grant := func(t *testing.T, userID string, units int64) {
		t.Helper()
		if err := svc.Grant(ctx, userID, units, KindGrant, "test:"+uuid.NewString(), "test"); err != nil {
			t.Fatalf("Grant: %v", err)
		}
	}

	t.Run("same idempotency key twice applies once", func(t *testing.T) {
		u := env.newUser(t)
		e := storage.CreditEntry{UserID: u, Kind: KindGrant, IdempotencyKey: "test:" + uuid.NewString(), DeltaUnits: 500}
		applied, bal, err := env.store.ApplyEntry(ctx, e)
		if err != nil || !applied || bal != 500 {
			t.Fatalf("first apply: applied=%v bal=%d err=%v", applied, bal, err)
		}
		applied, bal, err = env.store.ApplyEntry(ctx, e)
		if err != nil || applied || bal != 500 {
			t.Fatalf("second apply: applied=%v bal=%d err=%v, want false/500/nil", applied, bal, err)
		}
		if n := len(entries(t, u)); n != 1 {
			t.Fatalf("ledger rows = %d, want 1", n)
		}
	})

	t.Run("reserve with insufficient balance writes nothing", func(t *testing.T) {
		u := env.newUser(t)
		grant(t, u, 100)
		err := svc.Reserve(ctx, u, JobRef(uuid.NewString(), 0), 101)
		if !errors.Is(err, storage.ErrInsufficientCredits) {
			t.Fatalf("err = %v, want ErrInsufficientCredits", err)
		}
		if b := balance(t, u); b != 100 {
			t.Fatalf("balance = %d, want 100", b)
		}
		if n := len(entries(t, u)); n != 1 {
			t.Fatalf("ledger rows = %d, want 1 (the grant)", n)
		}
	})

	t.Run("reserve with no account at all", func(t *testing.T) {
		u := env.newUser(t)
		err := svc.Reserve(ctx, u, JobRef(uuid.NewString(), 0), 1)
		if !errors.Is(err, storage.ErrInsufficientCredits) {
			t.Fatalf("err = %v, want ErrInsufficientCredits", err)
		}
		if n := len(entries(t, u)); n != 0 {
			t.Fatalf("ledger rows = %d, want 0", n)
		}
	})

	t.Run("20 concurrent reserves, balance fits exactly 5", func(t *testing.T) {
		u := env.newUser(t)
		const cost = 180
		grant(t, u, 5*cost)

		var ok, insufficient atomic.Int32
		var wg sync.WaitGroup
		errs := make(chan error, 20)
		for i := 0; i < 20; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				err := svc.Reserve(ctx, u, JobRef(uuid.NewString(), 0), cost)
				switch {
				case err == nil:
					ok.Add(1)
				case errors.Is(err, storage.ErrInsufficientCredits):
					insufficient.Add(1)
				default:
					errs <- err
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Errorf("unexpected error: %v", err)
		}
		if ok.Load() != 5 || insufficient.Load() != 15 {
			t.Fatalf("succeeded=%d insufficient=%d, want 5/15", ok.Load(), insufficient.Load())
		}
		if b := balance(t, u); b != 0 {
			t.Fatalf("balance = %d, want 0", b)
		}
		if n := len(entries(t, u)); n != 6 {
			t.Fatalf("ledger rows = %d, want 6 (grant + 5 reserves)", n)
		}
	})

	t.Run("release twice restores once", func(t *testing.T) {
		u := env.newUser(t)
		grant(t, u, 1000)
		ref := JobRef(uuid.NewString(), 0)
		if err := svc.Reserve(ctx, u, ref, 300); err != nil {
			t.Fatalf("Reserve: %v", err)
		}
		if err := svc.Reserve(ctx, u, ref, 300); err != nil {
			t.Fatalf("repeat Reserve: %v", err)
		}
		if b := balance(t, u); b != 700 {
			t.Fatalf("after reserve balance = %d, want 700", b)
		}
		for i := 0; i < 2; i++ {
			if err := svc.Release(ctx, u, ref); err != nil {
				t.Fatalf("Release #%d: %v", i+1, err)
			}
		}
		if b := balance(t, u); b != 1000 {
			t.Fatalf("after release balance = %d, want 1000", b)
		}
	})

	t.Run("release without reserve is a no-op", func(t *testing.T) {
		u := env.newUser(t)
		grant(t, u, 50)
		if err := svc.Release(ctx, u, JobRef(uuid.NewString(), 0)); err != nil {
			t.Fatalf("Release: %v", err)
		}
		if b := balance(t, u); b != 50 {
			t.Fatalf("balance = %d, want 50", b)
		}
		if n := len(entries(t, u)); n != 1 {
			t.Fatalf("ledger rows = %d, want 1", n)
		}
	})

	t.Run("release refuses another user's reservation", func(t *testing.T) {
		owner, other := env.newUser(t), env.newUser(t)
		grant(t, owner, 100)
		ref := JobRef(uuid.NewString(), 0)
		if err := svc.Reserve(ctx, owner, ref, 100); err != nil {
			t.Fatalf("Reserve: %v", err)
		}
		if err := svc.Release(ctx, other, ref); err == nil {
			t.Fatal("Release by another user succeeded")
		}
		if b := balance(t, other); b != 0 {
			t.Fatalf("other balance = %d, want 0", b)
		}
	})

	t.Run("retry cycle: reserve, fail, release, retry reserves again", func(t *testing.T) {
		u := env.newUser(t)
		grant(t, u, 400)
		job := uuid.NewString()
		if err := svc.Reserve(ctx, u, JobRef(job, 0), 300); err != nil {
			t.Fatalf("Reserve cycle 0: %v", err)
		}
		if err := svc.Release(ctx, u, JobRef(job, 0)); err != nil {
			t.Fatalf("Release cycle 0: %v", err)
		}
		if err := svc.Reserve(ctx, u, JobRef(job, 1), 300); err != nil {
			t.Fatalf("Reserve cycle 1: %v", err)
		}
		if b := balance(t, u); b != 100 {
			t.Fatalf("balance = %d, want 100", b)
		}
		if n := len(entries(t, u)); n != 4 {
			t.Fatalf("ledger rows = %d, want 4", n)
		}
	})

	t.Run("purchase credits pack once per session", func(t *testing.T) {
		u := env.newUser(t)
		session := "cs_test_" + uuid.NewString()
		for i := 0; i < 3; i++ {
			if err := svc.CreditPurchase(ctx, u, "standard", session); err != nil {
				t.Fatalf("CreditPurchase #%d: %v", i+1, err)
			}
		}
		if b := balance(t, u); b != 21600 {
			t.Fatalf("balance = %d, want 21600", b)
		}
		e, err := env.store.GetEntryByKey(ctx, "stripe:"+session)
		if err != nil || e == nil || e.ProviderRef != session || e.Kind != KindPurchase {
			t.Fatalf("purchase entry = %+v, err=%v", e, err)
		}
		if err := svc.CreditPurchase(ctx, u, "no-such-pack", "cs_test_"+uuid.NewString()); !errors.Is(err, ErrUnknownPack) {
			t.Fatalf("unknown pack err = %v, want ErrUnknownPack", err)
		}
	})

	t.Run("cost uses rates", func(t *testing.T) {
		for _, c := range []struct {
			media string
			sec   int
			want  int64
		}{{"audio", 180, 180}, {"video", 60, 180}, {"audio", 0, 0}} {
			got, err := svc.Cost(ctx, c.media, c.sec)
			if err != nil || got != c.want {
				t.Errorf("Cost(%s, %d) = %d, %v; want %d", c.media, c.sec, got, err, c.want)
			}
		}
		if _, err := svc.Cost(ctx, "image", 10); err == nil {
			t.Error("Cost for unknown media type succeeded")
		}
	})
}
