package config

import (
	"testing"
	"time"
)

func TestOSSAvailabilityRejectsStaleSnapshots(t *testing.T) {
	gate := new(OSSAvailability)
	if !gate.Blocked() {
		t.Fatal("no refresh yet")
	}
	for _, state := range []string{"ready", "disabled", "unconfigured", "read_error", "decrypt_error", "lifecycle_policy_error", "unknown"} {
		gate.Publish(state, [32]byte{1})
		healthy := state == "ready" || state == "disabled" || state == "unconfigured"
		if gate.Blocked() == healthy || gate.Health().State != state {
			t.Fatalf("incorrect classification %s", state)
		}
		gate.snapshot.Store(&OSSHealth{State: state, CheckedAt: time.Now().Add(-time.Minute)})
		if h := gate.Health(); h.State != "read_error" || !h.Blocked() {
			t.Fatalf("stale %s published as %+v", state, h)
		}
	}
}
