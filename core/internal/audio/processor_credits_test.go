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
	if _, ok := m["is_preview"]; ok {
		t.Fatal("is_preview present in non-preview payload")
	}
	if _, ok := m["priority"]; ok {
		t.Fatal("priority present in non-preview payload")
	}
}

func TestStaleTaskReason(t *testing.T) {
	for _, c := range []struct {
		name      string
		status    string
		billing   string
		taskCycle int
		jobCycle  int
		skip      bool
	}{
		{"queued runs", "queued", "", 0, 0, false},
		{"processing (asynq retry) runs", "processing", "credits", 1, 1, false},
		{"failed skipped", "failed", "credits", 0, 0, true},
		{"cancelled skipped", "cancelled", "", 0, 0, true},
		{"completed skipped", "completed", "", 0, 0, true},
		{"expired preview skipped", "expired", "", 0, 0, true},
		{"older credit cycle skipped", "queued", "credits", 0, 1, true},
		{"cycle ignored for non-credit jobs", "queued", "", 0, 1, false},
	} {
		task := ProcessTask{BillingSource: c.billing, CreditCycle: c.taskCycle}
		job := &storage.ProcessingJob{Status: c.status, CreditCycle: c.jobCycle}
		if got := staleTaskReason(task, job) != ""; got != c.skip {
			t.Errorf("%s: skip=%v, want %v", c.name, got, c.skip)
		}
	}
}

func TestHandleAudioProcessSkipsEndedJob(t *testing.T) {
	meta := &fakeJobMeta{job: &storage.ProcessingJob{ID: "j1", Status: "failed", BillingSource: "credits", CreditCycle: 2}}
	p := &Processor{metadataStorage: meta}
	b, _ := json.Marshal(ProcessTask{JobID: "j1", FileID: "f1", UserID: "u1", TargetLUFS: -14, BillingSource: "credits", CreditCycle: 2})
	if err := p.HandleAudioProcess(context.Background(), asynq.NewTask(TypeAudioProcess, b)); err != nil {
		t.Fatalf("err = %v, want nil (skipped)", err)
	}
	if meta.job.Status != "failed" {
		t.Fatalf("status = %q, want failed (untouched)", meta.job.Status)
	}
}
