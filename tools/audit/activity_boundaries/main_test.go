package main

import "testing"

func TestReadEvidenceRequiresHandlerAndMethod(t *testing.T) {
	for _, h := range []string{"ossUploadLogs", "ossDownloadStats", "downloadCommentAttachment"} {
		if !includeRoute("GET", h) || includeRoute("HEAD", h) {
			t.Fatal(h)
		}
	}
	if includeRoute("GET", "unknown") || !includeRoute("POST", "unknown") {
		t.Fatal("method filter")
	}
}
