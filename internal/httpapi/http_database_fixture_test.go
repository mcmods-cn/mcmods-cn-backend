package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mcmods-cn-backend/internal/testsupport"
)

func TestHTTPDatabaseFixtureRequiresExplicitOptIn(t *testing.T) {
	if os.Getenv("HTTP_FIXTURE_CHILD") == "1" {
		if httpTestDatabase.target != "" || os.Getenv("MCMODS_TEST_DATABASE_URL") != "" {
			t.Fatal("fixture implicitly enabled")
		}
		newTEST018IsolatedDatabase(t, t.Context())
		t.Fatal("unexpected connection")
	}
	l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	record := filepath.Join(t.TempDir(), "state.json")
	addr := "postgres://postgres@" + l.Addr().String() + "/fixture?sslmode=disable"
	env := map[string]string{"APP_ENV": "test", "MCMODS_SKIP_DOTENV": "true", "MCMODS_TEST_OWNER": strings.Repeat("a", 32), "MCMODS_TEST_PROVISIONER": "native", "MCMODS_TEST_POSTGRES_PID": fmt.Sprint(os.Getpid()), "DATABASE_URL": addr, "MCMODS_TEST_DATABASE_URL": addr, "MCMODS_TEST_TARGET_FILE": record}
	data, _ := json.Marshal(env)
	if err = os.WriteFile(record, data, 0600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"ordinary", "registeredURL", "unregistered"} {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHTTPDatabaseFixtureRequiresExplicitOptIn$", "-test.v")
		cmd.Env = []string{"HTTP_FIXTURE_CHILD=1"}
		for _, entry := range os.Environ() {
			k, _, _ := strings.Cut(entry, "=")
			if _, ok := env[k]; ok || strings.HasPrefix(k, "MCMODS_") || strings.HasPrefix(k, "PG") || strings.HasSuffix(k, "_ENABLED") {
				continue
			}
			cmd.Env = append(cmd.Env, entry)
		}
		if mode == "registeredURL" {
			for k, v := range env {
				cmd.Env = append(cmd.Env, k+"="+v)
			}
		}
		if mode == "unregistered" {
			cmd.Env = append(cmd.Env, "MCMODS_RUN_DB_INTEGRATION=1", "DATABASE_URL="+addr)
		}
		out, err := cmd.CombinedOutput()
		cancel()
		if mode == "unregistered" {
			if err == nil || !strings.Contains(string(out), "private provisioner record required") {
				t.Fatalf("guard: %s %v", out, err)
			}
		} else if err != nil || !strings.Contains(string(out), "HTTP database fixture requires") {
			t.Fatalf("%s: %s %v", mode, out, err)
		}
	}
	if err = l.SetDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if c, err := l.Accept(); err == nil {
		c.Close()
		t.Fatal("unexpected database dial")
	} else if e, ok := err.(net.Error); !ok || !e.Timeout() {
		t.Fatal(err)
	}
}

func TestW13CloneIsolation(t *testing.T) {
	ctx := t.Context()
	a := newTEST018IsolatedDatabase(t, ctx)
	if _, err := a.Exec(ctx, "create table clone_private(id int)"); err != nil {
		t.Fatal(err)
	}
	b := newTEST018IsolatedDatabase(t, ctx)
	var isolated bool
	if err := b.QueryRow(ctx, "select to_regclass('clone_private') is null").Scan(&isolated); err != nil || !isolated {
		t.Fatal("database leakage", err)
	}
	bad := httpTestDatabase.identity
	bad.Marker = bad.Marker[:len(bad.Marker)-2] + "ab"
	if bad.Marker == httpTestDatabase.identity.Marker {
		bad.Marker = bad.Marker[:len(bad.Marker)-2] + "ba"
	}
	if _, err := testsupport.CloneOwnedDatabase(ctx, httpTestDatabase.admin, test018DatabaseScope, bad); err == nil {
		t.Fatal("forged template accepted")
	}
}
