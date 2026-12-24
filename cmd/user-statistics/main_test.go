package main

import (
	"flag"
	"io"
	"testing"
)

func TestScopeDoesNotTurnAnInvalidUserSelectionIntoAnAllUserRun(t *testing.T) {
	for _, tc := range []struct {
		name  string
		args  []string
		ok    bool
		user  string
		batch int
	}{
		{"implicit", nil, false, "", 0}, {"all", []string{"-all"}, true, "", 200}, {"conflict", []string{"-all", "-user", "testuser1"}, false, "", 0},
		{"batch", []string{"-all", "-batch-size", "40"}, true, "", 40},
		{"default batch", []string{"-all", "-batch-size", "0"}, true, "", 200},
		{"negative batch", []string{"-all", "-batch-size", "-1"}, false, "", 0},
		{"oversized batch", []string{"-all", "-batch-size", "1001"}, false, "", 0},
		{"negative cursor", []string{"-all", "-after", "-1"}, false, "", 0},
		{"single with cursor", []string{"-user", "testuser1", "-after", "1"}, false, "", 0},
		{"single", []string{"-user", "testuser1", "-batch-size", "20"}, true, "testuser1", 20},
		{"positional", []string{"testuser1"}, false, "", 0},
		{"positional after batch", []string{"-batch-size", "50", "testuser1"}, false, "", 0},
		{"empty expanded variable", []string{"-user", ""}, false, "", 0},
		{"whitespace", []string{"-user", "   "}, false, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flags := flag.NewFlagSet("user-statistics", flag.ContinueOnError)
			flags.SetOutput(io.Discard)
			got, err := parseScope(flags, tc.args)
			if (err == nil) != tc.ok || tc.ok && (got.UserPublicID != tc.user || got.BatchSize != tc.batch) {
				t.Fatalf("selection=%+v err=%v", got, err)
			}
		})
	}
}
