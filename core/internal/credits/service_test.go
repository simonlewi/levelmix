package credits

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/simonlewi/levelmix/pkg/storage"
)

// fakeStore is an in-memory CreditStorage with the same semantics as ApplyEntry's SQL.
type fakeStore struct {
	mu       sync.Mutex
	balances map[string]int64
	ledger   []storage.CreditEntry
}

func newFakeStore() *fakeStore {
	return &fakeStore{balances: map[string]int64{}}
}

func (f *fakeStore) GetBalance(_ context.Context, userID string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.balances[userID], nil
}

func (f *fakeStore) ApplyEntry(_ context.Context, e storage.CreditEntry) (bool, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, x := range f.ledger {
		if x.IdempotencyKey == e.IdempotencyKey {
			return false, f.balances[e.UserID], nil
		}
	}
	if f.balances[e.UserID]+e.DeltaUnits < 0 {
		return false, 0, storage.ErrInsufficientCredits
	}
	e.CreatedAt = time.Now()
	f.ledger = append(f.ledger, e)
	f.balances[e.UserID] += e.DeltaUnits
	return true, f.balances[e.UserID], nil
}

func (f *fakeStore) GetEntryByKey(_ context.Context, key string) (*storage.CreditEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, x := range f.ledger {
		if x.IdempotencyKey == key {
			return &x, nil
		}
	}
	return nil, nil
}

func (f *fakeStore) ListEntries(_ context.Context, userID string, limit, offset int) ([]storage.CreditEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []storage.CreditEntry
	for i := len(f.ledger) - 1; i >= 0; i-- {
		if f.ledger[i].UserID == userID {
			out = append(out, f.ledger[i])
		}
	}
	if offset >= len(out) {
		return nil, nil
	}
	out = out[offset:]
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *fakeStore) GetRates(context.Context) (map[string]int64, error) {
	return map[string]int64{"audio": 1, "video": 3}, nil
}

var fakePacks = []storage.CreditPack{
	{ID: "small", Name: "Small", Credits: 40, Units: 7200, IsActive: true, SortOrder: 1},
	{ID: "standard", Name: "Standard", Credits: 120, Units: 21600, IsActive: true, SortOrder: 2},
}

func (f *fakeStore) ListPacks(context.Context) ([]storage.CreditPack, error) {
	return fakePacks, nil
}

func (f *fakeStore) GetPack(_ context.Context, id string) (*storage.CreditPack, error) {
	for _, p := range fakePacks {
		if p.ID == id {
			return &p, nil
		}
	}
	return nil, nil
}

func (f *fakeStore) ListOpenReservations(_ context.Context, olderThan time.Time) ([]storage.CreditEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	released := map[string]bool{}
	for _, x := range f.ledger {
		if x.Kind == KindRelease {
			released[x.Ref] = true
		}
	}
	var out []storage.CreditEntry
	for _, x := range f.ledger {
		if x.Kind == KindReserve && x.CreatedAt.Before(olderThan) && !released[x.Ref] {
			out = append(out, x)
		}
	}
	return out, nil
}

func TestServiceFakeStore(t *testing.T) {
	runSuite(t, testEnv{
		store:   newFakeStore(),
		newUser: func(*testing.T) string { return uuid.NewString() },
	})
}

func (f *fakeStore) HasPurchase(_ context.Context, userID string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, e := range f.ledger {
		if e.UserID == userID && e.Kind == "purchase" {
			return true, nil
		}
	}
	return false, nil
}
