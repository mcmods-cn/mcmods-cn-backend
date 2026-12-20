package config

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const stateVariable = "MCMODS_TEST_TARGET_FILE"
const ownerVariable = "MCMODS_TEST_OWNER"

// RunIntegrationTests checks the registered local services before a package opens connections.
func RunIntegrationTests(m interface{ Run() int }) int {
	if err := validateIntegrationTargets(os.Getenv); err != nil {
		fmt.Fprintln(os.Stderr, "integration test target:", err)
		return 2
	}
	return m.Run()
}

func validateIntegrationTargets(get func(string) string) error {
	db := get("DATABASE_URL") != "" || get("MCMODS_RUN_DB_INTEGRATION") == "1" || get("MCMODS_RUN_ACTIVITY_LOAD") == "1" || get("MCMODS_TEST_DATABASE_URL") != ""
	redis := get("MCMODS_RUN_REDIS_INTEGRATION") == "1" || get("MCMODS_TEST_REDIS_BINARY") != ""
	nats := get("MCMODS_RUN_NATS_INTEGRATION") == "1" || get("MCMODS_TEST_NATS_URL") != ""
	search := get("MCMODS_RUN_TYPESENSE_INTEGRATION") == "1" || get("MCMODS_TEST_TYPESENSE_URL") != ""
	if !db && !redis && !nats && !search && !strings.EqualFold(get("REDIS_ENABLED"), "true") && !strings.EqualFold(get("NATS_ENABLED"), "true") && !strings.EqualFold(get("TYPESENSE_ENABLED"), "true") {
		return nil
	}
	path := get(stateVariable)
	info, err := os.Lstat(path)
	if err != nil || !filepath.IsAbs(path) || !info.Mode().IsRegular() || info.Size() > 64<<10 || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return errors.New("private provisioner record required")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var registered map[string]string
	if err = json.Unmarshal(raw, &registered); err != nil {
		return errors.New("invalid provisioner record")
	}
	owner, err := hex.DecodeString(get(ownerVariable))
	if err != nil || len(owner) != 16 || registered[ownerVariable] != get(ownerVariable) || get("APP_ENV") != "test" || get("MCMODS_SKIP_DOTENV") != "true" {
		return errors.New("test environment owner mismatch")
	}
	match := func(keys ...string) bool {
		for _, key := range keys {
			if registered[key] != get(key) {
				return false
			}
		}
		return true
	}
	localURL := func(raw, scheme string) bool {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != scheme || u.Port() == "" || u.Fragment != "" || u.Hostname() != "127.0.0.1" {
			return false
		}
		if scheme == "postgres" {
			return u.User != nil && u.User.Username() != "" && len(u.Path) > 1 && u.RawQuery == "sslmode=disable"
		}
		return u.User == nil && u.Path == "" && u.RawQuery == ""
	}
	if db {
		if !match("DATABASE_URL") || !localURL(get("DATABASE_URL"), "postgres") ||
			(get("MCMODS_TEST_DATABASE_URL") != "" || get("MCMODS_RUN_DB_INTEGRATION") == "1" || get("MCMODS_RUN_ACTIVITY_LOAD") == "1") &&
				(!match("MCMODS_TEST_DATABASE_URL") || get("DATABASE_URL") != get("MCMODS_TEST_DATABASE_URL")) {
			return errors.New("PostgreSQL target mismatch")
		}
		for _, key := range []string{"PGHOST", "PGHOSTADDR", "PGPORT", "PGUSER", "PGPASSWORD", "PGDATABASE", "PGSERVICE", "PGSERVICEFILE", "PGOPTIONS", "PGPASSFILE"} {
			if get(key) != "" {
				return errors.New("unexpected PostgreSQL connection override")
			}
		}
	}
	if redis || strings.EqualFold(get("REDIS_ENABLED"), "true") {
		// The provisioner owns one endpoint. Sentinel/cluster tests spawn
		// their own private processes and never consume discovery from env.
		if mode := get("REDIS_MODE"); (mode != "" && !strings.EqualFold(mode, "standalone")) || get("REDIS_ADDRS") != "" {
			return errors.New("unregistered Redis topology")
		}
		host, port, err := net.SplitHostPort(get("REDIS_ADDR"))
		if err != nil || host != "127.0.0.1" || port == "" || !match("REDIS_ADDR", "REDIS_PASSWORD", "REDIS_USERNAME", "REDIS_DB", "REDIS_NAMESPACE", "MCMODS_TEST_REDIS_BINARY") {
			return errors.New("Redis target mismatch")
		}
	}
	if nats || strings.EqualFold(get("NATS_ENABLED"), "true") {
		if !localURL(get("NATS_URL"), "nats") || !match("NATS_URL", "NATS_TOKEN", "NATS_USERNAME", "NATS_PASSWORD", "MCMODS_TEST_NATS_URL") || nats && get("MCMODS_TEST_NATS_URL") != get("NATS_URL") {
			return errors.New("NATS target mismatch")
		}
	}
	if search || strings.EqualFold(get("TYPESENSE_ENABLED"), "true") {
		if !localURL(get("MCMODS_TEST_TYPESENSE_URL"), "http") || !match("MCMODS_TEST_TYPESENSE_URL", "MCMODS_TEST_TYPESENSE_API_KEY", "MCMODS_TEST_TYPESENSE_BINARY", "TYPESENSE_URL", "TYPESENSE_API_KEY") || get("MCMODS_TEST_TYPESENSE_API_KEY") == "" {
			return errors.New("Typesense target mismatch")
		}
		if strings.EqualFold(get("TYPESENSE_ENABLED"), "true") && (get("TYPESENSE_URL") != get("MCMODS_TEST_TYPESENSE_URL") || get("TYPESENSE_API_KEY") != get("MCMODS_TEST_TYPESENSE_API_KEY")) {
			return errors.New("Typesense application target mismatch")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	switch registered["MCMODS_TEST_PROVISIONER"] {
	case "docker":
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		for {
			tool := filepath.Join(cwd, "tools", "testing", "isolated_environment.py")
			if _, err := os.Stat(tool); err == nil {
				if err = exec.CommandContext(ctx, "python3", "-B", tool, "--state", filepath.Dir(path), "verify").Run(); err != nil {
					return fmt.Errorf("container ownership verification failed: %w", err)
				}
				break
			}
			parent := filepath.Dir(cwd)
			if parent == cwd {
				return errors.New("test provisioner unavailable")
			}
			cwd = parent
		}
	case "github-actions":
		id := registered["MCMODS_TEST_POSTGRES_CONTAINER"]
		if len(id) != 64 {
			return errors.New("missing CI container identity")
		}
		out, err := exec.CommandContext(ctx, "docker", "port", id, "5432/tcp").Output()
		if err != nil {
			return errors.New("CI database container unavailable")
		}
		u, _ := url.Parse(get("DATABASE_URL"))
		if u == nil || strings.TrimSpace(string(out)) != u.Host {
			return errors.New("CI database port changed")
		}
	case "native":
		for service, enabled := range map[string]bool{"POSTGRES": db, "REDIS": redis || strings.EqualFold(get("REDIS_ENABLED"), "true"), "NATS": nats || strings.EqualFold(get("NATS_ENABLED"), "true"), "TYPESENSE": search || strings.EqualFold(get("TYPESENSE_ENABLED"), "true")} {
			if !enabled {
				continue
			}
			endpoint := get("REDIS_ADDR")
			if service != "REDIS" {
				key := map[string]string{"POSTGRES": "DATABASE_URL", "NATS": "NATS_URL", "TYPESENSE": "MCMODS_TEST_TYPESENSE_URL"}[service]
				u, err := url.Parse(get(key))
				if err != nil || u.Host == "" {
					return errors.New("invalid registered service endpoint")
				}
				endpoint = u.Host
			}
			if !nativeTestListenerOwned(ctx, registered["MCMODS_TEST_"+service+"_PID"], endpoint) {
				return fmt.Errorf("registered %s process does not own its listener", service)
			}
		}
	default:
		return errors.New("unregistered integration test provisioner")
	}
	return nil
}

// Verify the listening process through the OS before dialing a native service.
func nativeTestListenerOwned(ctx context.Context, process, endpoint string) bool {
	pid, err := strconv.Atoi(process)
	if err != nil || pid <= 0 || strconv.Itoa(pid) != process {
		return false
	}
	switch runtime.GOOS {
	case "windows":
		out, err := exec.CommandContext(ctx, "netstat", "-ano", "-p", "tcp").Output()
		if err != nil {
			return false
		}
		for _, line := range strings.Split(string(out), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 5 && fields[1] == endpoint && fields[2] == "0.0.0.0:0" && fields[4] == process {
				return true
			}
		}
	case "linux":
		_, portText, err := net.SplitHostPort(endpoint)
		if err != nil {
			return false
		}
		port, err := strconv.ParseUint(portText, 10, 16)
		if err != nil {
			return false
		}
		entries, err := os.ReadDir(filepath.Join("/proc", process, "fd"))
		if err != nil {
			return false
		}
		sockets := map[string]bool{}
		for _, fd := range entries {
			value, err := os.Readlink(filepath.Join("/proc", process, "fd", fd.Name()))
			if err == nil && strings.HasPrefix(value, "socket:[") {
				sockets[value] = true
			}
		}
		raw, err := os.ReadFile(filepath.Join("/proc", process, "net", "tcp"))
		if err != nil {
			return false
		}
		address := fmt.Sprintf("0100007F:%04X", port)
		for _, line := range strings.Split(string(raw), "\n") {
			fields := strings.Fields(line)
			if len(fields) > 9 && fields[1] == address && fields[3] == "0A" && sockets["socket:["+fields[9]+"]"] {
				return true
			}
		}
	default:
		out, err := exec.CommandContext(ctx, "lsof", "-nP", "-a", "-p", process, "-i4TCP", "-sTCP:LISTEN", "-Fn").Output()
		if err == nil {
			for _, line := range strings.Split(string(out), "\n") {
				if line == "n"+endpoint {
					return true
				}
			}
		}
	}
	return false
}
