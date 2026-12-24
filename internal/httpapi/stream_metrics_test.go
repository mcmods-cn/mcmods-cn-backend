package httpapi

import (
	"mcmods-cn-backend/internal/observability"
	"mcmods-cn-backend/internal/queue"
	"testing"
)

func TestStreamSamplesIndependentOfDatabaseSuccess(t *testing.T) {
	good := &queue.StreamUsage{MaxBytes: 100, Bytes: 77}
	for _, main := range []*queue.StreamUsage{nil, good} {
		for _, dead := range []*queue.StreamUsage{nil, good} {
			v := observability.Values{}
			streamMetrics(v, main, dead)
			for key, s := range map[string]*queue.StreamUsage{"stream": main, "dlq_stream": dead} {
				if _, has := v[key+"_bytes"]; has != (s != nil) || v[key+"_sample_up"] != observability.Bool(s != nil) {
					t.Fatal(v)
				}
			}
		}
	}
}
