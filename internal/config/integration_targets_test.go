package config

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestIntegrationTargetsRejectChangedSingleServiceBeforeConnecting(t *testing.T) {
	base := map[string]string{"APP_ENV": "test", "MCMODS_SKIP_DOTENV": "true", "MCMODS_TEST_OWNER": "0123456789abcdef0123456789abcdef", "MCMODS_TEST_PROVISIONER": "native",
		"REDIS_NAMESPACE": "owned", "REDIS_PASSWORD": "redis-owned", "NATS_TOKEN": "nats-owned", "MCMODS_TEST_TYPESENSE_API_KEY": "search-owned"}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	addr := listener.Addr().String()
	base["REDIS_ADDR"] = addr
	base["DATABASE_URL"] = "postgres://fixture:local@" + addr + "/owned?sslmode=disable"
	base["MCMODS_TEST_DATABASE_URL"] = base["DATABASE_URL"]
	base["NATS_URL"] = "nats://" + addr
	base["MCMODS_TEST_NATS_URL"] = base["NATS_URL"]
	base["MCMODS_TEST_TYPESENSE_URL"] = "http://" + addr
	for _, service := range []string{"POSTGRES", "REDIS", "NATS", "TYPESENSE"} {
		base["MCMODS_TEST_"+service+"_PID"] = strconv.Itoa(os.Getpid())
	}
	if nativeTestListenerOwned(t.Context(), "0", addr) {
		t.Fatal("unregistered listener")
	}
	path := filepath.Join(t.TempDir(), "targets.json")
	raw, _ := json.Marshal(base)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ flag, changed, invalid string }{
		{"MCMODS_RUN_DB_INTEGRATION", "DATABASE_URL", "postgres://fixture@127.0.0.1:5432/other?sslmode=disable"},
		{"MCMODS_RUN_REDIS_INTEGRATION", "REDIS_PASSWORD", "other"},
		{"MCMODS_RUN_REDIS_INTEGRATION", "REDIS_MODE", "sentinel"},
		{"MCMODS_RUN_REDIS_INTEGRATION", "REDIS_ADDRS", "127.0.0.1:9"},
		{"MCMODS_RUN_NATS_INTEGRATION", "NATS_TOKEN", "other"},
		{"MCMODS_RUN_TYPESENSE_INTEGRATION", "MCMODS_TEST_TYPESENSE_URL", "http://127.0.0.1:19999"},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			env := map[string]string{tc.flag: "1", stateVariable: path, ownerVariable: base[ownerVariable], "APP_ENV": "test", "MCMODS_SKIP_DOTENV": "true"}
			switch tc.flag {
			case "MCMODS_RUN_DB_INTEGRATION":
				env["DATABASE_URL"] = base["DATABASE_URL"]
				env["MCMODS_TEST_DATABASE_URL"] = base["MCMODS_TEST_DATABASE_URL"]
			case "MCMODS_RUN_REDIS_INTEGRATION":
				for _, k := range []string{"REDIS_ADDR", "REDIS_PASSWORD", "REDIS_NAMESPACE"} {
					env[k] = base[k]
				}
			case "MCMODS_RUN_NATS_INTEGRATION":
				for _, k := range []string{"NATS_URL", "MCMODS_TEST_NATS_URL", "NATS_TOKEN"} {
					env[k] = base[k]
				}
			default:
				env["MCMODS_TEST_TYPESENSE_URL"] = base["MCMODS_TEST_TYPESENSE_URL"]
				env["MCMODS_TEST_TYPESENSE_API_KEY"] = base["MCMODS_TEST_TYPESENSE_API_KEY"]
			}
			get := func(k string) string { return env[k] }
			if err := validateIntegrationTargets(get); err != nil {
				t.Fatalf("registered service: %v", err)
			}
			env[tc.changed] = tc.invalid
			if err := validateIntegrationTargets(get); err == nil {
				t.Fatal("accepted unregistered setting")
			}
			delete(env, stateVariable)
			if err := validateIntegrationTargets(get); err == nil {
				t.Fatal("accepted missing ownership record")
			}
		})
	}
}
