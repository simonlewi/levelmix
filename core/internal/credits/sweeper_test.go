package credits

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/simonlewi/levelmix/pkg/storage"
)

type fakeJobs struct {
	jobs      map[string]*storage.ProcessingJob
	fileState map[string]string
	failGet   bool
}

func (f *fakeJobs) GetJob(_ context.Context, id string) (*storage.ProcessingJob, error) {
	if f.failGet {
		return nil, errors.New("db down")
	}
	j, ok := f.jobs[id]
	if !ok {
		return nil, sql.ErrNoRows
	}
	cp := *j
	return &cp, nil
}

func (f *fakeJobs) UpdateJob(_ context.Context, j *storage.ProcessingJob) error {
	cp := *j
	f.jobs[j.ID] = &cp
	return nil
}

func (f *fakeJobs) UpdateStatus(_ context.Context, fileID, status string) error {
	f.fileState[fileID] = status
	return nil
}

func TestSweep(t *testing.T) {
	ctx := context.Background()
	store := newFakeStore()
	svc := NewService(store)
	jobs := &fakeJobs{jobs: map[string]*storage.ProcessingJob{}, fileState: map[string]string{}}
	user := uuid.NewString()
	if err := svc.Grant(ctx, user, 10000, KindGrant, "test:grant", ""); err != nil {
		t.Fatal(err)
	}

	// addJob creates a job in status at cycle and reserves 100 units for each cycle up to it.
	addJob := func(status string, cycle int) string {
		id := uuid.NewString()
		jobs.jobs[id] = &storage.ProcessingJob{ID: id, AudioFileID: "file-" + id, UserID: user,
			Status: status, BillingSource: SourceCredits, CreditCycle: cycle}
		for c := 0; c <= cycle; c++ {
			if err := svc.ChargeForJob(ctx, user, id, c, 100); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	released := func(id string, cycle int) bool {
		e, _ := store.GetEntryByKey(ctx, "release:"+JobRef(id, cycle))
		return e != nil
	}

	completed := addJob("completed", 0)
	failed := addJob("failed", 0)
	cancelled := addJob("cancelled", 0)
	queued := addJob("queued", 0)
	processing := addJob("processing", 0)
	retried := addJob("completed", 1) // cycle 0 failed and its release was lost; cycle 1 completed
	gone := addJob("queued", 0)
	delete(jobs.jobs, gone)
	weird := addJob("uploaded", 0)
	// Preview unlocks reserve after the job completed (section 2.6 of the preview plan).
	unlocked := addJob("completed", 0)
	jobs.jobs[unlocked].IsPreview = true
	expiredPreview := addJob("expired", 0)
	jobs.jobs[expiredPreview].IsPreview = true

	sw := NewSweeper(store, jobs)

	// Nothing is older than StuckAfter yet.
	if n, err := sw.Sweep(ctx); n != 0 || err != nil {
		t.Fatalf("fresh sweep = %d, %v; want 0, nil", n, err)
	}

	sw.now = func() time.Time { return time.Now().Add(StuckAfter + time.Minute) }
	before, _ := store.GetBalance(ctx, user)
	n, err := sw.Sweep(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n != 7 {
		t.Fatalf("released %d, want 7", n)
	}
	after, _ := store.GetBalance(ctx, user)
	if after-before != 700 {
		t.Fatalf("balance +%d, want +700", after-before)
	}

	for _, c := range []struct {
		name  string
		id    string
		cycle int
		want  bool
	}{
		{"completed keeps charge", completed, 0, false},
		{"failed", failed, 0, true},
		{"cancelled", cancelled, 0, true},
		{"stuck queued", queued, 0, true},
		{"stuck processing", processing, 0, true},
		{"earlier cycle", retried, 0, true},
		{"current completed cycle", retried, 1, false},
		{"job gone", gone, 0, true},
		{"unknown status left alone", weird, 0, false},
		{"unlocked preview keeps charge", unlocked, 0, false},
		{"expired preview refunded", expiredPreview, 0, true},
	} {
		if got := released(c.id, c.cycle); got != c.want {
			t.Errorf("%s: released=%v, want %v", c.name, got, c.want)
		}
	}
	for _, id := range []string{queued, processing} {
		if s := jobs.jobs[id].Status; s != "failed" {
			t.Errorf("stuck job status = %q, want failed", s)
		}
		if s := jobs.fileState["file-"+id]; s != "failed" {
			t.Errorf("stuck file status = %q, want failed", s)
		}
	}
	if s := jobs.jobs[failed].Status; s != "failed" {
		t.Errorf("failed job status changed to %q", s)
	}

	// A second run releases nothing more.
	if n, err := sw.Sweep(ctx); n != 0 || err != nil {
		t.Fatalf("second sweep = %d, %v; want 0, nil", n, err)
	}

	// A storage error on one job does not fail the run.
	addJob("failed", 0)
	jobs.failGet = true
	if n, err := sw.Sweep(ctx); n != 0 || err != nil {
		t.Fatalf("sweep with GetJob error = %d, %v; want 0, nil", n, err)
	}
}

func TestParseJobRef(t *testing.T) {
	id, cycle, err := parseJobRef(JobRef("abc-123", 4))
	if err != nil || id != "abc-123" || cycle != 4 {
		t.Fatalf("parseJobRef = %q, %d, %v", id, cycle, err)
	}
	for _, bad := range []string{"", "abc", ":1", "abc:", "abc:x", "abc:-1"} {
		if _, _, err := parseJobRef(bad); err == nil {
			t.Errorf("parseJobRef(%q) = nil error", bad)
		}
	}
}
