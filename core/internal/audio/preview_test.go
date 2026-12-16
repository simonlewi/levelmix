package audio

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/simonlewi/levelmix/pkg/storage"
)

func TestLoudestWindow(t *testing.T) {
	flat := func(n int, v float64) []float64 {
		e := make([]float64, n)
		for i := range e {
			e[i] = v
		}
		return e
	}
	withLoud := func(n, from, to int) []float64 {
		e := flat(n, 1)
		for i := from; i < to; i++ {
			e[i] = 100
		}
		return e
	}
	tests := []struct {
		name          string
		energy        []float64
		n             int
		total         float64
		start, length float64
	}{
		{"shorter than the window: whole track", flat(30, 1), 120, 30.4, 0, 30.4},
		{"exactly the window: whole track", flat(120, 1), 120, 120, 0, 120},
		{"loud section in the middle", withLoud(300, 200, 210), 10, 300, 200, 10},
		{"flat: earliest", flat(300, 5), 10, 300, 0, 10},
		{"loud at the end, last second partial", withLoud(300, 295, 300), 10, 299.5, 289.5, 10},
	}
	for _, tt := range tests {
		start, length := loudestWindow(tt.energy, tt.n, tt.total)
		if start != tt.start || length != tt.length {
			t.Errorf("%s: got (%v, %v), want (%v, %v)", tt.name, start, length, tt.start, tt.length)
		}
	}
}

func TestBucketize(t *testing.T) {
	env := [][2]float64{{-0.1, 0.2}, {-0.5, 0.1}, {-0.2, 0.9}, {0, 0}}
	got := bucketize(env, 2)
	want := [][2]float64{{-0.5, 0.2}, {-0.2, 0.9}}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("got %v, want %v", got, want)
	}
	// More buckets than points: each bucket still reads a point.
	if got := bucketize(env[:1], 3); got[2] != [2]float64{-0.1, 0.2} {
		t.Fatalf("upsampled bucketize = %v", got)
	}
}

