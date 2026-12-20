package main

import (
	"strings"
	"testing"
)

func TestInvalidOperatorOptionsCannotStartInitialization(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"-verify", "-bootstrap-admin"}, "cannot be combined"},
		{[]string{"-timeout", "0"}, "timeout must be positive"},
		{[]string{"verify"}, "positional arguments"},
	} {
		if err := run(t.Context(), tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("run(%v) returned %v, want %q", tc.args, err, tc.want)
		}
	}
}
