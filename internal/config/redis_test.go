package config

import "testing"

func TestRedisTopologyValidation(t *testing.T) {
	for _, mode := range []string{"cluster", "sentinel"} {
		t.Setenv("REDIS_MODE", mode)
		t.Setenv("REDIS_ADDRS", "127.0.0.1:26379, localhost:26380")
		r := Load().Redis
		if mode == "cluster" {
			r.DB = 1
		} else {
			r.MasterName = ""
		}
		if r.validateTopology(false) == nil {
			t.Fatal("accepted invalid", mode)
		}
		r.DB = 0
		if mode == "sentinel" {
			r.MasterName = "primary"
		}
		if err := r.validateTopology(false); err != nil {
			t.Fatal(err)
		}
		r.TLS = true
		r.InsecureSkipVerify = true
		if r.validateTopology(false) == nil {
			t.Fatal("shared TLS verification disabled")
		}
		r.InsecureSkipVerify = false
		r.CertFile = "missing"
		if r.validateTopology(true) == nil {
			t.Fatal("missing key")
		}
	}
}
