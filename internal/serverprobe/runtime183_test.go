package serverprobe

import (
	"net"
	"strings"
	"testing"
)

func TestF03PassiveBudgetAndEgress(t *testing.T) {
	for _, ip := range []string{"192.88.99.1", "2002:100::1", "2001:1::1", "3fff::1", "64:ff9b::808:808"} {
		if isPublicServerIP(net.ParseIP(ip)) {
			t.Fatal(ip)
		}
	}
	list := `{"modinfo":{"modList":[` + strings.Repeat(`{"modid":"x"},`, 5000) + `{}]}}`
	got, e := summarizeForgeStatus([]byte(list))
	if e != nil || !got.Truncated || len(got.Mods) != 4096 {
		t.Fatal(e, len(got.Mods))
	}
}
