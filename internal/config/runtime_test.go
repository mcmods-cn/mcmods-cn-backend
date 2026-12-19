package config

import (
	"strings"
	"testing"
)

func TestRuntimeDefaultsAndInvalidOverrides(t *testing.T) {
	t.Setenv("MCMODS_SKIP_DOTENV", "true")
	for _, key := range []string{"APP_ROLE", "APP_REPLICA_COUNT", "APP_SHARED_MODE", "DB_SCHEMA_MODE", "DB_PEAK_INSTANCES", "DB_WORKER_MAX_CONNS", "DB_CONNECTION_BUDGET", "DB_MAX_CONNS", "DB_MIN_CONNS", "ACTIVITY_DB_MAX_CONNS", "WORKER_TASK_CONCURRENCY", "SERVER_PROBE_CONCURRENCY", "REDIS_RATE_LIMIT_FAIL_CLOSED"} {
		t.Setenv(key, "")
	}
	cfg := Load()
	if cfg.Role != "all" || cfg.SharedMode() || cfg.RequiresRedis() || cfg.DB.SchemaMode != "auto" || cfg.ConnectionBudget().Worker != 6 {
		t.Fatal("unshared defaults changed")
	}
	for key, value := range map[string]string{
		"APP_ROLE": "admin", "APP_REPLICA_COUNT": "many", "APP_SHARED_MODE": "tru", "DB_SCHEMA_MODE": "skip", "DB_PEAK_INSTANCES": "-1", "DB_WORKER_MAX_CONNS": "11", "DB_CONNECTION_BUDGET": "0", "DB_MAX_CONNS": "4294967308", "DB_MIN_CONNS": "-1", "ACTIVITY_DB_MAX_CONNS": "4294967300", "WORKER_TASK_CONCURRENCY": "0", "SERVER_PROBE_CONCURRENCY": "33", "REDIS_RATE_LIMIT_FAIL_CLOSED": "flase",
	} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, value)
			if err := Load().Validate(); err == nil || !strings.Contains(err.Error(), key) {
				t.Fatalf("%s accepted or not identified: %v", key, err)
			}
		})
	}
}
func TestSharedModeCannotBeDisabledByScalingToOne(t *testing.T) {
	for _, role := range []string{"all", "api", "worker"} {
		cfg := validActivityTestConfig()
		cfg.Role = role
		cfg.Shared = role == "all"
		if !cfg.SharedMode() || !cfg.RequiresRedis() {
			t.Fatalf("unsafe %s policy", role)
		}
		err := cfg.Validate()
		for _, key := range []string{"REDIS_ENABLED", "REDIS_REQUIRED", "REDIS_RATE_LIMIT_FAIL_CLOSED", "REDIS_AUTH_RATE_LIMIT_ENABLED"} {
			if err == nil || !strings.Contains(err.Error(), key) {
				t.Errorf("%s missing %s: %v", role, key, err)
			}
		}
	}
}
func TestDatabasePeakIncludesDrainingAndMaintenance(t *testing.T) {
	cfg := validActivityTestConfig()
	cfg.ReplicaCount = 6
	cfg.DB.Budget = ConnectionBudget{PeakInstances: 10, Maintenance: 12, Other: 18, Ceiling: 190}
	if err := cfg.ValidateConnectionBudget(190); err != nil {
		t.Fatal(err)
	}
	if err := cfg.ValidateConnectionBudget(189); err == nil {
		t.Fatal("exceeded actual server ceiling")
	}
	cfg.DB.Budget.Ceiling--
	if err := cfg.ValidateConnectionBudget(200); err == nil {
		t.Fatal("ignored configured ceiling")
	}
	cfg.DB.Budget.PeakInstances = 5
	if err := cfg.ValidateConnectionBudget(200); err == nil {
		t.Fatal("undercounted live instances")
	}
}
