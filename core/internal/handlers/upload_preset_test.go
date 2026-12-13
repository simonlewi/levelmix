package handlers

import "testing"

func TestPresetTargetLUFS(t *testing.T) {
	tests := []struct {
		preset string
		want   float64
	}{
		{"", -5.0},
		{"dj", -5.0},
		{"streaming", -14.0},
		{"podcast", -16.0},
		{"broadcast", -23.0},
	}

	for _, tt := range tests {
		got, err := presetTargetLUFS(tt.preset)
		if err != nil {
			t.Errorf("presetTargetLUFS(%q) error = %v", tt.preset, err)
			continue
		}
		if got != tt.want {
			t.Errorf("presetTargetLUFS(%q) = %.1f, want %.1f", tt.preset, got, tt.want)
		}
	}

	if _, err := presetTargetLUFS("custom"); err == nil {
		t.Error("presetTargetLUFS(\"custom\") expected error, got nil")
	}
}
