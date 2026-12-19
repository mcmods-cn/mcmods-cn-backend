package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type WorkerConfig struct {
	Tasks, Schedules, ServerProbes int
}

type ConnectionBudget struct {
	PeakInstances, Ceiling, Maintenance, Other, Worker int
}

func (cfg Config) HasAPI() bool     { return cfg.Role != "worker" }
func (cfg Config) HasWorkers() bool { return cfg.Role != "api" }
func (cfg Config) SharedMode() bool {
	return cfg.Shared || cfg.ReplicaCount > 1 || cfg.Role == "api" || cfg.Role == "worker"
}
func (cfg Config) RequiresRedis() bool {
	return cfg.SharedMode() || cfg.Redis.Required || cfg.Redis.RateLimitFailClosed
}

// Do not silently fall back to single-process defaults on a malformed declaration.
// Parse before converting to int32 so overflowing pool sizes cannot wrap.
func (cfg *Config) loadRuntime() {
	invalid := func(key string) {
		cfg.runtimeConfigError = errors.Join(cfg.runtimeConfigError, fmt.Errorf("invalid %s", key))
	}
	number := func(key string, fallback int) int {
		raw := strings.TrimSpace(os.Getenv(key))
		if raw == "" {
			return fallback
		}
		n, err := strconv.ParseInt(raw, 10, 32)
		if err != nil || n < 0 {
			invalid(key)
			return fallback
		}
		return int(n)
	}
	positive := func(key string, fallback int) int {
		n := number(key, fallback)
		if n == 0 && os.Getenv(key) != "" {
			invalid(key)
		}
		return n
	}
	for _, key := range []string{"REDIS_TLS_ENABLED", "REDIS_TLS_INSECURE_SKIP_VERIFY", "APP_SHARED_MODE", "REDIS_ENABLED", "REDIS_REQUIRED", "REDIS_RATE_LIMIT_FAIL_CLOSED", "REDIS_AUTH_RATE_LIMIT_ENABLED"} {
		switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
		case "", "1", "0", "yes", "no", "true", "false", "on", "off":
		default:
			invalid(key)
		}
	}
	for _, key := range []string{"NATS_JETSTREAM_REPLICAS", "NATS_JETSTREAM_MAX_BYTES", "NATS_JETSTREAM_NEW_STREAM_MAX_BYTES", "NATS_JETSTREAM_MAX_AGE_SECONDS", "NATS_JETSTREAM_DEAD_LETTER_MAX_BYTES", "NATS_JETSTREAM_DEAD_LETTER_MAX_AGE_SECONDS"} {
		if v := os.Getenv(key); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n <= 0 || strings.HasSuffix(key, "_SECONDS") && n > 31536000 {
				invalid(key)
			}
		}
	}
	cfg.OSSStartupPolicy = getenv("OSS_STARTUP_POLICY", "strict")
	if cfg.OSSStartupPolicy != "strict" && cfg.OSSStartupPolicy != "capability" {
		invalid("OSS_STARTUP_POLICY")
	}
	if format := getenv("LOG_FORMAT", "text"); format != "text" && format != "json" {
		invalid("LOG_FORMAT")
	}
	cfg.Role = getenv("APP_ROLE", "all")
	cfg.Shared = getenvBool("APP_SHARED_MODE", false)
	cfg.ReplicaCount = positive("APP_REPLICA_COUNT", 1)
	if v := strings.TrimSpace(os.Getenv("REDIS_ADDRS")); v != "" {
		for _, addr := range strings.Split(v, ",") {
			cfg.Redis.Addrs = append(cfg.Redis.Addrs, strings.TrimSpace(addr))
		}
	}
	for _, k := range []string{"REDIS_DIAL_TIMEOUT_MS", "REDIS_READ_TIMEOUT_MS", "REDIS_WRITE_TIMEOUT_MS"} {
		positive(k, 200)
	}
	cfg.Redis.DB = number("REDIS_DB", 0)
	cfg.Redis.PoolTimeout = time.Duration(positive("REDIS_POOL_TIMEOUT_MS", 100)) * time.Millisecond
	cfg.Redis.DialAttempts = positive("REDIS_DIAL_ATTEMPTS", 1)
	cfg.Redis.LoadConcurrency = positive("CACHE_LOAD_CONCURRENCY", 8)
	if cfg.Redis.LoadConcurrency > 256 {
		invalid("CACHE_LOAD_CONCURRENCY")
	}
	cfg.Redis.RateLimitFailClosed = getenvBool("REDIS_RATE_LIMIT_FAIL_CLOSED", cfg.SharedMode())
	cfg.Workers = WorkerConfig{
		Tasks:        positive("WORKER_TASK_CONCURRENCY", 8),
		Schedules:    positive("WORKER_SCHEDULE_CONCURRENCY", 3),
		ServerProbes: positive("SERVER_PROBE_CONCURRENCY", 32),
	}
	cfg.DB.SchemaMode = getenv("DB_SCHEMA_MODE", "auto")
	cfg.DB.MaxConns = int32(number("DB_MAX_CONNS", 12))
	cfg.DB.MinConns = int32(number("DB_MIN_CONNS", 2))
	cfg.Activity.DBMaxConns = int32(number("ACTIVITY_DB_MAX_CONNS", 4))
	cfg.Activity.DBMinConns = int32(number("ACTIVITY_DB_MIN_CONNS", 1))
	cfg.DB.Budget = ConnectionBudget{
		PeakInstances: positive("DB_PEAK_INSTANCES", 0), Ceiling: positive("DB_CONNECTION_BUDGET", 0),
		Maintenance: positive("DB_MAINTENANCE_MAX_CONNS", 2), Other: number("DB_OTHER_CONNS", 4),
		Worker: positive("DB_WORKER_MAX_CONNS", 0),
	}
}

