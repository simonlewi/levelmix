package credits

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/hibiken/asynq"

	"github.com/simonlewi/levelmix/pkg/storage"
)

// TypeSweep is the Asynq task that releases reservations of jobs that will never complete.
const TypeSweep = "credits:sweep"

// StuckAfter is how old a reservation must be before the sweeper looks at it.
// A job still queued or processing this long after its reserve is treated as stuck.
const StuckAfter = 2 * time.Hour

// SweepJobs is the part of MetadataStorage the sweeper needs.
type SweepJobs interface {
	GetJob(ctx context.Context, jobID string) (*storage.ProcessingJob, error)
	UpdateJob(ctx context.Context, job *storage.ProcessingJob) error
	UpdateStatus(ctx context.Context, fileID, status string) error
}

type Sweeper struct {
	store storage.CreditStorage
	svc   *Service
	jobs  SweepJobs
	now   func() time.Time
}

func NewSweeper(store storage.CreditStorage, jobs SweepJobs) *Sweeper {
	return &Sweeper{store: store, svc: NewService(store), jobs: jobs, now: time.Now}
}

// HandleTask is the Asynq handler for TypeSweep.
func (s *Sweeper) HandleTask(ctx context.Context, _ *asynq.Task) error {
	released, err := s.Sweep(ctx)
	if released > 0 {
		log.Printf("[INFO] credits sweep: released %d reservation(s)", released)
	}
	return err
}

// Sweep releases every open reservation older than StuckAfter whose job failed,
// was cancelled, is gone, belongs to an earlier retry cycle, or is stuck queued/processing.
// Completed jobs keep their reservation: that is the charge. One bad entry does not
// stop the others; it is logged and picked up again next run.
func (s *Sweeper) Sweep(ctx context.Context) (released int, err error) {
	open, err := s.store.ListOpenReservations(ctx, s.now().Add(-StuckAfter))
	if err != nil {
		return 0, fmt.Errorf("list open reservations: %w", err)
	}
	for _, e := range open {
		ok, err := s.sweepOne(ctx, e)
		if err != nil {
			log.Printf("[ERROR] credits sweep: reservation %s: %v", e.Ref, err)
			continue
		}
		if ok {
			released++
		}
	}
	return released, nil
}

func (s *Sweeper) sweepOne(ctx context.Context, e storage.CreditEntry) (bool, error) {
	if e.UserID == "" {
		return false, nil // account deleted: remaining credits are forfeited
	}
	jobID, cycle, err := parseJobRef(e.Ref)
	if err != nil {
		return false, err
	}

	job, err := s.jobs.GetJob(ctx, jobID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// Jobs are only deleted after a cancel (which releases first), so the
		// release must have failed there.
	case err != nil:
		return false, fmt.Errorf("load job: %w", err)
	case cycle < job.CreditCycle:
		// An earlier cycle: retry only starts from a failed job.
	case job.Status == "completed":
		return false, nil
	case job.Status == "failed" || job.Status == "cancelled":
	case job.Status == "expired":
		// An unpaid preview whose unlock was charged but never marked: it was not delivered.
	case job.Status == "queued" || job.Status == "processing":
		msg := "Processing failed"
		job.Status = "failed"
		job.ErrorMessage = &msg
		if err := s.jobs.UpdateJob(ctx, job); err != nil {
			return false, fmt.Errorf("mark job failed: %w", err)
		}
		if err := s.jobs.UpdateStatus(ctx, job.AudioFileID, "failed"); err != nil {
			log.Printf("[WARN] credits sweep: mark file %s failed: %v", job.AudioFileID, err)
		}
	default:
		return false, fmt.Errorf("unexpected job status %q", job.Status)
	}

	if err := s.svc.RefundForJob(ctx, e.UserID, jobID, cycle); err != nil {
		return false, fmt.Errorf("release: %w", err)
	}
	log.Printf("[INFO] credits sweep: released job %s cycle %d (%d units)", jobID, cycle, -e.DeltaUnits)
	return true, nil
}

// parseJobRef splits a JobRef ("{jobID}:{cycle}") back into its parts.
func parseJobRef(ref string) (jobID string, cycle int, err error) {
	i := strings.LastIndexByte(ref, ':')
	if i <= 0 {
		return "", 0, fmt.Errorf("malformed job ref %q", ref)
	}
	cycle, err = strconv.Atoi(ref[i+1:])
	if err != nil || cycle < 0 {
		return "", 0, fmt.Errorf("malformed job ref %q", ref)
	}
	return ref[:i], cycle, nil
}
