package audio

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/hibiken/asynq"

	"github.com/simonlewi/levelmix/pkg/storage"
)

type fakeJobMeta struct {
	storage.MetadataStorage // unused methods panic
	job                     *storage.ProcessingJob
}

func (f *fakeJobMeta) GetJob(context.Context, string) (*storage.ProcessingJob, error) {
	j := *f.job
	return &j, nil
}

func (f *fakeJobMeta) UpdateJob(_ context.Context, j *storage.ProcessingJob) error {
	f.job = j
	return nil
}

type refundCall struct {
	user, job string
	cycle     int
}

func newCreditTask(t *testing.T, billing string) *asynq.Task {
	t.Helper()
	b, err := json.Marshal(ProcessTask{JobID: "j1", FileID: "f1", UserID: "u1", BillingSource: billing, CreditCycle: 2})
	if err != nil {
		t.Fatal(err)
	}
	return asynq.NewTask(TypeAudioProcess, b)
}

func TestHandleFinalFailure(t *testing.T) {
	setup := func(status string) (*Processor, *fakeJobMeta, *[]refundCall) {
		meta := &fakeJobMeta{job: &storage.ProcessingJob{ID: "j1", Status: status, BillingSource: "credits"}}
		var calls []refundCall
		p := &Processor{metadataStorage: meta}
		p.EnableCreditRefunds(func(_ context.Context, u, j string, c int) error {
			calls = append(calls, refundCall{u, j, c})
			return nil
		})
		return p, meta, &calls
	}

	t.Run("credit job stuck in processing is failed and refunded for its cycle", func(t *testing.T) {
		p, meta, calls := setup("processing")
		p.handleFinalFailure(context.Background(), newCreditTask(t, "credits"))
		if meta.job.Status != "failed" {
			t.Fatalf("status = %q, want failed", meta.job.Status)
		}
		if len(*calls) != 1 || (*calls)[0] != (refundCall{"u1", "j1", 2}) {
			t.Fatalf("refunds = %+v", *calls)
		}
	})

	t.Run("cancelled job keeps its status", func(t *testing.T) {
		p, meta, calls := setup("cancelled")
		p.handleFinalFailure(context.Background(), newCreditTask(t, "credits"))
		if meta.job.Status != "cancelled" || len(*calls) != 1 {
			t.Fatalf("status=%q refunds=%d", meta.job.Status, len(*calls))
		}
	})

	t.Run("non-credit job is ignored", func(t *testing.T) {
		p, meta, calls := setup("processing")
		p.handleFinalFailure(context.Background(), newCreditTask(t, ""))
		if meta.job.Status != "processing" || len(*calls) != 0 {
			t.Fatalf("status=%q refunds=%d", meta.job.Status, len(*calls))
		}
	})

	t.Run("flag off: nil refunder does nothing", func(t *testing.T) {
		meta := &fakeJobMeta{job: &storage.ProcessingJob{ID: "j1", Status: "processing"}}
		p := &Processor{metadataStorage: meta}
		p.handleFinalFailure(context.Background(), newCreditTask(t, "credits"))
		if meta.job.Status != "processing" {
			t.Fatalf("status changed with credits off")
		}
	})
}

func TestProcessTaskPayloadUnchangedWithoutCredits(t *testing.T) {
	b, _ := json.Marshal(ProcessTask{JobID: "j"})
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	if _, ok := m["billing_source"]; ok {
		t.Fatal("billing_source present in non-credit payload")
	}
	if _, ok := m["credit_cycle"]; ok {
		t.Fatal("credit_cycle present in non-credit payload")
	}
}
