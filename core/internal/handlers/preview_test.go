package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/simonlewi/levelmix/core/internal/audio"
	"github.com/simonlewi/levelmix/core/internal/credits"
	"github.com/simonlewi/levelmix/core/internal/previews"
	"github.com/simonlewi/levelmix/pkg/storage"
)

// previewMeta is an in-memory MetadataStorage for the preview handlers. The preview
// methods mirror their SQL in levelmix-enterprise/storage/turso_preview.go.
type previewMeta struct {
	storage.MetadataStorage // unused methods panic
	mu                      sync.Mutex
	jobs                    []*storage.ProcessingJob
	files                   map[string]*storage.AudioFile
	stats                   map[string]*storage.UserUploadStats
	previewSeconds          int
	beforeUnlock            func() // runs inside MarkUnlocked, to stage a race
}

func newPreviewMeta() *previewMeta {
	return &previewMeta{files: map[string]*storage.AudioFile{}, stats: map[string]*storage.UserUploadStats{}}
}

func (f *previewMeta) find(id string) *storage.ProcessingJob {
	for _, j := range f.jobs {
		if j.ID == id {
			return j
		}
	}
	return nil
}

func (f *previewMeta) GetJob(_ context.Context, id string) (*storage.ProcessingJob, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if j := f.find(id); j != nil {
		c := *j
		return &c, nil
	}
	return nil, errors.New("not found")
}

func (f *previewMeta) GetJobByFileID(_ context.Context, fileID string) (*storage.ProcessingJob, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var newest *storage.ProcessingJob
	for _, j := range f.jobs {
		if j.AudioFileID == fileID && (newest == nil || !j.CreatedAt.Before(newest.CreatedAt)) {
			newest = j
		}
	}
	if newest == nil {
		return nil, errors.New("not found")
	}
	c := *newest
	return &c, nil
}

func (f *previewMeta) CreateJob(_ context.Context, j *storage.ProcessingJob) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := *j
	f.jobs = append(f.jobs, &c)
	return nil
}

func (f *previewMeta) UpdateJob(_ context.Context, j *storage.ProcessingJob) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if cur := f.find(j.ID); cur != nil {
		cur.Status, cur.ErrorMessage = j.Status, j.ErrorMessage
	}
	return nil
}

func (f *previewMeta) GetAudioFile(_ context.Context, id string) (*storage.AudioFile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if file, ok := f.files[id]; ok {
		c := *file
		return &c, nil
	}
	return nil, errors.New("not found")
}

func (f *previewMeta) UpdateStatus(_ context.Context, id, status string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[id].Status = status
	return nil
}

func (f *previewMeta) MarkUnlocked(_ context.Context, id, source string, at time.Time) (bool, error) {
	if f.beforeUnlock != nil {
		f.beforeUnlock()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	j := f.find(id)
	if j == nil || j.UnlockedAt != nil || j.Status != "completed" {
		return false, nil
	}
	j.UnlockedAt, j.BillingSource = &at, source
	return true, nil
}

func (f *previewMeta) ExpirePreview(_ context.Context, id string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	j := f.find(id)
	if j == nil || !j.IsPreview || j.UnlockedAt != nil {
		return false, nil
	}
	j.Status = "expired"
	return true, nil
}

func (f *previewMeta) ListPendingPreviews(_ context.Context, userID string) ([]*storage.ProcessingJob, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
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

func (f *previewMeta) PreviewSecondsSince(context.Context, string, time.Time) (int, error) {
	return f.previewSeconds, nil
}

func (f *previewMeta) GetUserStats(_ context.Context, userID string) (*storage.UserUploadStats, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := f.stats[userID]; ok {
		c := *s
		return &c, nil
	}
	return nil, errors.New("no stats")
}

func (f *previewMeta) CreateUserStats(_ context.Context, s *storage.UserUploadStats) error {
	return f.UpdateUserStats(context.Background(), s)
}

func (f *previewMeta) UpdateUserStats(_ context.Context, s *storage.UserUploadStats) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := *s
	f.stats[s.UserID] = &c
	return nil
}

// previewCredits is an in-memory CreditStorage with ApplyEntry's semantics.
type previewCredits struct {
	storage.CreditStorage // unused methods panic
	mu                    sync.Mutex
	balances              map[string]int64
	ledger                []storage.CreditEntry
	purchased             map[string]bool
}

func (f *previewCredits) GetBalance(_ context.Context, u string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.balances[u], nil
}

func (f *previewCredits) ApplyEntry(_ context.Context, e storage.CreditEntry) (bool, int64, error) {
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
	f.ledger = append(f.ledger, e)
	f.balances[e.UserID] += e.DeltaUnits
	return true, f.balances[e.UserID], nil
}

func (f *previewCredits) GetEntryByKey(_ context.Context, key string) (*storage.CreditEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, x := range f.ledger {
		if x.IdempotencyKey == key {
			return &x, nil
		}
	}
	return nil, nil
}

func (f *previewCredits) GetRates(context.Context) (map[string]int64, error) {
	return map[string]int64{"audio": 1}, nil
}

func (f *previewCredits) HasPurchase(_ context.Context, u string) (bool, error) {
	return f.purchased[u], nil
}

type previewObjects struct {
	storage.AudioStorage // unused methods panic
	mu                   sync.Mutex
	deleted              map[string]bool
}

func (f *previewObjects) GetUploadKey(id, format string) string {
	return "uploads/" + id + "." + format
}
func (f *previewObjects) GetProcessedKey(id, format string) string {
	return "processed/" + id + "." + format
}
func (f *previewObjects) Delete(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted[key] = true
	return nil
}
func (f *previewObjects) Download(_ context.Context, key string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("data:" + key)), nil
}
func (f *previewObjects) GetPresignedDownloadURL(_ context.Context, key, _, _ string, _ time.Duration) (string, error) {
	return "https://s3.example/" + key, nil
}

