# Serial PostgreSQL regression batches

The ordinary `go test ./... -count=1` gate remains required. Explicit database
integration is a second gate: discover every top-level Test and Fuzz seed in
`go list ./...`, invoke each name exactly once, and fail if any batch fails.
The runner prints Go skip reasons. It tracks discovery, selection, actual starts,
passes, skips, failures and failed batches separately. Missing, repeated or
unterminated tests fail the batch and print the exact rerun command. Required external/live fixtures must be validated separately.
When opting into [real Typesense tests](../../../docs/typesense-search.md), provide both the dedicated loopback service credentials and the absolute server executable path. The creator cursor test starts its own process. The Redis restart tests also take a separate `MCMODS_TEST_REDIS_BINARY` executable.
Package discovery parses only `go list` stdout. Module-download diagnostics
remain visible on stderr and cannot become test package names; a failed
`go list` stops the runner instead of using a partial list.

Use an owned loopback test database. Initialize a new empty PostgreSQL 18.6
database with `go run ./cmd/db-initialize` using the same configuration as the
API. This installs generation 180 (upgrade from 172, 173, 174, 175, 176, 177, 178, 179). The CI profile uses the installed schema
and fixtures create the accounts they need. Set the following variables for
the owned database.

```text
APP_ENV=test
DATABASE_URL=postgres://postgres@127.0.0.1:5432/mcmods_test?sslmode=disable
MCMODS_TEST_DATABASE_URL=<exactly the same URL>
MCMODS_RUN_DB_INTEGRATION=1
MCMODS_RUN_ACTIVITY_LOAD=1
```

Use a single loopback endpoint with the host and any custom port in the URL authority,
and the database in its path. Query options can set TLS and other connection behavior.

```sh
go run ./tools/testing/db_suite
go run ./tools/testing/db_suite -race
```

The runner verifies the provisioner and database identity before discovery.
Use the [owned test environment](../../../docs/testing-isolated-environment.md) to supply the
target file and owner token. Each package is compiled once with `go test -c`,
including `-race` when requested. The same binary lists tests and runs serial
batches from its package directory under `go tool test2json`. Every batch uses
`-test.count=1 -test.parallel=1 -test.timeout=10m`. The default batch size is
30 names and the accepted range is 1 through 100. Fixture timeouts still apply.

The four CI jobs each provision a separate PostgreSQL service. Run all indices
from 0 through 3 with `-batch-size 5 -shards 4 -shard INDEX -history tools/testing/db_suite/history.json`.
CI uses smaller batches because the ten-minute limit covers all tests and
subtests in a single invocation, including the full HTTP integration matrices.
Pin the same revision and history in all jobs. For each package the longest
observed tests are assigned first to the lightest partition. Unseen tests cost
one second. Keep all four logs and refresh weights from successful top-level
`DB_SUITE result=pass` durations using `python3 tools/testing/db_suite/history.py job*.log`.
Run with one shard when sharing a single owned service.

`MCMODS_GO_BINARY` can select an explicit installed Go executable.

Keep the source commit, PostgreSQL version, generation, complete batch output
and exit status with each run. The current validation records the top-level and
subtest results from the same run. [Current gate results](../../../docs/governance.md#当前版本与验收) · [GitHub Actions configuration](../../../.github/workflows/ci.yml)
