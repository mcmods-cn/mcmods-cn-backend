package serverprobe

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/png"
	"strings"
	"testing"
)

func TestFaviconRequiresFullImageAndReencodes(t *testing.T) {
	const prefix = "data:image/png;base64,"
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 512, 256))); err != nil {
		t.Fatal(err)
	}
	encode := func(data []byte) string { return prefix + base64.StdEncoding.EncodeToString(data) }
	if safeFavicon(encode(b.Bytes()[:b.Len()-12])) != "" {
		t.Fatal("accepted truncated image")
	}
	uri := safeFavicon(encode(append(b.Bytes(), []byte("PRIVATE")...)))
	data, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(uri, prefix))
	if err != nil || len(data) > 32768 || bytes.Contains(data, []byte("PRIVATE")) {
		t.Fatal("unsafe output", err)
	}
	result, err := png.Decode(bytes.NewReader(data))
	if err != nil || result.Bounds() != image.Rect(0, 0, 72, 36) {
		t.Fatal(result, err)
	}
}
