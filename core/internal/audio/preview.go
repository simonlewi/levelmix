package audio

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Preview system (HANDOFF-preview-system.md section 4). After a preview job is
// processed, the worker measures the original's decoded duration (what unlock
// charges for), picks the loudest 2 minutes of the processed track, and stores
// waveform peaks and two 128 kbps clips of that window.

const (
	// PreviewWindowSeconds is the length of the preview clips.
	PreviewWindowSeconds = 120
	// PreviewTTL is how long an unpaid preview lives after it is ready.
	PreviewTTL = 2 * time.Hour

	previewClipBitrate = "128k"
	peakBuckets        = 1500
	peakRate           = 8000 // Hz: mono decode used for peaks and the decoded duration
	envelopeStep       = peakRate / 10
)

// Preview file names under PreviewKey.
const (
	PreviewPeaksFile         = "peaks.json"
	PreviewOriginalClipFile  = "original.mp3"
	PreviewProcessedClipFile = "processed.mp3"
)

// PreviewKey is the S3 key of one preview file of a job.
func PreviewKey(fileID, jobID, name string) string {
	return "previews/" + fileID + "/" + jobID + "/" + name
}

// PreviewKeys lists the S3 keys of every preview file of a job.
func PreviewKeys(fileID, jobID string) []string {
	return []string{
		PreviewKey(fileID, jobID, PreviewPeaksFile),
		PreviewKey(fileID, jobID, PreviewOriginalClipFile),
		PreviewKey(fileID, jobID, PreviewProcessedClipFile),
	}
}

// PreviewPeaks is peaks.json. All times are on the original's timeline.
type PreviewPeaks struct {
	Duration  float64       `json:"duration"`
	TrimStart float64       `json:"trim_start"`
	Window    PreviewWindow `json:"window"`
	Original  [][2]float64  `json:"original"`
	Processed [][2]float64  `json:"processed"`
}

type PreviewWindow struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
}

// previewResult is what buildPreview produced in dir.
type previewResult struct {
	DecodedSeconds int
	PeaksJSON      []byte
	OriginalClip   string
	ProcessedClip  string
}

// buildPreview measures and cuts everything a preview needs from the original
// and processed files. outputStart is where the processed audio begins in the
// original (SilenceInfo.OutputStart). Clips are written to dir.
func buildPreview(ctx context.Context, original, processed string, outputStart float64, dir string) (*previewResult, error) {
	origEnv, origSamples, err := decodeEnvelope(ctx, original)
	if err != nil {
		return nil, fmt.Errorf("decode original: %w", err)
	}
	if origSamples == 0 {
		return nil, fmt.Errorf("original decoded to no audio")
	}
	procEnv, procSamples, err := decodeEnvelope(ctx, processed)
	if err != nil {
		return nil, fmt.Errorf("decode processed: %w", err)
	}
	energy, err := shortTermEnergyPerSecond(ctx, processed)
	if err != nil {
		return nil, fmt.Errorf("measure processed loudness: %w", err)
	}

	origSeconds := float64(origSamples) / peakRate
	procSeconds := float64(procSamples) / peakRate
	start, length := loudestWindow(energy, PreviewWindowSeconds, procSeconds)
	window := PreviewWindow{Start: round3(outputStart + start), End: round3(outputStart + start + length)}

	// Put the processed envelope on the original's timeline: empty where silence was trimmed.
	aligned := make([][2]float64, len(origEnv))
	offset := int(math.Round(outputStart * peakRate / envelopeStep))
	for i, v := range procEnv {
		if j := offset + i; j >= 0 && j < len(aligned) {
			aligned[j] = v
		}
	}
	peaks, err := json.Marshal(PreviewPeaks{
		Duration:  round3(origSeconds),
		TrimStart: round3(outputStart),
		Window:    window,
		Original:  bucketize(origEnv, peakBuckets),
		Processed: bucketize(aligned, peakBuckets),
	})
	if err != nil {
		return nil, err
	}

	res := &previewResult{
		DecodedSeconds: decodedSeconds(origSamples),
		PeaksJSON:      peaks,
		OriginalClip:   dir + "/" + PreviewOriginalClipFile,
		ProcessedClip:  dir + "/" + PreviewProcessedClipFile,
	}
	if err := cutClip(ctx, original, window.Start, length, res.OriginalClip); err != nil {
		return nil, fmt.Errorf("cut original clip: %w", err)
	}
	if err := cutClip(ctx, processed, start, length, res.ProcessedClip); err != nil {
		return nil, fmt.Errorf("cut processed clip: %w", err)
	}
	return res, nil
}

// decodedSeconds truncates like ProbeDuration: whole seconds, at least 1.
func decodedSeconds(samples int64) int {
	if s := int(samples / peakRate); s > 0 {
		return s
	}
	return 1
}

// loudestWindow returns the start and length in seconds of the loudest window of
// n seconds, scored by mean short-term energy per second. Ties go to the earliest
// window. Audio of n seconds or less is previewed whole.
func loudestWindow(energy []float64, n int, totalSeconds float64) (start, length float64) {
	if totalSeconds <= float64(n) || len(energy) <= n {
		return 0, math.Min(totalSeconds, float64(n))
	}
	var sum float64
	for _, e := range energy[:n] {
		sum += e
	}
	best, bestAt := sum, 0
	for i := n; i < len(energy); i++ {
		sum += energy[i] - energy[i-n]
		if sum > best*(1+1e-9) {
			best, bestAt = sum, i-n+1
		}
	}
	start = float64(bestAt)
	if start+float64(n) > totalSeconds { // the last second may be partial
		start = totalSeconds - float64(n)
	}
	return start, float64(n)
}