type recordingQueue struct{ tasks []audio.ProcessTask }

func (q *recordingQueue) EnqueueProcessing(_ context.Context, t audio.ProcessTask) error {
	q.tasks = append(q.tasks, t)
	return nil
}

type previewEnv struct {
	meta    *previewMeta
	credits *previewCredits
	objects *previewObjects
	queue   *recordingQueue
	router  *gin.Engine
	users   map[string]*storage.User
}

// newPreviewEnv wires the preview routes. Requests log in as the user named in the
// X-Test-User header.
func newPreviewEnv(t *testing.T) *previewEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	e := &previewEnv{
		meta:    newPreviewMeta(),
		credits: &previewCredits{balances: map[string]int64{}, purchased: map[string]bool{}},
		objects: &previewObjects{deleted: map[string]bool{}},
		queue:   &recordingQueue{},
		users: map[string]*storage.User{
			"owner":    {ID: "owner", SubscriptionTier: 1},
			"stranger": {ID: "stranger", SubscriptionTier: 1},
		},
	}
	h := &UploadHandler{storage: e.objects, metadata: e.meta, queue: e.queue}
	h.EnableCredits(credits.NewService(e.credits), nil)
	h.EnablePreviews(previews.NewManager(e.objects, e.meta, e.credits, nil))
	d := NewDownloadHandler(e.objects, e.meta)

	r := gin.New()
	r.Use(func(c *gin.Context) {
		if u, ok := e.users[c.GetHeader("X-Test-User")]; ok {
			c.Set("user", u)
		}
	})
	r.POST("/api/preview/:id/unlock", h.UnlockPreview)
	r.POST("/api/preview/:id/rerun", h.RerunPreview)
	r.GET("/api/preview/:id/peaks", h.PreviewPeaks)
	r.GET("/api/preview/:id/clip/:which", h.PreviewClip)
	r.GET("/download/:id", d.HandleDownload)
	r.GET("/results/:id", d.ShowResults)
	r.GET("/upload", func(c *gin.Context) { // the template data AddRerunData adds
		data := gin.H{}
		h.AddRerunData(c, data)
		c.JSON(http.StatusOK, data)
	})
	e.router = r
	return e
}

// addPreview adds a ready, unpaid 300 s wav preview owned by "owner".
func (e *previewEnv) addPreview(fileID, jobID string) *storage.ProcessingJob {
	owner, dur := "owner", 300
	e.meta.files[fileID] = &storage.AudioFile{ID: fileID, UserID: &owner, OriginalFilename: "mix.wav",
		Format: "wav", Status: "completed", DurationSeconds: &dur}
	expires := time.Now().Add(time.Hour)
	j := &storage.ProcessingJob{ID: jobID, AudioFileID: fileID, UserID: owner, Status: "completed",
		IsPreview: true, OutputFormat: "wav", DecodedDurationSeconds: &dur, PreviewExpiresAt: &expires,
		CreatedAt: time.Now().Add(-time.Minute)}
	e.meta.jobs = append(e.meta.jobs, j)
	return j
}

