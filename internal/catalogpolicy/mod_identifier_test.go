package catalogpolicy

import (
	"strings"
	"testing"
)

func TestNormalizeModIdentifierFilterAndProbe(t *testing.T) {
	for input, want := range map[string]string{
		" .My_mod-1 ": ".my_mod-1", "_": "_", "-": "-", "a:b": "", "中文": "",
		strings.Repeat("a", 128): strings.Repeat("a", 128), strings.Repeat("a", 129): "",
	} {
		if got := NormalizeModIdentifier(input); got != want {
			t.Errorf("%q = %q, want %q", input, got, want)
		}
	}
}