// bucketize merges a fine envelope into n min/max pairs, rounded for a small JSON.
func bucketize(env [][2]float64, n int) [][2]float64 {
	out := make([][2]float64, n)
	if len(env) == 0 {
		return out
	}
	for b := 0; b < n; b++ {
		from := b * len(env) / n
		to := (b + 1) * len(env) / n
		if to <= from {
			to = from + 1
		}
		lo, hi := 0.0, 0.0
		for _, v := range env[from:min(to, len(env))] {
			lo, hi = math.Min(lo, v[0]), math.Max(hi, v[1])
		}
		out[b] = [2]float64{round3(lo), round3(hi)}
	}
	return out
}

func round3(x float64) float64 { return math.Round(x*1000) / 1000 }

// decodeEnvelope decodes path to mono at peakRate and returns the min/max of
// every envelopeStep samples (0.1 s), scaled to -1..1, and the number of samples.
func decodeEnvelope(ctx context.Context, path string) ([][2]float64, int64, error) {
	in, err := inputArgs(path)
	if err != nil {
		return nil, 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()

	args := append([]string{"-v", "error", "-nostdin"}, in...)
	args = append(args, "-map", "0:a:0", "-ac", "1", "-ar", strconv.Itoa(peakRate), "-f", "s16le", "-")
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, 0, err
	}
	if err := cmd.Start(); err != nil {
		return nil, 0, err
	}

	var env [][2]float64
	var samples int64
	lo, hi, inStep := 0.0, 0.0, 0
	r := bufio.NewReaderSize(stdout, 64*1024)
	buf := make([]byte, 2)
	for {
		if _, err := io.ReadFull(r, buf); err != nil {
			break
		}
		v := float64(int16(binary.LittleEndian.Uint16(buf))) / 32768
		lo, hi = math.Min(lo, v), math.Max(hi, v)
		samples++
		if inStep++; inStep == envelopeStep {
			env = append(env, [2]float64{lo, hi})
			lo, hi, inStep = 0, 0, 0
		}
	}
	if inStep > 0 {
		env = append(env, [2]float64{lo, hi})
	}
	if err := cmd.Wait(); err != nil {
		return nil, 0, fmt.Errorf("ffmpeg: %w: %s", err, truncateString(stderr.String(), 300))
	}
	return env, samples, nil
}

// shortTermEnergyPerSecond returns, for each second of path, the mean linear energy
// of its EBU R128 short-term loudness (3 s window), read from ebur128's 100 ms frames.
func shortTermEnergyPerSecond(ctx context.Context, path string) ([]float64, error) {
	in, err := inputArgs(path)
	if err != nil {
		return nil, err
	}
	meta, err := os.CreateTemp("/tmp/levelmix", "levelmix_r128_*.txt")
	if err != nil {
		return nil, err
	}
	meta.Close()
	defer os.Remove(meta.Name())

	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	args := append([]string{"-v", "error", "-nostdin"}, in...)
	args = append(args, "-map", "0:a:0",
		"-af", "ebur128=metadata=1,ametadata=mode=print:key=lavfi.r128.S:file="+meta.Name(),
		"-f", "null", "-")
	if out, err := exec.CommandContext(ctx, "ffmpeg", args...).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("ffmpeg: %w: %s", err, truncateString(string(out), 300))
	}
	f, err := os.Open(meta.Name())
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return parseShortTerm(f)
}

// parseShortTerm reads ametadata print output: "frame:N pts:P pts_time:T" lines,
// each followed by "lavfi.r128.S=V".
func parseShortTerm(r io.Reader) ([]float64, error) {
	var sums []float64
	var counts []int
	second := -1
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if i := strings.Index(line, "pts_time:"); i >= 0 {
			t, err := strconv.ParseFloat(strings.Fields(line[i+len("pts_time:"):])[0], 64)
			if err != nil {
				return nil, fmt.Errorf("parse %q: %w", line, err)
			}
			second = int(t)
			continue
		}
		v, ok := strings.CutPrefix(line, "lavfi.r128.S=")
		if !ok || second < 0 {
			continue
		}
		lufs, err := strconv.ParseFloat(v, 64)
		if err != nil || math.IsNaN(lufs) || math.IsInf(lufs, 0) {
			lufs = -120 // silence
		}
		for len(sums) <= second {
			sums = append(sums, 0)
			counts = append(counts, 0)
		}
		sums[second] += math.Pow(10, lufs/10)
		counts[second]++
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	for i := range sums {
		if counts[i] > 0 {
			sums[i] /= float64(counts[i])
		}
	}
	return sums, nil
}

// cutClip encodes length seconds of path from start as a 128 kbps stereo mp3.
func cutClip(ctx context.Context, path string, start, length float64, out string) error {
	in, err := inputArgs(path)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	args := []string{"-v", "error", "-nostdin", "-ss", fmt.Sprintf("%.3f", math.Max(start, 0)), "-t", fmt.Sprintf("%.3f", length)}
	args = append(args, in...)
	args = append(args, "-map", "0:a:0", "-map_metadata", "-1",
		"-ac", "2", "-ar", "44100", "-c:a", "libmp3lame", "-b:a", previewClipBitrate, "-y", out)
	if b, err := exec.CommandContext(ctx, "ffmpeg", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("ffmpeg: %w: %s", err, truncateString(string(b), 300))
	}
	return nil
}