func (e *previewEnv) do(method, path, user string, form url.Values) *httptest.ResponseRecorder {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req := httptest.NewRequest(method, path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("X-Test-User", user)
	w := httptest.NewRecorder()
	e.router.ServeHTTP(w, req)
	return w
}

func jsonBody(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("body %q: %v", w.Body.String(), err)
	}
	return m
}

func TestUnlockTwiceChargesOnce(t *testing.T) {
	e := newPreviewEnv(t)
	e.addPreview("f1", "j1")
	e.credits.balances["owner"] = 1000

	for i := 0; i < 2; i++ {
		w := e.do("POST", "/api/preview/j1/unlock", "owner", nil)
		if w.Code != http.StatusOK || jsonBody(t, w)["results_url"] != "/results/f1" {
			t.Fatalf("unlock %d: %d %s", i+1, w.Code, w.Body)
		}
	}
	if b := e.credits.balances["owner"]; b != 700 {
		t.Errorf("balance = %d, want 700 (charged once for 300 s)", b)
	}
	j := e.meta.find("j1")
	if j.UnlockedAt == nil || j.BillingSource != credits.SourceCredits {
		t.Errorf("job unlocked=%v source=%q", j.UnlockedAt, j.BillingSource)
	}
	st := e.meta.stats["owner"]
	if st.TotalProcessingTimeSeconds != 300 || st.ProcessingTimeThisMonth != 0 {
		t.Errorf("stats total=%d monthly=%d, want 300 and 0", st.TotalProcessingTimeSeconds, st.ProcessingTimeThisMonth)
	}
}

func TestUnlockConcurrentChargesOnce(t *testing.T) {
	e := newPreviewEnv(t)
	e.addPreview("f1", "j1")
	e.credits.balances["owner"] = 1000

	var wg sync.WaitGroup
	codes := make([]int, 5)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = e.do("POST", "/api/preview/j1/unlock", "owner", nil).Code
		}(i)
	}
	wg.Wait()
	for i, c := range codes {
		if c != http.StatusOK {
			t.Errorf("request %d: %d", i, c)
		}
	}
	if b := e.credits.balances["owner"]; b != 700 {
		t.Errorf("balance = %d, want 700", b)
	}
}

func TestUnlockWithoutCredits(t *testing.T) {
	e := newPreviewEnv(t)
	e.addPreview("f1", "j1")
	e.credits.balances["owner"] = 100

	w := e.do("POST", "/api/preview/j1/unlock", "owner", nil)
	if w.Code != http.StatusPaymentRequired {
		t.Fatalf("code = %d, want 402: %s", w.Code, w.Body)
	}
	m := jsonBody(t, w)
	if m["buy_credits_url"] != "/pricing?return=/preview/f1" || m["cost_units"] != float64(300) {
		t.Errorf("body = %v", m)
	}
	if e.meta.find("j1").UnlockedAt != nil || e.credits.balances["owner"] != 100 {
		t.Errorf("unlocked or charged without credits")
	}
}

func TestSubscriberUnlockCountsMonthlyOnce(t *testing.T) {
	e := newPreviewEnv(t)
	e.users["owner"].SubscriptionTier = 2
	e.addPreview("f1", "j1")
	e.meta.stats["owner"] = &storage.UserUploadStats{UserID: "owner", MonthResetAt: getMonthStart(time.Now())}

	for i := 0; i < 2; i++ {
		if w := e.do("POST", "/api/preview/j1/unlock", "owner", nil); w.Code != http.StatusOK {
			t.Fatalf("unlock %d: %d %s", i+1, w.Code, w.Body)
		}
	}
	st := e.meta.stats["owner"]
	if st.ProcessingTimeThisMonth != 300 || st.TotalProcessingTimeSeconds != 300 {
		t.Errorf("stats monthly=%d total=%d, want 300 each", st.ProcessingTimeThisMonth, st.TotalProcessingTimeSeconds)
	}
	if j := e.meta.find("j1"); j.BillingSource != credits.SourceSubscription {
		t.Errorf("source = %q", j.BillingSource)
	}
	if len(e.credits.ledger) != 0 {
		t.Errorf("subscriber charged credits: %v", e.credits.ledger)
	}
}

func TestUnlockRacingExpiryRefunds(t *testing.T) {
	e := newPreviewEnv(t)
	e.addPreview("f1", "j1")
	e.credits.balances["owner"] = 1000
	// The expiry task expires the preview between the charge and MarkUnlocked.
	e.meta.beforeUnlock = func() { e.meta.ExpirePreview(context.Background(), "j1") }

	w := e.do("POST", "/api/preview/j1/unlock", "owner", nil)
	if w.Code != http.StatusGone {
		t.Fatalf("code = %d, want 410: %s", w.Code, w.Body)
	}
	if b := e.credits.balances["owner"]; b != 1000 {
		t.Errorf("balance = %d, want the charge given back", b)
	}
}

