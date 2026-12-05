# plothole

Semantic state invariant checker for Go + `sqlc` modules (currently targeting SQLite via `modernc.org/sqlite`).

`plothole` treats the database as global program state and each exported entrypoint as a state transition. You write SQL violation queries (invariants that must return 0 rows), and `plothole` compiles and runs your real Go code via `go test -overlay` against isolated SQLite instances to find:

- **Single-step and multi-step sequence bugs** (`VIOLATED (reachable)`), with a reproducible call trace from an initial state
- **Unreached legal pre-state violations** (`VIOLATED (only from legal pre-states ...)`), checked one step from pairwise-covered small legal states
- **Transition invariant violations**, comparing the post-state against `pre.<table>` captured before the request
- **Concurrency races** (`RACE`), by pausing request `A` at yield points outside transactions, running request `B` to completion, resuming `A`, and filtering out violations reproducible sequentially (`A;B` or `B;A`)

## Install

Requires Go 1.27+ (matching `go.mod`).

```sh
go build -o plothole .
```

## Usage

```sh
# List exported entrypoints that write state and the tables/columns they modify
plothole entries -C /path/to/module

# Find every entrypoint and call site writing a table or table.column
plothole writers -C /path/to/module account.status

# Inspect the generated pre-state space for an invariants file
plothole seeds -C /path/to/module -inv invariants.sql

# Run invariant checks against real module code
plothole check -C /path/to/module -inv invariants.sql -v
```

### Invariants file format

Each invariant is a named SQL violation query that must return **0 rows** when the rule holds. The first column identifies the offending row.

```sql
-- name: balance_matches_ledger
-- The balance is the sum of the account's entries.
SELECT a.id FROM account a
WHERE a.balance <> COALESCE((SELECT SUM(e.amount) FROM entry e WHERE e.account_id = a.id), 0);

-- name: closed_is_final
-- A closed account never changes status again (transition invariant via pre.*).
SELECT a.id FROM account a JOIN pre.account o ON o.id = a.id
WHERE o.status = 'closed' AND a.status <> 'closed';
```

The tables and `CHECK (...)` domain columns referenced by your invariants define the state space enumerated by `plothole`.

### Main `check` flags

| Flag | Default | Description |
|---|---|---|
| `-C DIR` | `.` | Target module directory (must contain `go.mod` and `sqlc.yaml`) |
| `-inv FILE` | *(required)* | Invariants SQL file |
| `-only LIST` | `""` | Comma-separated subset of invariant names to check |
| `-entries REGEXP` | `""` | Filter entrypoints by `pkg.Type.Method` key |
| `-reach N` | `10` | Reachability search depth from initial states (`0` disables) |
| `-reach-states N` | `800` | Max states expanded during reachability search |
| `-no-legal` | `false` | Skip phase 2 (unreached legal pre-states); faster, reachable results only |
| `-race N` | `40` | Reachable states used for interleaving search (`0` disables) |
| `-args N` | `16` | Max argument variants tried per entrypoint |
| `-max-seeds N` | `2000` | Max pre-states kept |
| `-max-runs N` | `400000` | Max runs budget |
| `-workers N` | `NumCPU` | Parallel harness workers |
| `-timeout DUR` | `30m` | Time budget split across phases (`PARTIAL` report when spent) |
| `-keep` / `-work DIR` | `false` / `""` | Keep generated harness/plan directory |
| `-v` | `false` | Verbose progress on stderr |

## Architecture

| File | Responsibility |
|---|---|
| `project.go`, `sqlparse.go`, `schema.go` | Reads `go.mod` and `sqlc.yaml`, parses DML/queries/invariant refs, and introspects SQLite schema (`CHECK`, FKs). |
| `analysis.go` | `go/packages` + SSA analysis mapping generated `sqlc` methods to queries and discovering state-writing entrypoints. |
| `invariants.go` | Parses `-- name:` violation query blocks and docs. |
| `seeds.go` | Generates pre-states in the invariant cone (DFS with `SAVEPOINT`, `CodePrefs`, pairwise coverage). |
| `inputs.go` | Generates typed/format-aware arguments (IDs, named constants, `CHECK` domains, dates, common formats). |
| `codegen.go`, `registry.go.txt` | Generates overlay wrappers, receiver/collaborator wiring (`*sql.DB`, constructors, stubs), and context injection. |
| `harness_runtime.go.txt` | SQL driver wrapper, statement logging, incremental reset, coverage-guided reachability BFS, and interleaving runner. |
| `check.go`, `report.go` | Builds/runs the `go test -overlay` harness and renders the JSONL results into a human-readable report. |
| `testdata/toy` | Self-contained Go + `sqlc` module with four planted bugs (one-step, sequence, race, transition). |

## Tests

```sh
go test -v ./...
```
