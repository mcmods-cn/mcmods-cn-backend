package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOCT02AccessLogRecordsTheCommittedHTTPStatus(t *testing.T) {
	for _, bodyFirst := range []bool{false, true} {
		t.Run(map[bool]string{false: "explicit", true: "implicit"}[bodyFirst], func(t *testing.T) {
			actual := httptest.NewRecorder()
			recorder := &responseRecorder{ResponseWriter: actual}
			if bodyFirst {
				_, _ = recorder.Write([]byte("ok"))
			} else {
				recorder.WriteHeader(http.StatusOK)
			}
			recorder.WriteHeader(http.StatusInternalServerError)
			if actual.Code != http.StatusOK || recorder.status != actual.Code {
				t.Fatalf("actual HTTP status=%d logged=%d", actual.Code, recorder.status)
			}
		})
	}
}

func TestResponseCancellationIsSampledAtCommit(t *testing.T) {
	for name, commit := range map[string]func(*responseRecorder){
		"header": func(r *responseRecorder) { r.WriteHeader(http.StatusServiceUnavailable) },
		"body":   func(r *responseRecorder) { _, _ = r.Write([]byte("message")) },
		"stream": func(r *responseRecorder) { r.Flush() },
		"copy":   func(r *responseRecorder) { _, _ = r.ReadFrom(strings.NewReader("message")) },
	} {
		t.Run(name, func(t *testing.T) {
			for _, early := range []bool{false, true} {
				ctx, cancel := context.WithCancel(context.Background())
				w := httptest.NewRecorder()
				r := &responseRecorder{ResponseWriter: w, requestContext: ctx}
				if early {
					cancel()
				}
				commit(r)
				cancel()
				r.WriteHeader(http.StatusBadGateway)
				if r.canceledBeforeResponse != early || r.status != w.Code {
					t.Fatalf("canceled before response=%v want %v, logged status=%d committed=%d", r.canceledBeforeResponse, early, r.status, w.Code)
				}
			}
		})
	}
}