func TestUnlockRefusals(t *testing.T) {
	e := newPreviewEnv(t)
	e.addPreview("f1", "j1")
	e.credits.balances["owner"] = 1000
	gone := e.addPreview("f2", "j2")
	past := time.Now().Add(-time.Second)
	gone.PreviewExpiresAt = &past
	running := e.addPreview("f3", "j3")
	running.Status = "processing"

	for _, c := range []struct {
		name, job, user string
		want            int
	}{
		{"foreign user", "j1", "stranger", http.StatusNotFound},
		{"logged out", "j1", "", http.StatusNotFound},
		{"unknown job", "nope", "owner", http.StatusNotFound},
		{"expired", "j2", "owner", http.StatusGone},
		{"not ready", "j3", "owner", http.StatusConflict},
	} {
		if w := e.do("POST", "/api/preview/"+c.job+"/unlock", c.user, nil); w.Code != c.want {
			t.Errorf("%s: code %d, want %d", c.name, w.Code, c.want)
		}
	}
	if e.credits.balances["owner"] != 1000 {
		t.Errorf("a refused unlock charged credits")
	}
}

func TestLockedPreviewIsNotServed(t *testing.T) {
	e := newPreviewEnv(t)
	e.addPreview("f1", "j1")
	e.credits.balances["owner"] = 1000

	if w := e.do("GET", "/download/f1", "owner", nil); w.Code != http.StatusNotFound {
		t.Errorf("download of locked preview: %d, want 404", w.Code)
	}
	if w := e.do("GET", "/results/f1", "owner", nil); w.Code != http.StatusFound || w.Header().Get("Location") != "/preview/f1" {
		t.Errorf("results of locked preview: %d -> %q", w.Code, w.Header().Get("Location"))
	}
	if w := e.do("GET", "/api/preview/f1/peaks", "stranger", nil); w.Code != http.StatusNotFound {
		t.Errorf("foreign peaks: %d, want 404", w.Code)
	}
	w := e.do("GET", "/api/preview/f1/clip/processed", "owner", nil)
	if w.Code != http.StatusOK || w.Body.String() != "data:"+audio.PreviewKey("f1", "j1", audio.PreviewProcessedClipFile) {
		t.Errorf("owner clip: %d %q", w.Code, w.Body)
	}
	if w := e.do("GET", "/api/preview/f1/clip/full", "owner", nil); w.Code != http.StatusNotFound {
		t.Errorf("unknown clip: %d, want 404", w.Code)
	}

	if w := e.do("POST", "/api/preview/j1/unlock", "owner", nil); w.Code != http.StatusOK {
		t.Fatalf("unlock: %d %s", w.Code, w.Body)
	}
	if w := e.do("GET", "/download/f1", "owner", nil); w.Code != http.StatusTemporaryRedirect {
		t.Errorf("download after unlock: %d, want 307", w.Code)
	}
	if w := e.do("GET", "/download/f1", "stranger", nil); w.Code != http.StatusNotFound {
		t.Errorf("foreign download after unlock: %d, want 404", w.Code)
	}
}

