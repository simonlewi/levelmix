package previews

import (
	"context"
	"errors"
	"sort"
	"testing"
	"time"

	"github.com/simonlewi/levelmix/core/internal/audio"
	"github.com/simonlewi/levelmix/pkg/storage"
)

// fakeMeta mirrors the SQL of the preview storage methods on an in-memory job list.
type fakeMeta struct {
	storage.MetadataStorage // unused methods panic
	jobs                    []*storage.ProcessingJob
	files                   map[string]*storage.AudioFile
	secondsUsed             int
	expiredArgs             [2]time.Time
}

func (f *fakeMeta) ListPendingPreviews(_ context.Context, userID string) ([]*storage.ProcessingJob, error) {
	var out []*storage.ProcessingJob
	for _, j := range f.jobs {
		if j.UserID == userID && j.IsPreview && j.UnlockedAt == nil &&
			(j.Status == "queued" || j.Status == "processing" || j.Status == "completed") {
			c := *j
			out = append(out, &c)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].CreatedAt.Before(out[b].CreatedAt) })
	return out, nil
}

func (f *fakeMeta) PreviewSecondsSince(context.Context, string, time.Time) (int, error) {
	return f.secondsUsed, nil
}

func (f *fakeMeta) ListExpiredPreviews(_ context.Context, now, failedBefore time.Time) ([]*storage.ProcessingJob, error) {
	f.expiredArgs = [2]time.Time{now, failedBefore}
	var out []*storage.ProcessingJob
	for _, j := range f.jobs {
		if j.IsPreview && j.UnlockedAt == nil && j.Status == "completed" &&
			j.PreviewExpiresAt != nil && !j.PreviewExpiresAt.After(now) {
			c := *j
			out = append(out, &c)
		}
	}
	return out, nil
}

func (f *fakeMeta) ExpirePreview(_ context.Context, jobID string) (bool, error) {
	for _, j := range f.jobs {
		if j.ID == jobID && j.IsPreview && j.UnlockedAt == nil {
			j.Status = "expired"
			return true, nil
		}
	}
	return false, nil
}

func (f *fakeMeta) GetAudioFile(_ context.Context, id string) (*storage.AudioFile, error) {
	if file, ok := f.files[id]; ok {
		return file, nil
	}
	return nil, errors.New("not found")
}

func (f *fakeMeta) UpdateStatus(_ context.Context, id, status string) error {
	f.files[id].Status = status
	return nil
}

func (f *fakeMeta) job(id string) *storage.ProcessingJob {
	for _, j := range f.jobs {
		if j.ID == id {
			return j
		}
	}
	return nil
}

type fakeFiles struct {
	storage.AudioStorage // unused methods panic
	deleted              map[string]bool
}

func (f *fakeFiles) GetUploadKey(id, format string) string { return "uploads/" + id + "." + format }
func (f *fakeFiles) GetProcessedKey(id, format string) string {
	return "processed/" + id + "." + format
}
func (f *fakeFiles) Delete(_ context.Context, key string) error {
	f.deleted[key] = true
	return nil
}

type setup struct {
	m         *Manager
	meta      *fakeMeta
	files     *fakeFiles
	cancelled []string
}

func newSetup() *setup {
	s := &setup{
		meta:  &fakeMeta{files: map[string]*storage.AudioFile{}},
		files: &fakeFiles{deleted: map[string]bool{}},
	}
	s.m = NewManager(s.files, s.meta, nil, nil)
	s.m.cancel = func(_ context.Context, fileID string) { s.cancelled = append(s.cancelled, fileID) }
	return s
}

// add creates a wav file and a preview job on it for user u1.
func (s *setup) add(id, status string, created time.Time) *storage.ProcessingJob {
	s.meta.files["f-"+id] = &storage.AudioFile{ID: "f-" + id, Format: "wav", Status: "completed"}
	j := &storage.ProcessingJob{ID: id, AudioFileID: "f-" + id, UserID: "u1", Status: status,
		IsPreview: true, CreatedAt: created}
	s.meta.jobs = append(s.meta.jobs, j)
	return j
}

// gone reports whether every object of the preview job was deleted (upload too when withUpload).
func (s *setup) gone(t *testing.T, j *storage.ProcessingJob, withUpload bool) {
	t.Helper()
	keys := append(audio.PreviewKeys(j.AudioFileID, j.ID), "processed/"+j.AudioFileID+".wav")
	for _, k := range keys {
		if !s.files.deleted[k] {
			t.Errorf("%s not deleted", k)
		}
	}
	if up := "uploads/" + j.AudioFileID + ".wav"; s.files.deleted[up] != withUpload {
		t.Errorf("upload deleted = %v, want %v", s.files.deleted[up], withUpload)
	}
}