func TestParseShortTerm(t *testing.T) {
	in := `frame:0    pts:0       pts_time:0
lavfi.r128.S=-inf
frame:1    pts:4800    pts_time:0.1
lavfi.r128.S=-20
frame:10   pts:48000   pts_time:1
lavfi.r128.S=-10
frame:11   pts:52800   pts_time:1.1
lavfi.r128.S=nan
`
	got, err := parseShortTerm(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	want0 := (math.Pow(10, -12) + math.Pow(10, -2)) / 2
	want1 := (math.Pow(10, -1) + math.Pow(10, -12)) / 2
	if len(got) != 2 || math.Abs(got[0]-want0) > 1e-12 || math.Abs(got[1]-want1) > 1e-12 {
		t.Fatalf("got %v, want [%v %v]", got, want0, want1)
	}
}

func ffmpegT(t *testing.T, args ...string) {
	t.Helper()
	if out, err := exec.Command("ffmpeg", append([]string{"-v", "error", "-y"}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg %v: %v %s", args, err, out)
	}
}

// onset returns the first time (s) a clip's envelope exceeds level.
func onset(t *testing.T, path string, level float64) float64 {
	t.Helper()
	env, _, err := decodeEnvelope(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	for i, v := range env {
		if v[1] > level {
			return float64(i) / 10
		}
	}
	t.Fatalf("%s never exceeds %v", path, level)
	return 0
}

// A 240 s original, loud from 100 s to 160 s; the "processed" file is the same
// audio with 5 s trimmed from the start, as silence trimming would do.
func TestBuildPreview(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if err := os.MkdirAll("/tmp/levelmix", 0o755); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	original := filepath.Join(dir, "original.wav")
	processed := filepath.Join(dir, "processed.mp3")
	ffmpegT(t, "-f", "lavfi", "-i", "aevalsrc=if(between(t\\,100\\,160)\\,0.8\\,0.05)*sin(2*PI*440*t):s=44100:d=240", original)
	ffmpegT(t, "-ss", "5", "-i", original, "-c:a", "libmp3lame", "-b:a", "192k", processed)

	out := filepath.Join(dir, "out")
	if err := os.Mkdir(out, 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := buildPreview(context.Background(), original, processed, 5, out)
	if err != nil {
		t.Fatal(err)
	}
	if res.DecodedSeconds != 240 {
		t.Errorf("DecodedSeconds = %d, want 240", res.DecodedSeconds)
	}

	var peaks PreviewPeaks
	if err := json.Unmarshal(res.PeaksJSON, &peaks); err != nil {
		t.Fatal(err)
	}
	if peaks.Window.End-peaks.Window.Start != PreviewWindowSeconds {
		t.Errorf("window %+v is not %ds", peaks.Window, PreviewWindowSeconds)
	}
	if peaks.Window.Start > 100 || peaks.Window.End < 160 {
		t.Errorf("window %+v does not cover the loud part 100-160 s", peaks.Window)
	}
	if len(peaks.Original) != peakBuckets || len(peaks.Processed) != peakBuckets || peaks.Duration != 240 || peaks.TrimStart != 5 {
		t.Errorf("peaks: %d/%d buckets, duration %v, trim %v", len(peaks.Original), len(peaks.Processed), peaks.Duration, peaks.TrimStart)
	}
	// The processed waveform is empty where the 5 s were trimmed.
	if b := peaks.Processed[0]; b != [2]float64{0, 0} {
		t.Errorf("processed peaks start with %v, want silence for the trimmed head", b)
	}

	for _, clip := range []string{res.OriginalClip, res.ProcessedClip} {
		d, err := ProbeDuration(context.Background(), clip, "mp3")
		if err != nil || d < PreviewWindowSeconds-1 || d > PreviewWindowSeconds {
			t.Errorf("%s: duration %d, %v; want %d", filepath.Base(clip), d, err, PreviewWindowSeconds)
		}
	}
	// The loud part starts at the same moment in both clips.
	if a, b := onset(t, res.OriginalClip, 0.5), onset(t, res.ProcessedClip, 0.5); math.Abs(a-b) > 0.15 {
		t.Errorf("clips out of sync: loud part at %.2fs in original, %.2fs in processed", a, b)
	}
}

// Rule 11.2: billing uses the decoded length, not the header. Without a Xing
// header ffmpeg estimates an mp3's length from the first frame's bitrate, so one
// 320 kbps second followed by 59 s at 32 kbps probes as about 9 s.
func TestDecodedDurationIgnoresHeader(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if err := os.MkdirAll("/tmp/levelmix", 0o755); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	head, tail := filepath.Join(dir, "head.mp3"), filepath.Join(dir, "tail.mp3")
	ffmpegT(t, "-f", "lavfi", "-i", "sine=duration=1", "-c:a", "libmp3lame", "-b:a", "320k", "-write_xing", "0", head)
	ffmpegT(t, "-f", "lavfi", "-i", "sine=duration=59", "-c:a", "libmp3lame", "-b:a", "32k",
		"-write_xing", "0", "-id3v2_version", "0", tail)
	a, _ := os.ReadFile(head)
	b, _ := os.ReadFile(tail)
	lying := filepath.Join(dir, "lying.mp3")
	if err := os.WriteFile(lying, append(a, b...), 0o600); err != nil {
		t.Fatal(err)
	}

	header, err := ProbeDuration(context.Background(), lying, "mp3")
	if err != nil {
		t.Fatal(err)
	}
	_, samples, err := decodeEnvelope(context.Background(), lying)
	if err != nil {
		t.Fatal(err)
	}
	if header > 15 {
		t.Fatalf("header probes as %ds; the test file no longer lies, fix the test", header)
	}
	if got := decodedSeconds(samples); got < 59 || got > 60 {
		t.Errorf("decoded %ds, want 60 (header says %ds)", got, header)
	}
}

type fakeObjectStore struct {
	storage.AudioStorage                   // unused methods panic
	objects              map[string]string // key -> content type
}

func (f *fakeObjectStore) UploadObject(_ context.Context, key string, r io.Reader, contentType string) error {
	if _, err := io.Copy(io.Discard, r); err != nil {
		return err
	}
	f.objects[key] = contentType
	return nil
}

type fakePreviewMeta struct {
	storage.MetadataStorage // unused methods panic
	jobID                   string
	decoded                 int
	expires                 time.Time
}

func (f *fakePreviewMeta) SetPreviewReady(_ context.Context, jobID string, decoded int, expires time.Time) error {
	f.jobID, f.decoded, f.expires = jobID, decoded, expires
	return nil
}

func TestStorePreview(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if err := os.MkdirAll("/tmp/levelmix", 0o755); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	original, processed := filepath.Join(dir, "in.flac"), filepath.Join(dir, "out.mp3")
	ffmpegT(t, "-f", "lavfi", "-i", "sine=duration=30", original)
	ffmpegT(t, "-i", original, "-c:a", "libmp3lame", processed)

	objects := &fakeObjectStore{objects: map[string]string{}}
	meta := &fakePreviewMeta{}
	p := &Processor{audioStorage: objects, metadataStorage: meta}
	before := time.Now()
	if err := p.storePreview(context.Background(), ProcessTask{JobID: "j1", FileID: "f1", IsPreview: true}, original, processed, nil); err != nil {
		t.Fatal(err)
	}

	want := map[string]string{
		"previews/f1/j1/peaks.json":    "application/json",
		"previews/f1/j1/original.mp3":  "audio/mpeg",
		"previews/f1/j1/processed.mp3": "audio/mpeg",
	}
	if len(objects.objects) != len(want) {
		t.Errorf("uploaded %v, want %v", objects.objects, want)
	}
	for k, ct := range want {
		if objects.objects[k] != ct {
			t.Errorf("%s: content type %q, want %q", k, objects.objects[k], ct)
		}
	}
	if meta.jobID != "j1" || meta.decoded != 30 {
		t.Errorf("SetPreviewReady(%q, %d), want (j1, 30)", meta.jobID, meta.decoded)
	}
	if exp := meta.expires.Sub(before); exp < PreviewTTL || exp > PreviewTTL+time.Minute {
		t.Errorf("expires %v after start, want %v", exp, PreviewTTL)
	}
}