func TestRerunPreview(t *testing.T) {
	form := url.Values{"preset": {"streaming"}, "processing_mode": {"precise"}, "noise_reduction": {"true"}}

	t.Run("replaces outputs, keeps the upload, queues a new preview", func(t *testing.T) {
		e := newPreviewEnv(t)
		old := e.addPreview("f1", "j1")
		e.meta.previewSeconds = 3600

		w := e.do("POST", "/api/preview/f1/rerun", "owner", form)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `data-file-id="f1"`) {
			t.Fatalf("rerun: %d %s", w.Code, w.Body)
		}
		if got := e.meta.find("j1").Status; got != "expired" {
			t.Errorf("old job status = %q, want expired", got)
		}
		for _, k := range append(audio.PreviewKeys("f1", old.ID), "processed/f1.wav") {
			if !e.objects.deleted[k] {
				t.Errorf("%s not deleted", k)
			}
		}
		if e.objects.deleted["uploads/f1.wav"] {
			t.Errorf("upload deleted on re-run")
		}
		if len(e.queue.tasks) != 1 {
			t.Fatalf("enqueued %d tasks", len(e.queue.tasks))
		}
		task := e.queue.tasks[0]
		if !task.IsPreview || !task.IsPremium || task.Priority || task.ProcessingMode != audio.ModePrecise || !task.NoiseReduction || task.FileID != "f1" {
			t.Errorf("task = %+v", task)
		}
		newJob := e.meta.find(task.JobID)
		if newJob == nil || !newJob.IsPreview || newJob.Preset != "streaming" || newJob.Status != "queued" {
			t.Errorf("new job = %+v", newJob)
		}
		if got := e.meta.files["f1"].Status; got != "queued" {
			t.Errorf("file status = %q, want queued", got)
		}
	})

	t.Run("budget counts re-runs", func(t *testing.T) {
		e := newPreviewEnv(t)
		e.addPreview("f1", "j1")
		e.meta.previewSeconds = previews.DailyBudgetSeconds - 299 // the 300 s file no longer fits

		w := e.do("POST", "/api/preview/f1/rerun", "owner", form)
		if w.Code != http.StatusPaymentRequired {
			t.Fatalf("code = %d, want 402: %s", w.Code, w.Body)
		}
		if e.meta.find("j1").Status != "completed" || len(e.objects.deleted) != 0 || len(e.queue.tasks) != 0 {
			t.Errorf("old preview touched or new job queued after a budget refusal")
		}

		// A paying user has no budget.
		e.credits.purchased["owner"] = true
		if w := e.do("POST", "/api/preview/f1/rerun", "owner", form); w.Code != http.StatusOK {
			t.Fatalf("paying rerun: %d %s", w.Code, w.Body)
		}
		if !e.queue.tasks[0].Priority {
			t.Errorf("paying user's preview not prioritised")
		}
	})

	t.Run("refusals", func(t *testing.T) {
		e := newPreviewEnv(t)
		e.addPreview("f1", "j1")
		running := e.addPreview("f2", "j2")
		running.Status = "processing"
		paid := e.addPreview("f3", "j3")
		now := time.Now()
		paid.UnlockedAt = &now

		for _, c := range []struct {
			name, file, user string
			want             int
		}{
			{"foreign user", "f1", "stranger", http.StatusNotFound},
			{"still running", "f2", "owner", http.StatusConflict},
			{"already unlocked", "f3", "owner", http.StatusConflict},
		} {
			if w := e.do("POST", "/api/preview/"+c.file+"/rerun", c.user, form); w.Code != c.want {
				t.Errorf("%s: code %d, want %d", c.name, w.Code, c.want)
			}
		}
		if len(e.queue.tasks) != 0 {
			t.Errorf("a refused re-run was queued")
		}
	})
}

func TestUploadPrefillOnlyForOwnRerunnablePreview(t *testing.T) {
	e := newPreviewEnv(t)
	j := e.addPreview("f1", "j1")
	j.Preset, j.ProcessingMode, j.NoiseReduction = "podcast", "precise", true

	rerun, _ := jsonBody(t, e.do("GET", "/upload?file=f1", "owner", nil))["rerun"].(map[string]any)
	want := map[string]any{"fileID": "f1", "fileName": "mix.wav", "duration": float64(300),
		"preset": "podcast", "processingMode": "precise", "noiseReduction": true}
	for k, v := range want {
		if rerun[k] != v {
			t.Errorf("owner: rerun[%s] = %v, want %v", k, rerun[k], v)
		}
	}

	noPrefill := func(name, user string) {
		t.Helper()
		if _, ok := jsonBody(t, e.do("GET", "/upload?file=f1", user, nil))["rerun"]; ok {
			t.Errorf("%s: got a prefill", name)
		}
	}
	noPrefill("stranger", "stranger")

	j.Status = "processing"
	noPrefill("still processing", "owner")
	j.Status = "completed"

	past := time.Now().Add(-time.Minute)
	j.PreviewExpiresAt = &past
	noPrefill("expired", "owner")
	future := time.Now().Add(time.Hour)
	j.PreviewExpiresAt = &future

	j.UnlockedAt = &past
	noPrefill("unlocked", "owner")
}

func TestDescribeUnitsShowsExactLength(t *testing.T) {
	for units, want := range map[int64]string{
		34:   "0.2 credits (0:34)",
		182:  "1 credit (3:02)",
		3723: "20.7 credits (1:02:03)",
	} {
		if got := describeUnits(units); got != want {
			t.Errorf("describeUnits(%d) = %q, want %q", units, got, want)
		}
	}
}
