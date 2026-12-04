package httpapi

import (
	"mcmods-cn-backend/internal/config"
	"strings"
	"testing"
)

func TestStickerGIFLogicalCanvasIsCheckedBeforeFrames(t *testing.T) {
	// A complete GIF header with a valid color table, followed by an invalid frame.
	data := append([]byte("GIF89a"), 64, 0, 64, 0, 128, 0, 0, 0, 0, 0, 255, 255, 255, 0)
	for _, limits := range []config.StickerConfig{{MaxBytes: 1024, MaxEdge: 32, MaxPixels: 8192}, {MaxBytes: 1024, MaxEdge: 128, MaxPixels: 2048}} {
		_, _, _, err := sanitizeStickerImage(data, "image/gif", limits)
		if err == nil || !strings.Contains(err.Error(), "dimensions") {
			t.Fatalf("expected canvas rejection before frame decoding, got %v", err)
		}
	}
}
