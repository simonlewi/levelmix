package handlers

import (
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/simonlewi/levelmix/pkg/storage"
)

func TestCheckFileAccess(t *testing.T) {
	gin.SetMode(gin.TestMode)
	owner, other := "u1", "u2"
	tests := []struct {
		name   string
		fileBy *string
		viewer string // "" = not logged in
		want   fileAccess
	}{
		{"anonymous upload, logged out", nil, "", accessAllowed},
		{"anonymous upload, logged in", nil, other, accessAllowed},
		{"owner", &owner, owner, accessAllowed},
		{"logged out", &owner, "", accessNeedsLogin},
		{"another user", &owner, other, accessDenied},
	}
	for _, tt := range tests {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		if tt.viewer != "" {
			c.Set("user", &storage.User{ID: tt.viewer})
		}
		if got := checkFileAccess(c, &storage.AudioFile{UserID: tt.fileBy}); got != tt.want {
			t.Errorf("%s: got %d, want %d", tt.name, got, tt.want)
		}
	}
}
