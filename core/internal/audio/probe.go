package audio

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// ProbeDuration returns the duration of an mp3, wav or flac file (local path or URL)
// in whole seconds, truncated like the worker stores it (minimum 1 for non-empty audio).
// The demuxer is forced from the extension so ffprobe never follows playlists or
// other references inside a user-supplied file.
func ProbeDuration(ctx context.Context, src, format string) (int, error) {
	demuxer := strings.ToLower(strings.TrimPrefix(format, "."))
	switch demuxer {
	case "mp3", "wav", "flac":
	default:
		return 0, fmt.Errorf("unsupported format %q", format)
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	out, err := exec.CommandContext(ctx, "ffprobe",
		"-v", "error",
		"-f", demuxer,
		"-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1",
		src).Output()
	if err != nil {
		return 0, fmt.Errorf("ffprobe: %w", err)
	}

	var d float64
	if _, err := fmt.Sscanf(strings.TrimSpace(string(out)), "%f", &d); err != nil {
		return 0, fmt.Errorf("parse duration %q: %w", out, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("no duration")
	}
	if int(d) == 0 {
		return 1, nil
	}
	return int(d), nil
}
