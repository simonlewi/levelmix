package audio

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// User files must never be opened with format auto-detection: a text playlist
// (HLS) or concat list renamed to .mp3 makes ffmpeg fetch the local files or URLs
// it lists. ProbeDuration forces the demuxer, so these must fail as broken audio.
// If this test fails, someone loosened that rule; see HANDOFF-credit-system.md
// "Carry-over requirements".
func TestProbeDurationRejectsDisguisedPlaylists(t *testing.T) {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	write("secret.ts", "SECRET_LINE=hunter2\n")

	disguised := map[string]string{
		"hls-local.mp3": "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:10,\nsecret.ts\n#EXT-X-ENDLIST\n",
		"hls-url.wav":   "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:10,\nhttp://127.0.0.1:9/x.ts\n#EXT-X-ENDLIST\n",
		"concat.flac":   "ffconcat version 1.0\nfile secret.ts\n",
		"hls-ext.mp3":   "#EXTM3U\n#EXTINF:10,\nfile:" + filepath.Join(dir, "secret.ts") + "\n#EXT-X-ENDLIST\n",
		"not-audio.mp3": "just some text\n",
	}
	for name, body := range disguised {
		p := write(name, body)
		if d, err := ProbeDuration(context.Background(), p, filepath.Ext(name)); err == nil {
			t.Errorf("%s: probed as %ds, want an error", name, d)
		}
	}

	// ffmpeg's own defaults block the cases above, so they alone would not notice
	// pinning being removed. This one is allowed by those defaults: a playlist that
	// points at a real local media file. Auto-detection follows it; pinning must not.
	seg := filepath.Join(dir, "segment.mp3")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y", "-f", "lavfi", "-i", "sine=duration=3", seg).CombinedOutput(); err != nil {
		t.Fatalf("generate segment: %v %s", err, out)
	}
	p := write("follows-reference.mp3", "#EXTM3U\n#EXT-X-TARGETDURATION:3\n#EXTINF:3,\nsegment.mp3\n#EXT-X-ENDLIST\n")
	if d, err := ProbeDuration(context.Background(), p, "mp3"); err == nil {
		t.Errorf("playlist disguised as mp3 was followed (probed %ds): format pinning is gone", d)
	}

	if _, err := ProbeDuration(context.Background(), filepath.Join(dir, "x.m3u8"), "m3u8"); err == nil {
		t.Error("m3u8 format accepted, want unsupported")
	}
}

func TestProbeDurationRealAudio(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	for _, ext := range []string{"mp3", "wav", "flac"} {
		p := filepath.Join(dir, "tone."+ext)
		gen := exec.Command("ffmpeg", "-v", "error", "-y", "-f", "lavfi", "-i", "sine=frequency=440:duration=5", p)
		if out, err := gen.CombinedOutput(); err != nil {
			t.Fatalf("generate %s: %v %s", ext, err, out)
		}
		d, err := ProbeDuration(context.Background(), p, ext)
		if err != nil || d != 5 {
			t.Errorf("%s: got %d, %v; want 5", ext, d, err)
		}
	}
}
