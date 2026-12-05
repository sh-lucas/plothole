# Plothole

Plothole is a semantic state invariant checker for Go + `sqlc` modules (currently targeting SQLite via `modernc.org/sqlite`). Postgres (and maybe MongoDB) are already targeted for the future.

`plothole` treats the database as global program state and each exported entrypoint as a state transition. You write SQL violation queries (invariants that must return 0 rows), and `plothole` compiles and runs your real Go code via `go test -overlay` against isolated SQLite instances to find:

- **Single-step and multi-step sequence bugs** (`VIOLATED (reachable)`), with a reproducible call trace from an initial state
- **Unreached legal pre-state violations** (`VIOLATED (only from legal pre-states ...)`), checked one step from pairwise-covered small legal states
- **Transition invariant violations**, comparing the post-state against `pre.<table>` captured before the request
- **Concurrency races** (`RACE`), by pausing request `A` at yield points outside transactions, running request `B` to completion, resuming `A`, and filtering out violations reproducible sequentially (`A;B` or `B;A`)

## Example

Suppose you have an `orders` service where **an order can only reach `'shipped'` after a `'confirmed'` payment**. Write that rule as a SQL query that returns offending rows (0 rows means the rule holds):

```sql
-- invariants.sql
-- name: shipped_requires_confirmed_payment
-- An order can only reach 'shipped' with a confirmed payment.
SELECT o.id FROM orders o
WHERE o.status = 'shipped'
  AND NOT EXISTS (
    SELECT 1 FROM payment p
    WHERE p.order_id = o.id AND p.status = 'confirmed'
  );
```

Run `plothole` directly against the Go + `sqlc` module:

```sh
plothole check -C testdata/orders -inv testdata/orders/invariants.sql
```

Output (excerpt):

```text
VIOLATED (reachable)  shipped_requires_confirmed_payment — An order can only reach 'shipped' with a confirmed payment.
  by orders.Service.Ship — 12 of 106 runs broke it (10 from reachable states)
    reach: initial state i0 → orders.Service.Create() → orders.Service.Pay(1) → orders.Service.Refund(1)
    pre:   orders(status=paid×1) orders(status=pending×1) payment(status=refunded order_id=1×1)
    call:  orders.Service.Ship(1)
    ran:   BEGIN → GetOrder → SetOrderStatus → COMMIT → ⟂   (⟂ = first commit where it fails)
    post:  orders(status=pending×1) orders(*status=shipped×1) payment(status=refunded order_id=1×1)   (* = changed)
    rows:  1
    writes before ⟂: SetOrderStatus @ orders/orders.go:88
```

Each handler looks reasonable on its own (`Pay` confirms the payment and marks the order `paid`, `Ship` checks `status == "paid"`), but `Refund` marks the payment `refunded` without updating `orders.status`. Without writing a single test case, `plothole` executes the real Go code and finds the multi-step sequence `Pay(1) → Refund(1) → Ship(1)` that violates the invariant.

This exact runnable example lives in `testdata/orders/` and is verified by `TestOrdersExample` (see also `testdata/toy/` for single-step, sequence, transition, and concurrency-race examples).

## Install

Requires Go 1.27+ (matching `go.mod`).

```sh
go install github.com/sh-lucas/plothole/cmd/plothole@v0.1.0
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

## Tests

```sh
go test -v ./...
```

Common development commands (`build`, `test`, `test-short`, `vet`, `check`) are also available in the root `justfile` (`just --list`).
