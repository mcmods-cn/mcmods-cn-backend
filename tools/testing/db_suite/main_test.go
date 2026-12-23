package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestCIRequiresRaceInFullPostgresAndRegisteredServiceBatches(t *testing.T) {
	for _, check := range []struct{ path, expected string }{
		{"../../../.github/workflows/ci.yml", "go run ./tools/testing/db_suite -race"},
		{"../../../.github/workflows/real-services.yml", "go test -mod=readonly -race"},
		{"../../../.github/workflows/real-services.yml", "tools/testing/real_service_cases.py verify"},
	} {
		raw, err := os.ReadFile(check.path)
		if err != nil || !strings.Contains(string(raw), check.expected) {
			t.Errorf("%s requires %q: %v", check.path, check.expected, err)
		}
	}
}

func TestPackageListSeparatesDiagnosticsAndRejectsFailedDiscovery(t *testing.T) {
	for _, scenario := range []string{"success", "failure"} {
		t.Run(scenario, func(t *testing.T) {
			command := exec.Command(os.Args[0], "-test.run=^TestPackageListHelperProcess$", "--", scenario)
			command.Env = append(os.Environ(), "MCMODS_PACKAGE_LIST_HELPER=1")
			packages, err := listPackages(command)
			if scenario == "failure" {
				if err == nil || len(packages) != 0 {
					t.Fatalf("failed discovery returned packages=%v err=%v", packages, err)
				}
				return
			}
			want := []string{"example.test/first", "example.test/second"}
			if err != nil || !reflect.DeepEqual(packages, want) {
				t.Fatalf("package list includes diagnostics or loses packages: got=%v want=%v err=%v", packages, want, err)
			}
		})
	}
}

func TestPackageListHelperProcess(t *testing.T) {
	if os.Getenv("MCMODS_PACKAGE_LIST_HELPER") != "1" {
		return
	}
	fmt.Fprintln(os.Stderr, "go: downloading example.test/dependency v1.0.0")
	fmt.Fprintln(os.Stdout, "example.test/first\nexample.test/second")
	if os.Args[len(os.Args)-1] == "failure" {
		fmt.Fprintln(os.Stderr, "go: package discovery failed")
		os.Exit(1)
	}
	os.Exit(0)
}

func TestDiscoveryKeepsEveryTestAndFuzzSeedWithoutPackageNoise(t *testing.T) {
	got := parseTestNames("TestSchema\r\nTestHTTP\nFuzzCodec\nok\tpackage\t0.01s\n? package [no test files]\nTestInvalid/name\n")
	want := []string{"TestSchema", "TestHTTP", "FuzzCodec"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("names=%v want=%v", got, want)
	}
}

func TestBatchesKeepEveryNameExactlyOnceAndRespectBudget(t *testing.T) {
	input := []string{"TestA", "TestB", "TestC", "TestD", "FuzzE"}
	var actual []string
	for _, batch := range testBatches(input, 2) {
		if len(batch) < 1 || len(batch) > 2 {
			t.Fatalf("batch=%v", batch)
		}
		actual = append(actual, batch...)
	}
	if !reflect.DeepEqual(actual, input) {
		t.Fatalf("batches lost or repeated names: %v", actual)
	}
	if len(testBatches(nil, 2)) != 0 {
		t.Fatal("empty packages must not create a fake batch")
	}
}

func TestDatabaseBatchesRejectMissingMismatchedRemoteAndNonTestTargets(t *testing.T) {
	local := "postgres://postgres@127.0.0.1:5432/mcmods_test?sslmode=disable"
	for _, test := range []struct {
		name, environment, primary, integration string
		valid                                   bool
	}{
		{"owned", "test", local, local, true},
		{"fresh", "test", "postgresql://postgres@localhost/test_phase1_123", "postgresql://postgres@localhost/test_phase1_123", true},
		{"production", "production", local, local, false},
		{"missing", "test", "", "", false},
		{"different", "test", local, local + "&application_name=other", false},
		{"remote", "test", "postgres://postgres@database.example.test/mcmods_test", "postgres://postgres@database.example.test/mcmods_test", false},
		{"shared", "test", "postgres://postgres@127.0.0.1/postgres", "postgres://postgres@127.0.0.1/postgres", false},
		{"wrong protocol", "test", "https://localhost/mcmods_test", "https://localhost/mcmods_test", false},
		{"host override", "test", local + "&host=database.example.invalid", local + "&host=database.example.invalid", false},
		{"database override", "test", local + "&dbname=postgres", local + "&dbname=postgres", false},
		{"conflicting database aliases", "test", local + "&database=mcmods_test&dbname=postgres", local + "&database=mcmods_test&dbname=postgres", false},
		{"port override", "test", local + "&port=6432", local + "&port=6432", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := validateTestEnvironment(test.environment, test.primary, test.integration); (err == nil) != test.valid {
				t.Fatalf("valid=%v error=%v", test.valid, err)
			}
		})
	}
}

func TestBinaryEventsRequireOneStartAndTerminalPerSelection(t *testing.T) {
	for _, tc := range []struct {
		events string
		ok     bool
	}{
		{"run pass", true}, {"run skip", true}, {"run fail", false}, {"", false}, {"run", false}, {"pass", false}, {"run run pass", false}, {"run pass pass", false},
	} {
		var input, log strings.Builder
		for _, a := range strings.Fields(tc.events) {
			fmt.Fprintf(&input, "{\"Test\":\"TestOne\",\"Action\":%q}", a)
		}
		var c counts
		if err := c.consume("pkg", []string{"TestOne"}, strings.NewReader(input.String()), &log); (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.events, err)
		}
		if tc.events == "run skip" && (c.skipped != 1 || c.passed != 0) {
			t.Fatal(c)
		}
	}
}
func TestHistoricalShardsDisjointAndExhaustive(t *testing.T) {
	names := []string{"TestZ", "TestA", "TestB", "FuzzC"}
	for i, want := range [][]string{{"TestB"}, {"TestZ", "TestA", "FuzzC"}} {
		if got := allocate("p", names, i, 2, map[string]float64{"p/TestB": 20}); !reflect.DeepEqual(got, want) {
			t.Fatal(got)
		}
	}
}

func TestOnePackageBinaryListsAndRunsMultipleBatchesInPackageDirectory(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("GOWORK", "off")
	for name, text := range map[string]string{"go.mod": "module example.org/probe\n\ngo 1.24\n", "probe_test.go": `package probe
import ("os"; "testing";"fmt")
func TestMain(m *testing.M){
  path,err:=os.Executable()
  if err!=nil {panic(err)}
  out,err:=os.OpenFile("invocations",os.O_APPEND|os.O_CREATE|os.O_WRONLY,0600)
  if err!=nil {panic(err)}
  fmt.Fprintln(out,path)
  out.Close()
  os.Exit(m.Run())
}
func TestAlpha(t *testing.T){}
func TestBeta(t *testing.T){t.Skip("condition recorded")}
func TestGamma(t *testing.T){}
`} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := runSuite("go", []string{"."}, false, 2, 0, 1, nil); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("invocations")
	if err != nil {
		t.Fatal(err)
	}
	calls := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(calls) != 3 || calls[0] != calls[1] || calls[0] != calls[2] {
		t.Fatalf("discovery and batches used %q", calls)
	}
	if _, err := os.Stat(calls[0]); !os.IsNotExist(err) {
		t.Fatal("test binary was retained")
	}
}