func TestFileError(t *testing.T) {
	const mb = 1024 * 1024
	for _, c := range []struct {
		name   string
		file   string
		size   int64
		paying bool
		ok     bool
	}{
		{"mp3 at cap", "a.mp3", 300 * mb, false, true},
		{"mp3 over cap", "a.mp3", 300*mb + 1, false, false},
		{"wav fits 2h 24-bit", "a.wav", 2070 * mb, false, true},
		{"wav over 2.5GB", "a.wav", MaxLosslessBytes + 1, false, false},
		{"flac at 2.5GB", "a.FLAC", MaxLosslessBytes, false, true},
		{"paying mp3 1GB", "a.mp3", 1024 * mb, true, true},
		{"paying wav 5GB", "a.wav", 5 * 1024 * mb, true, true},
		{"paying over 5GB", "a.wav", 5*1024*mb + 1, true, false},
		{"other format", "a.m4a", mb, true, false},
		{"playlist", "a.m3u8", mb, false, false},
		{"empty", "a.mp3", 10, false, false},
	} {
		if err := FileError(c.file, c.size, c.paying); (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", c.name, err, c.ok)
		}
	}
}

func TestCheckBudget(t *testing.T) {
	s := newSetup()
	s.meta.secondsUsed = 2 * 3600
	if err := s.m.CheckBudget(context.Background(), "u1", 3600); err != nil {
		t.Errorf("exactly 3 h: %v", err)
	}
	if err := s.m.CheckBudget(context.Background(), "u1", 3601); !errors.Is(err, ErrBudget) {
		t.Errorf("over 3 h: err = %v, want ErrBudget", err)
	}
}

func TestMakeRoomReplacesOldest(t *testing.T) {
	s := newSetup()
	now := time.Now()
	old := s.add("old", "processing", now.Add(-time.Hour))

	if err := s.m.MakeRoom(context.Background(), "u1"); err != nil {
		t.Fatal(err)
	}
	if got := s.meta.job("old").Status; got != "expired" {
		t.Errorf("replaced job status = %q, want expired", got)
	}
	if len(s.cancelled) != 1 || s.cancelled[0] != old.AudioFileID {
		t.Errorf("cancelled = %v, want the running job's file", s.cancelled)
	}
	if got := s.meta.files[old.AudioFileID].Status; got != "expired" {
		t.Errorf("file status = %q, want expired", got)
	}
	s.gone(t, old, true)

	// Nothing pending: nothing to replace.
	s.files.deleted = map[string]bool{}
	if err := s.m.MakeRoom(context.Background(), "u1"); err != nil || len(s.files.deleted) != 0 {
		t.Errorf("second MakeRoom deleted %v, err %v", s.files.deleted, err)
	}
}

func TestDeleteNeverTouchesUnlocked(t *testing.T) {
	s := newSetup()
	j := s.add("paid", "completed", time.Now())
	at := time.Now()
	j.UnlockedAt = &at
	if err := s.m.Delete(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if j.Status != "completed" || len(s.files.deleted) != 0 || len(s.cancelled) != 0 {
		t.Errorf("unlocked job touched: status %q, deleted %v, cancelled %v", j.Status, s.files.deleted, s.cancelled)
	}
}

func TestDeleteOutputsKeepsUpload(t *testing.T) {
	s := newSetup()
	j := s.add("j", "completed", time.Now())
	if err := s.m.DeleteOutputs(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	s.gone(t, j, false)
	if j.Status != "expired" {
		t.Errorf("status = %q, want expired", j.Status)
	}
	if got := s.meta.files[j.AudioFileID].Status; got != "completed" {
		t.Errorf("file status = %q, want it untouched", got)
	}
	if len(s.cancelled) != 0 {
		t.Errorf("a finished job was cancelled")
	}
}

func TestExpire(t *testing.T) {
	s := newSetup()
	now := time.Now()
	s.m.now = func() time.Time { return now }
	past, future := now.Add(-time.Minute), now.Add(time.Hour)

	due := s.add("due", "completed", now.Add(-3*time.Hour))
	due.PreviewExpiresAt = &past
	notYet := s.add("notyet", "completed", now)
	notYet.PreviewExpiresAt = &future
	paid := s.add("paid", "completed", now.Add(-3*time.Hour))
	paid.PreviewExpiresAt = &past
	paid.UnlockedAt = &past

	n, err := s.m.Expire(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("Expire = %d, %v; want 1", n, err)
	}
	s.gone(t, due, true)
	if notYet.Status != "completed" || paid.Status != "completed" {
		t.Errorf("statuses: not yet %q, paid %q", notYet.Status, paid.Status)
	}
	for _, k := range audio.PreviewKeys(paid.AudioFileID, paid.ID) {
		if s.files.deleted[k] {
			t.Errorf("deleted %s of an unlocked job", k)
		}
	}
	if s.meta.expiredArgs != [2]time.Time{now, now.Add(-audio.PreviewTTL)} {
		t.Errorf("ListExpiredPreviews args = %v", s.meta.expiredArgs)
	}
}
