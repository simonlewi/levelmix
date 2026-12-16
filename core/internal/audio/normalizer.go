package audio

import (
	"fmt"
	"log"
	"math"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

func NormalizeLoudness(inputFile, outputFile string, targetLUFS float64, info *LoudnessInfo, options OutputOptions, silenceInfo *SilenceInfo, noiseReduction bool) error {
	numThreads := runtime.NumCPU()

	if targetLUFS < MinLUFS || targetLUFS > MaxLUFS {
		return fmt.Errorf("target LUFS %.1f is outside valid range (%.1f to %.1f)", targetLUFS, MinLUFS, MaxLUFS)
	}

	log.Printf("[INFO] Input: %.1f LUFS (LRA: %.1f, Peak: %.1f dB)", info.InputI, info.InputLRA, info.InputTP)

	// Streaming is limited at DJ level for density, then turned down to its target
	limitLUFS := targetLUFS
	if targetLUFS == StreamingLUFS {
		limitLUFS = DJMixLUFS
	}

	adjustedTarget, processingNote := calculateDynamicsAwareTarget(limitLUFS, info)
	gainDB := adjustedTarget - info.InputI
	predictedPeak := info.InputTP + gainDB
	log.Printf("[INFO] Target: %.1f LUFS → Adjusted: %.1f LUFS (%s)", limitLUFS, adjustedTarget, processingNote)

	log.Printf("[INFO] Applying %.1f dB gain for normalization (predicted peak: %.1f dB)", gainDB, predictedPeak)

	// Build filter chain
	var filters []string

	// Add trim filter first (if we have silence to remove)
	if silenceInfo != nil && silenceInfo.NeedsTrimming() {
		trimFilter := silenceInfo.TrimFilter()
		filters = append(filters, trimFilter)
		log.Printf("[INFO] Trimming: removing %.2fs from start, %.2fs from end",
			silenceInfo.TrimStart,
			silenceInfo.TotalDuration-silenceInfo.TrimEnd)
	}

	// Add noise reduction if enabled (after trim, before gain)
	if noiseReduction {
		filters = append(filters, "afftdn=nr=10:nf=-25:tn=1")
		log.Printf("[INFO] Noise reduction enabled (afftdn)")
	}

	// Add normalization chain: gain + limiter
	if predictedPeak > -1.0 {
		// Peaks will hit 0dB - limit and apply -1dB headroom.
		// Resample to the output rate first so nothing resamples after the
		// limiter, and limit at 4x oversampling to catch intersample peaks.
		// The -1 dBFS ceiling leaves room for the overshoot that remains after
		// downsampling and MP3 encoding (measured ≤ -1.1 dBTP on real mixes).
		filters = append(filters, "aresample=44100")
		filters = append(filters, fmt.Sprintf("volume=%.2fdB", gainDB))
		filters = append(filters, "aresample=176400")
		filters = append(filters, "alimiter=limit=0.891:level=false:attack=20:release=200")
		filters = append(filters, "aresample=44100")
		filters = append(filters, "volume=-1dB")
		log.Printf("[INFO] Normalizing with gain + oversampled limiter (-1 dBFS ceiling) + headroom (-1dB)")
	} else {
		// Peaks stay safe - still apply limiter for consistency
		filters = append(filters, fmt.Sprintf("volume=%.2fdB", gainDB))
		filters = append(filters, "alimiter=limit=1.0:level=false:attack=20:release=200")
		log.Printf("[INFO] Normalizing with gain + limiter (peaks at %.1f dB)", predictedPeak)
	}

	if limitLUFS != targetLUFS {
		turndown := streamingTurndown(targetLUFS-limitLUFS, predictedPeak)
		filters = append(filters, fmt.Sprintf("volume=%.2fdB", turndown))
		log.Printf("[INFO] Turning down %.1f dB to reach %.1f LUFS", -turndown, targetLUFS)
	}

	filterChain := strings.Join(filters, ",")

	in, err := inputArgs(inputFile)
	if err != nil {
		return err
	}
	args := buildFFmpegArgs(in, outputFile, filterChain, numThreads, options)

	log.Printf("[INFO] Processing audio (dynamics preserved)...")

	cmd := exec.Command("ffmpeg", args...)
	output, err := cmd.CombinedOutput()

	if err != nil {
		log.Printf("[ERROR] FFmpeg error: %v", err)
		log.Printf("[ERROR] FFmpeg output: %s", string(output))
		return fmt.Errorf("normalization failed: %w", err)
	}

	log.Printf("[INFO] Normalization complete")
	return nil
}

// streamingTurndown returns the volume change (negative dB) that takes audio
// limited at DJ level down by levelDrop. The -1 dB headroom step and the
// limiter both remove loudness, so that is given back. The limiter's loss is
// estimated from how far predicted peaks overshoot 0 dBFS: 0.55 dB per dB
// beyond 2 dB. Fitted to two real mixes (3.5 dB lost at 10.1 dB overshoot,
// 3.4 dB at 8.3 dB), leaning high so output lands at or just above the
// target rather than under it.
func streamingTurndown(levelDrop, predictedPeak float64) float64 {
	turndown := levelDrop
	if predictedPeak > -1.0 {
		turndown += 1.0
	}
	if predictedPeak > 2.0 {
		turndown += 0.55 * (predictedPeak - 2.0)
	}
	// Turn down at least 1 dB so limited peaks stay at or below -1 dBFS
	return math.Min(turndown, -1.0)
}

func calculateDynamicsAwareTarget(targetLUFS float64, info *LoudnessInfo) (float64, string) {
	lra := info.InputLRA

	var adjustment float64
	var description string

	switch {
	case lra < 4.0:
		adjustment = 0
		description = "low dynamics - direct targeting"
	case lra < 6.0:
		adjustment = (lra - 4.0) * 0.25
		description = fmt.Sprintf("moderate dynamics - +%.1f dB adjustment", adjustment)
	case lra < 9.0:
		adjustment = 0.5 + (lra-6.0)*0.33
		description = fmt.Sprintf("good dynamics - +%.1f dB adjustment", adjustment)
	case lra < 12.0:
		adjustment = 1.5 + (lra-9.0)*0.5
		description = fmt.Sprintf("high dynamics - +%.1f dB adjustment", adjustment)
	default:
		adjustment = math.Min(3.0+(lra-12.0)*0.25, 5.0)
		description = fmt.Sprintf("very high dynamics - +%.1f dB adjustment", adjustment)
	}

	adjusted := targetLUFS + adjustment

	if adjusted > MaxLUFS {
		description = fmt.Sprintf("%s (capped at %.0f LUFS)", description, MaxLUFS)
		return MaxLUFS, description
	}

	if adjusted < MinLUFS {
		return MinLUFS, fmt.Sprintf("%s (capped at %.0f LUFS)", description, MinLUFS)
	}

	return adjusted, description
}

// buildFFmpegArgs builds the normalize command. in is the pinned input from inputArgs.
func buildFFmpegArgs(in []string, outputFile, filterChain string, numThreads int, options OutputOptions) []string {
	args := []string{"-threads", fmt.Sprintf("%d", numThreads)}
	args = append(args, in...)
	args = append(args,
		"-af", filterChain,
		"-preset", "ultrafast",
		"-movflags", "+faststart",
		"-max_muxing_queue_size", "9999",
	)

	outputExt := strings.ToLower(filepath.Ext(outputFile))

	if options.Codec != "" {
		args = append(args, "-c:a", options.Codec)
	} else {
		switch outputExt {
		case ".mp3":
			args = append(args, "-c:a", "libmp3lame")
		case ".wav":
			args = append(args, "-c:a", "pcm_s16le")
		case ".flac":
			args = append(args, "-c:a", "flac")
		default:
			args = append(args, "-c:a", "pcm_s16le")
		}
	}

	if options.Bitrate != "" {
		args = append(args, "-b:a", options.Bitrate)
	} else if outputExt == ".mp3" {
		args = append(args, "-b:a", "320k")
	}

	args = append(args, "-ar", "44100")

	if len(options.ExtraOptions) > 0 {
		args = append(args, options.ExtraOptions...)
	}

	args = append(args, "-y", outputFile)
	return args
}

func ValidateLUFS(lufs float64) error {
	if lufs < MinLUFS || lufs > MaxLUFS {
		return fmt.Errorf("LUFS value %.1f is outside valid range (%.1f to %.1f)", lufs, MinLUFS, MaxLUFS)
	}
	return nil
}

func GetPresetLUFS(preset string) (float64, error) {
	presetLower := strings.ToLower(preset)

	switch presetLower {
	case "default", "club", "dj":
		return DJMixLUFS, nil
	case "streaming", "spotify", "apple":
		return StreamingLUFS, nil
	case "podcast":
		return PodcastLUFS, nil
	case "broadcast", "radio":
		return BroadcastLUFS, nil
	default:
		return 0, fmt.Errorf("unknown preset: %s", preset)
	}
}
