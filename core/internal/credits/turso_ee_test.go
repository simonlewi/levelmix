//go:build ee

package credits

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

// TestServiceTurso runs the suite against the DEV Turso database from the repo's .env.dev.
// It refuses any URL without "-dev" and skips when no dev credentials are present.
//
//	go test -tags ee ./core/internal/credits/
func TestServiceTurso(t *testing.T) {
	ts, db := openDevDB(t)
	ctx := context.Background()

	var users []string
	t.Cleanup(func() {
		for _, u := range users {
			// Delete ledger rows first; DeleteUser would only null their user_id.
			if _, err := db.Exec(`DELETE FROM credit_ledger WHERE user_id = ?`, u); err != nil {
				t.Errorf("cleanup ledger %s: %v", u, err)
			}
			if err := ts.DeleteUser(ctx, u); err != nil {
				t.Errorf("cleanup user %s: %v", u, err)
			}
		}
	})

	runSuite(t, testEnv{
		store: ts,
		newUser: func(t *testing.T) string {
			id := uuid.NewString()
			now := time.Now()
			if err := ts.CreateUser(ctx, &storage.User{
				ID: id, Email: "credits-test-" + id + "@example.invalid",
				AuthProvider: "email", SubscriptionTier: 1, CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				t.Fatalf("CreateUser: %v", err)
			}
			users = append(users, id)
			return id
		},
	})

	t.Run("open reservations", func(t *testing.T) {
		svc := NewService(ts)
		u := uuid.NewString()
		now := time.Now()
		if err := ts.CreateUser(ctx, &storage.User{ID: u, Email: "credits-test-" + u + "@example.invalid",
			AuthProvider: "email", SubscriptionTier: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatalf("CreateUser: %v", err)
		}
		users = append(users, u)
		if err := svc.Grant(ctx, u, 100, KindGrant, "test:"+uuid.NewString(), ""); err != nil {
			t.Fatal(err)
		}
		open, released := JobRef(uuid.NewString(), 0), JobRef(uuid.NewString(), 0)
		for _, ref := range []string{open, released} {
			if err := svc.Reserve(ctx, u, ref, 10); err != nil {
				t.Fatal(err)
			}
		}
		if err := svc.Release(ctx, u, released); err != nil {
			t.Fatal(err)
		}

		refs := func(olderThan time.Time) map[string]bool {
			es, err := ts.ListOpenReservations(ctx, olderThan)
			if err != nil {
				t.Fatalf("ListOpenReservations: %v", err)
			}
			m := map[string]bool{}
			for _, e := range es {
				m[e.Ref] = true
			}
			return m
		}
		// created_at has 1s resolution; look slightly ahead so this run's rows qualify.
		got := refs(time.Now().Add(5 * time.Second))
		if !got[open] || got[released] {
			t.Fatalf("open=%v released=%v, want true/false", got[open], got[released])
		}
		if refs(time.Now().Add(-time.Hour))[open] {
			t.Fatal("fresh reservation reported as older than 1h")
		}
	})

	t.Run("sweeper", func(t *testing.T) {
		svc := NewService(ts)
		u := uuid.NewString()
		now := time.Now()
		if err := ts.CreateUser(ctx, &storage.User{ID: u, Email: "credits-test-" + u + "@example.invalid",
			AuthProvider: "email", SubscriptionTier: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatalf("CreateUser: %v", err)
		}
		users = append(users, u)
		if err := svc.Grant(ctx, u, 1000, KindGrant, "test:"+uuid.NewString(), ""); err != nil {
			t.Fatal(err)
		}

		newJob := func(status string) string {
			fileID, jobID := uuid.NewString(), uuid.NewString()
			dur := 100
			if err := ts.CreateAudioFile(ctx, &storage.AudioFile{ID: fileID, UserID: &u, OriginalFilename: "t.mp3",
				Format: "mp3", Status: status, LUFSTarget: -14, DurationSeconds: &dur, CreatedAt: now, UpdatedAt: now}); err != nil {
				t.Fatalf("CreateAudioFile: %v", err)
			}
			t.Cleanup(func() { ts.DeleteAudioFile(ctx, fileID) })
			if err := ts.CreateJob(ctx, &storage.ProcessingJob{ID: jobID, AudioFileID: fileID, UserID: u,
				Status: status, CreatedAt: now, BillingSource: SourceCredits}); err != nil {
				t.Fatalf("CreateJob: %v", err)
			}
			if err := svc.ChargeForJob(ctx, u, jobID, 0, 100); err != nil {
				t.Fatal(err)
			}
			return jobID
		}
		completed, failed, queued := newJob("completed"), newJob("failed"), newJob("queued")

		open, err := ts.ListOpenReservations(ctx, time.Now().Add(5*time.Second))
		if err != nil {
			t.Fatalf("ListOpenReservations: %v", err)
		}
		got := map[string]bool{}
		for _, e := range open {
			got[e.Ref] = true
		}
		if got[JobRef(completed, 0)] || !got[JobRef(failed, 0)] || !got[JobRef(queued, 0)] {
			t.Fatalf("open: completed=%v failed=%v queued=%v, want false/true/true",
				got[JobRef(completed, 0)], got[JobRef(failed, 0)], got[JobRef(queued, 0)])
		}

		sw := NewSweeper(onlyUser{ts, u}, ts)
		sw.now = func() time.Time { return time.Now().Add(StuckAfter + 5*time.Second) }
		if n, err := sw.Sweep(ctx); n != 2 || err != nil {
			t.Fatalf("Sweep = %d, %v; want 2, nil", n, err)
		}
		if b, _ := ts.GetBalance(ctx, u); b != 900 {
			t.Fatalf("balance = %d, want 900 (completed job keeps its charge)", b)
		}
		if j, _ := ts.GetJob(ctx, queued); j == nil || j.Status != "failed" {
			t.Fatalf("stuck job = %+v, want failed", j)
		}
		if n, err := sw.Sweep(ctx); n != 0 || err != nil {
			t.Fatalf("second Sweep = %d, %v; want 0, nil", n, err)
		}
	})

	t.Run("failed reserve creates no account row", func(t *testing.T) {
		u := uuid.NewString()
		now := time.Now()
		if err := ts.CreateUser(ctx, &storage.User{ID: u, Email: "credits-test-" + u + "@example.invalid",
			AuthProvider: "email", SubscriptionTier: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatalf("CreateUser: %v", err)
		}
		users = append(users, u)
		if err := NewService(ts).Reserve(ctx, u, JobRef(uuid.NewString(), 0), 1); !errors.Is(err, storage.ErrInsufficientCredits) {
			t.Fatalf("err = %v, want ErrInsufficientCredits", err)
		}
		var n int
		db.QueryRow(`SELECT COUNT(*) FROM credit_accounts WHERE user_id = ?`, u).Scan(&n)
		if n != 0 {
			t.Fatalf("credit_accounts rows = %d, want 0", n)
		}
	})

	t.Run("packs and rates seeded", func(t *testing.T) {
		packs, err := ts.ListPacks(ctx)
		if err != nil || len(packs) != 2 || packs[0].ID != "small" || packs[1].Units != 21600 {
			t.Fatalf("ListPacks = %+v, %v", packs, err)
		}
		if p, err := ts.GetPack(ctx, "nope"); p != nil || err != nil {
			t.Fatalf("GetPack(nope) = %+v, %v", p, err)
		}
	})

	t.Run("ledger survives account deletion", func(t *testing.T) {
		svc := NewService(ts)
		u := uuid.NewString()
		now := time.Now()
		if err := ts.CreateUser(ctx, &storage.User{ID: u, Email: "credits-test-" + u + "@example.invalid",
			AuthProvider: "email", SubscriptionTier: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatalf("CreateUser: %v", err)
		}
		key := "test:" + uuid.NewString()
		if err := svc.Grant(ctx, u, 100, KindGrant, key, ""); err != nil {
			t.Fatal(err)
		}
		if err := ts.DeleteUser(ctx, u); err != nil {
			t.Fatalf("DeleteUser: %v", err)
		}
		defer db.Exec(`DELETE FROM credit_ledger WHERE idempotency_key = ?`, key)
		e, err := ts.GetEntryByKey(ctx, key)
		if err != nil || e == nil || e.UserID != "" {
			t.Fatalf("entry after delete = %+v, %v; want kept with empty user", e, err)
		}
		var n int
		db.QueryRow(`SELECT COUNT(*) FROM credit_accounts WHERE user_id = ?`, u).Scan(&n)
		if n != 0 {
			t.Fatalf("credit_accounts rows = %d, want 0 (cascade)", n)
		}
	})
}

// onlyUser limits ListOpenReservations to one user so a test sweep never
// touches other rows in the shared dev database.
type onlyUser struct {
	storage.CreditStorage
	userID string
}

func (o onlyUser) ListOpenReservations(ctx context.Context, olderThan time.Time) ([]storage.CreditEntry, error) {
	all, err := o.CreditStorage.ListOpenReservations(ctx, olderThan)
	var mine []storage.CreditEntry
	for _, e := range all {
		if e.UserID == o.userID {
			mine = append(mine, e)
		}
	}
	return mine, err
}

func openDevDB(t *testing.T) (*ee_storage.TursoStorage, *sql.DB) {
	t.Helper()
	if err := godotenv.Overload("../../../.env.dev"); err != nil && !errors.Is(err, os.ErrNotExist) {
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
	t.Cleanup(func() { db.Close() })
	return ts, db
}
