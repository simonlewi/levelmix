package audio

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// demuxerFor maps a user file's format or extension to the only demuxer ffmpeg may
// use for it. ffmpeg must never guess the format of a user file: a playlist renamed
// to .mp3 would make it open the files or URLs the playlist lists.
func demuxerFor(format string) (string, error) {
	demuxer := strings.ToLower(strings.TrimPrefix(format, "."))
	switch demuxer {
	case "mp3", "wav", "flac":
		return demuxer, nil
	}
	return "", fmt.Errorf("unsupported format %q", format)
}

// inputArgs are the ffmpeg/ffprobe options that open a local user file: the demuxer
// is forced from the file's extension and only local files may be read.
func inputArgs(path string) ([]string, error) {
	demuxer, err := demuxerFor(filepath.Ext(path))
	if err != nil {
		return nil, err
	}
	return []string{"-f", demuxer, "-protocol_whitelist", "file", "-i", path}, nil
}

// ProbeDuration returns the duration of an mp3, wav or flac file (local path or URL)
// in whole seconds, truncated like the worker stores it (minimum 1 for non-empty audio).
// The demuxer is forced from the extension so ffprobe never follows playlists or
// other references inside a user-supplied file.
func ProbeDuration(ctx context.Context, src, format string) (int, error) {
	demuxer, err := demuxerFor(format)
	if err != nil {
		return 0, err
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
