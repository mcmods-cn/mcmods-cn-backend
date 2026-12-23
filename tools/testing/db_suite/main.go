// db_suite runs every discovered Go test/fuzz seed in bounded serial batches.
// This avoids a single package alarm accumulating every large DB fixture's
// setup time. It does not change a test's own context or query-plan budgets.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/tools/testing/postgrestarget"
)

var testNamePattern = regexp.MustCompile(`^(Test|Fuzz)[\pL\pN_]*$`)

func main() {
	batchSize := flag.Int("batch-size", 30, "maximum top-level tests per serial invocation")
	race := flag.Bool("race", false, "enable the race detector for every batch")
	shards := flag.Int("shards", 1, "number of independently provisioned database jobs")
	shard := flag.Int("shard", 0, "zero-based job number")
	history := flag.String("history", "", "JSON map of package/test to elapsed seconds from a previous run")
	flag.Parse()
	if *shards < 1 || *shards > 64 || *shard < 0 || *shard >= *shards {
		fatal(errors.New("invalid shard index or count"))
	}
	if *batchSize < 1 || *batchSize > 100 {
		fatal(errors.New("batch-size must be between 1 and 100"))
	}
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
		fatal(errors.New("MCMODS_RUN_DB_INTEGRATION=1 is required; configure an owned development/test PostgreSQL database first"))
	}
	if err := validateTestEnvironment(os.Getenv("APP_ENV"), os.Getenv("DATABASE_URL"), os.Getenv("MCMODS_TEST_DATABASE_URL")); err != nil {
		fatal(err)
	}
	goBinary := os.Getenv("MCMODS_GO_BINARY")
	if goBinary == "" {
		goBinary = "go"
	}
	packages := flag.Args()
	if len(packages) == 0 {
		packages = []string{"./..."}
	}
	if config.RunIntegrationTests(targetCheck{}) != 0 {
		fatal(errors.New("unverified service identity"))
	}
	weights := map[string]float64{}
	if *history != "" {
		raw, err := os.ReadFile(*history)
		if err != nil {
			fatal(err)
		}
		if err = json.Unmarshal(raw, &weights); err != nil {
			fatal(err)
		}
	}
	if err := runSuite(goBinary, packages, *race, *batchSize, *shard, *shards, weights); err != nil {
		fatal(err)
	}
}

type targetCheck struct{}

func (targetCheck) Run() int { return 0 }

