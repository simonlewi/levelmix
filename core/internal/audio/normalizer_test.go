package audio

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNormalizeLoudness(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "levelmix-test-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	testCases := []struct {
		name       string
		inputFile  string
		targetLUFS float64
		options    OutputOptions
		wantError  bool
	}{
		{
			name:       "Basic normalization",
			inputFile:  "testdata/sample.wav",
			targetLUFS: -14.0,
			options: OutputOptions{
				Codec: "pcm_s16le",
			},
			wantError: false,
		},
		{
			name:       "MP3 output",
			inputFile:  "testdata/sample.wav",
			targetLUFS: -14.0,
			options: OutputOptions{
				Codec:   "libmp3lame",
				Bitrate: "320k",
			},
			wantError: false,
		},
		{
			name:       "DJ Mix preset",
			inputFile:  "testdata/sample.wav",
			targetLUFS: DJMixLUFS,
			options:    OutputOptions{Codec: "pcm_s16le"},
			wantError:  false,
		},
		{
			name:       "Podcast preset",
			inputFile:  "testdata/sample.wav",
			targetLUFS: PodcastLUFS,
			options:    OutputOptions{Codec: "pcm_s16le"},
			wantError:  false,
		},
		{
			name:       "Broadcast preset",
			inputFile:  "testdata/sample.wav",
			targetLUFS: BroadcastLUFS,
			options:    OutputOptions{Codec: "pcm_s16le"},
			wantError:  false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			info, err := AnalyzeLoudness(tc.inputFile)
			if err != nil {
				t.Fatalf("Failed to analyze input file: %v", err)
			}

			outputFile := filepath.Join(tmpDir, "output.wav")

			err = NormalizeLoudness(tc.inputFile, outputFile, tc.targetLUFS, info, tc.options, &SilenceInfo{}, false)
			if (err != nil) != tc.wantError {
				t.Errorf("NormalizeLoudness() error = %v, wantError %v", err, tc.wantError)
				return
			}

			if tc.wantError {
				return
			}

			if _, err := os.Stat(outputFile); os.IsNotExist(err) {
				t.Errorf("Output file was not created")
				return
			}

			outputInfo, err := AnalyzeLoudness(outputFile)
			if err != nil {
				t.Fatalf("Failed to analyze output file: %v", err)
			}

			if diff := abs(outputInfo.InputI - tc.targetLUFS); diff > 0.5 {
				t.Errorf("Output LUFS = %.2f, want %.2f (±0.5)", outputInfo.InputI, tc.targetLUFS)
			}
		})
	}
}

func abs(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}

// TestStreamingTurndown checks the turndown against real mixes, using the
// predicted peak and the loudness measured right after the limiter.
func TestStreamingTurndown(t *testing.T) {
	mixes := []struct {
		name          string
		predictedPeak float64
		limitedLUFS   float64
	}{
		// -13.7 LUFS / +1.5 dBTP input, gained to -5.0: 3.5 dB lost
		{"mix 1", 10.1, -8.5},
		// -11.9 LUFS / +1.1 dBTP input, gained to -4.7: 3.4 dB lost
		{"mix 2", 8.3, -8.1},
	}

	for _, m := range mixes {
		turndown := streamingTurndown(StreamingLUFS-DJMixLUFS, m.predictedPeak)
		output := m.limitedLUFS - 1.0 + turndown // -1 dB headroom step, then turndown

		// At or slightly above -14, never under
		if output < StreamingLUFS || output > StreamingLUFS+1.0 {
			t.Errorf("%s: turndown %.2f dB gives %.2f LUFS, want %.1f to %.1f",
				m.name, turndown, output, StreamingLUFS, StreamingLUFS+1.0)
		}
	}

	// Peak safety: always turn down at least 1 dB
	if got := streamingTurndown(StreamingLUFS-DJMixLUFS, 40.0); got != -1.0 {
		t.Errorf("streamingTurndown at extreme overshoot = %.2f, want -1.0", got)
	}
}