func (cfg Config) validateRuntime() error {
	var role, schema, workers error
	switch cfg.Role {
	case "", "all", "api", "worker":
	default:
		role = errors.New("APP_ROLE must be all, api or worker")
	}
	switch cfg.DB.SchemaMode {
	case "", "auto", "verify":
	default:
		schema = errors.New("DB_SCHEMA_MODE must be auto or verify")
	}
	w := cfg.Workers
	if w.Tasks < 0 || w.Tasks > 1000 || w.Schedules < 0 || w.Schedules > 100 || w.ServerProbes < 0 || w.ServerProbes > 32 {
		workers = errors.New("WORKER_TASK_CONCURRENCY, WORKER_SCHEDULE_CONCURRENCY and SERVER_PROBE_CONCURRENCY must be within 1..1000, 1..100 and 1..32 respectively")
	}
	return errors.Join(cfg.runtimeConfigError, role, schema, workers, cfg.ValidateConnectionBudget(0))
}

func (cfg Config) ConnectionBudget() ConnectionBudget {
	b := cfg.DB.Budget
	if b.PeakInstances == 0 {
		b.PeakInstances = max(1, cfg.ReplicaCount)
		if !cfg.HasAPI() || !cfg.HasWorkers() {
			b.PeakInstances++
		}
	}
	if b.Maintenance == 0 {
		b.Maintenance = 2
	}
	if !cfg.HasWorkers() {
		b.Worker = 0
	} else if b.Worker == 0 {
		b.Worker = min(6, int(cfg.DB.MaxConns)/2)
	}
	return b
}

// All roles open at most DB_MAX_CONNS + ACTIVITY_DB_MAX_CONNS, even while
// draining. Count a complete maintenance job independently of the service.
func (cfg Config) ValidateConnectionBudget(serverLimit int64) error {
	b := cfg.ConnectionBudget()
	minInstances := max(1, cfg.ReplicaCount)
	if !cfg.HasAPI() || !cfg.HasWorkers() {
		minInstances++
	}
	if b.PeakInstances < minInstances || b.PeakInstances > 100000 || b.Maintenance < 1 || b.Maintenance > 500 || b.Other < 0 || b.Other > 1000000 || b.Ceiling < 0 {
		return errors.New("invalid DB_PEAK_INSTANCES, DB_MAINTENANCE_MAX_CONNS, DB_OTHER_CONNS or DB_CONNECTION_BUDGET")
	}
	if cfg.HasWorkers() && (b.Worker < 2 || b.Worker > int(cfg.DB.MaxConns)-2) {
		return errors.New("DB_WORKER_MAX_CONNS requires at least two connections each for workers and foreground within DB_MAX_CONNS")
	}
	peak := int64(b.PeakInstances)*(int64(cfg.DB.MaxConns)+int64(cfg.Activity.DBMaxConns)) + int64(b.Maintenance) + int64(b.Other)
	if b.Ceiling > 0 && peak > int64(b.Ceiling) || serverLimit > 0 && peak > serverLimit {
		return fmt.Errorf("peak PostgreSQL connections %d exceed DB_CONNECTION_BUDGET or usable server slots (configured %d, server %d)", peak, b.Ceiling, serverLimit)
	}
	return nil
}