func runSuite(goBinary string, packages []string, race bool, size, shard, shards int, weights map[string]float64) error {
	root, err := os.MkdirTemp("", "db-suite-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	flags := []string{"-mod=readonly"}
	if race {
		flags = append(flags, "-race")
	}
	args := append([]string{"list"}, flags...)
	args = append(args, "-f", "{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}}{{end}}")
	pkgs, err := listPackages(exec.Command(goBinary, append(args, packages...)...))
	if err != nil {
		return err
	}
	var totals counts
	for i, pkg := range pkgs {
		lookup := append([]string{"list"}, flags...)
		dir, err := exec.Command(goBinary, append(lookup, "-f", "{{.Dir}}", pkg)...).Output()
		if err != nil {
			return fmt.Errorf("package directory %s: %w", pkg, err)
		}
		cwd := strings.TrimSpace(string(dir))
		binary := filepath.Join(root, fmt.Sprintf("%d.test.exe", i))
		build := append([]string{"test", "-c", "-o", binary}, flags...)
		cmd := exec.Command(goBinary, append(build, pkg)...)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err = cmd.Run(); err != nil {
			return fmt.Errorf("compile %s: %w", pkg, err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		cmd = exec.CommandContext(ctx, binary, "-test.list=^(Test|Fuzz)")
		cmd.Dir, cmd.Stderr = cwd, os.Stderr
		output, err := cmd.Output()
		cancel()
		if err != nil {
			return fmt.Errorf("discover %s: %w", pkg, err)
		}
		names := parseTestNames(string(output))
		totals.discovered += len(names)
		selected := allocate(pkg, names, shard, shards, weights)
		for _, group := range testBatches(selected, size) {
			totals.batches++
			totals.selected += len(group)
			pattern := "^(" + strings.Join(group, "|") + ")$"
			fmt.Printf("DB_SUITE batch=%d package=%s selection=%s\n", totals.batches, pkg, strings.Join(group, ","))
			cmd = exec.Command(goBinary, "tool", "test2json", "-t", "-p", pkg, binary,
				"-test.v=test2json", "-test.parallel=1", "-test.timeout=10m", "-test.count=1", "-test.run="+pattern)
			cmd.Dir, cmd.Stderr = cwd, os.Stderr
			events, err := cmd.StdoutPipe()
			if err != nil {
				return err
			}
			if err = cmd.Start(); err != nil {
				return err
			}
			problem := totals.consume(pkg, group, events, os.Stdout)
			if problem != nil {
				_, _ = io.Copy(io.Discard, events)
			}
			if err = cmd.Wait(); err != nil || problem != nil {
				totals.failedBatches++
				fmt.Fprintf(os.Stderr, "DB_SUITE failed=%v events=%v rerun: go test %s -count=1 -parallel=1 -timeout=10m -run '%s' %s\n", err, problem, strings.Join(flags, " "), pattern, pkg)
			}
		}
		if err = os.Remove(binary); err != nil {
			return err
		}
	}
	fmt.Printf("DB_SUITE discovered=%d selected=%d started=%d passed=%d skipped=%d failed=%d batches=%d failed_batches=%d\n",
		totals.discovered, totals.selected, totals.started, totals.passed, totals.skipped, totals.failed, totals.batches, totals.failedBatches)
	if totals.selected == 0 || totals.started != totals.selected || totals.failedBatches > 0 {
		return errors.New("empty, incomplete or failed suite")
	}
	return nil
}

// Every shard derives the same partition. Unknown names cost one second.
// Preserve Go discovery order within each independent database.
func allocate(pkg string, names []string, shard, n int, weights map[string]float64) []string {
	order := append([]string{}, names...)
	weight := func(name string) float64 {
		if w := weights[pkg+"/"+name]; w > 0 {
			return w
		}
		return 1
	}
	sort.SliceStable(order, func(i, j int) bool { return weight(order[i]) > weight(order[j]) })
	costs := make([]float64, n)
	assigned := map[string]int{}
	for _, name := range order {
		least := 0
		for i, c := range costs {
			if c < costs[least] {
				least = i
			}
		}
		costs[least] += weight(name)
		assigned[name] = least
	}
	var result []string
	for _, name := range names {
		if assigned[name] == shard {
			result = append(result, name)
		}
	}
	return result
}

type counts struct{ discovered, selected, started, passed, skipped, failed, batches, failedBatches int }

func (c *counts) consume(pkg string, group []string, input io.Reader, output io.Writer) error {
	states := map[string]string{}
	for _, name := range group {
		states[name] = "missing"
	}
	decoder := json.NewDecoder(input)
	var defects []string
	for {
		var event struct {
			Test, Action, Output string
			Elapsed              float64
		}
		err := decoder.Decode(&event)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			defects = append(defects, err.Error())
			break
		}
		fmt.Fprint(output, event.Output)
		if event.Test == "" || strings.Contains(event.Test, "/") {
			continue
		}
		prev, ok := states[event.Test]
		switch event.Action {
		case "run":
			if !ok || prev != "missing" {
				defects = append(defects, "unexpected run "+event.Test)
				continue
			}
			c.started++
		case "skip", "pass", "fail":
			if prev != "run" {
				defects = append(defects, "invalid terminal "+event.Test)
				continue
			}
			switch event.Action {
			case "pass":
				c.passed++
			case "skip":
				c.skipped++
			case "fail":
				c.failed++
				defects = append(defects, event.Test+" failed")
			}
			fmt.Fprintf(output, "DB_SUITE result=%s test=%s/%s seconds=%g\n", event.Action, pkg, event.Test, event.Elapsed)
		default:
			continue
		}
		states[event.Test] = event.Action
	}
	for _, name := range group {
		if state := states[name]; state == "run" || state == "missing" {
			defects = append(defects, name+" incomplete ("+state+")")
		}
	}
	if len(defects) > 0 {
		return errors.New(strings.Join(defects, ", "))
	}
	return nil
}

func listPackages(command *exec.Cmd) ([]string, error) {
	// Go writes module download and other diagnostics to stderr. Only stdout
	// contains package paths; keep diagnostics visible without parsing them.
	command.Stderr = os.Stderr
	output, err := command.Output()
	if err != nil {
		return nil, fmt.Errorf("list packages: %w\n%s", err, output)
	}
	return strings.Fields(string(output)), nil
}

func parseTestNames(output string) []string {
	var names []string
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if testNamePattern.MatchString(line) {
			names = append(names, line)
		}
	}
	return names
}

func testBatches(names []string, size int) [][]string {
	var batches [][]string
	for start := 0; start < len(names); start += size {
		end := min(start+size, len(names))
		batches = append(batches, names[start:end])
	}
	return batches
}

func fatal(err error) { fmt.Fprintln(os.Stderr, err); os.Exit(1) }

// Both legacy and opt-in fixtures must resolve to the same owned loopback test
// database. This runner never initializes or deletes databases itself.
func validateTestEnvironment(environment, databaseURL, integrationURL string) error {
	if environment != "test" || databaseURL == "" || databaseURL != integrationURL {
		return errors.New("APP_ENV=test and identical nonempty DATABASE_URL/MCMODS_TEST_DATABASE_URL are required")
	}
	parsed, err := url.Parse(databaseURL)
	if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") {
		return errors.New("expected a PostgreSQL test URL")
	}
	query, err := url.ParseQuery(parsed.RawQuery)
	if err != nil {
		return errors.New("invalid PostgreSQL URL options")
	}
	for _, option := range []string{"host", "port", "database", "dbname"} {
		if query.Has(option) {
			return errors.New("PostgreSQL host, port and database must be stated in the URL authority and path")
		}
	}
	name := strings.TrimPrefix(parsed.Path, "/")
	if !regexp.MustCompile(`^(test_[a-z0-9_]+|[a-z0-9_]+_test)$`).MatchString(name) {
		return errors.New("database name must start with test_ or end with _test")
	}
	effective, err := postgrestarget.ParseSingleLoopback(databaseURL)
	if err != nil {
		return err
	}
	if effective.ConnConfig.Host != parsed.Hostname() || effective.ConnConfig.Database != name {
		return errors.New("effective PostgreSQL target differs from the declared test URL")
	}
	return nil
}
