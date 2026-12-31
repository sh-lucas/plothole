# Plothole

Plothole is a semantic state invariant checker for Go + `sqlc` modules, supporting **SQLite** (`modernc.org/sqlite`) and **PostgreSQL** (`github.com/jackc/pgx/v5`).

`plothole` treats the database as global program state and each exported entrypoint as a state transition. You write SQL violation queries (invariants that must return 0 rows), and `plothole` compiles and runs your real Go code via `go test -overlay` against isolated database instances to find:

- **Single-step and multi-step sequence bugs** (`VIOLATED (reachable)`), with a reproducible call trace from an initial state
- **Unreached legal pre-state violations** (`VIOLATED (only from legal pre-states ...)`), checked one step from pairwise-covered small legal states
- **Transition invariant violations**, comparing the post-state against `pre.<table>` captured before the request
- **Concurrency races** (`RACE`), by pausing request `A` at yield points (including intra-transaction yield points on PostgreSQL with lock-wait detection via `pg_blocking_pids`), running request `B`, resuming `A`, and filtering out violations reproducible sequentially (`A;B` or `B;A`)
- **Opt-in idempotency bugs** (`NON-IDEMPOTENT`), by re-executing configured entrypoints with the exact concrete arguments on their resulting state
- **Time-dependent bugs** via a thread-safe controlled clock (`plothole.AdvanceClock(+step)`)

Plothole works where state changes are decided: it calls service methods and handlers in-process, with the database as the state. Handlers run without the middleware chain around them (the caller is placed in the context instead, see *Context Values*), so it is not an API fuzzer: the invariants are about what the code writes, whichever request led there.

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

Run `plothole` using its `plothole.yaml` config:

```sh
plothole check -c testdata/orders/plothole.yaml
```

Output (excerpt):

```text
VIOLATED (reachable)  shipped_requires_confirmed_payment — An order can only reach 'shipped' with a confirmed payment.
  by orders.Service.Ship — 19 of 137 runs broke it (15 from reachable states)
    reach: initial state i0 → orders.Service.Pay(1) → orders.Service.Refund(1)
    pre:   orders(status=paid×1) payment(status=refunded order_id=1×1)
    call:  orders.Service.Ship(1) @ orders/orders.go:79
    ran:   BEGIN → GetOrder → SetOrderStatus → COMMIT → ⟂   (⟂ = first commit where it fails)
    post:  orders(*status=shipped×1) payment(status=refunded order_id=1×1)   (* = changed)
    rows:  1
    writes before ⟂: SetOrderStatus @ orders/orders.go:88

STARTING STATES of the findings above
  i0:
    INSERT INTO "orders" ("id","status") VALUES (1,'pending')
```

Each handler looks reasonable on its own (`Pay` confirms the payment and marks the order `paid`, `Ship` checks `status == "paid"`), but `Refund` marks the payment `refunded` without updating `orders.status`. Without writing a single test case, `plothole` executes the real Go code and finds the multi-step sequence `Pay(1) → Refund(1) → Ship(1)` that violates the invariant.

Runnable fixtures in `testdata/` cover each feature set:
- `testdata/orders/` — multi-step sequence bug (`TestOrdersExample`)
- `testdata/toy/` — single-step, sequence, transition (`pre.*`), and SQLite concurrency-race examples (`TestToy`)
- `testdata/uuid_items/` — UUID PKs, composite PK child tables, `seeds.column_values`, `state.numeric_buckets`, and `//go:build plothole` wiring hooks (`TestUUIDItems`)
- `testdata/pg_bank/` — PostgreSQL `pgx/v5`, ENUMs/UUIDs/BIGSERIAL, `pre.*` transitions, and intra-transaction races vs `SELECT ... FOR UPDATE` (`TestPGBank`)
- `testdata/pg_patterns/` — PostgreSQL `emit_interface: true` (`db.Querier`), regex `CHECK` constraints, OCC versioning races, `pre.*` conditional resets & append-only checks, Postgres clock, and Postgres idempotency (`TestPGPatterns`)
- `testdata/pg_concurrency/` — PostgreSQL write skew (`READ COMMITTED` vs `SERIALIZABLE`), job queue `FOR UPDATE SKIP LOCKED`, and multi-entity transfers (`TestPGConcurrency`)
- `testdata/clock_idem/` — controlled clock (`AdvanceClock`) and opt-in idempotency checking (`TestClockAndIdempotency`)
- `testdata/workflow_scale/` — multi-step `STRICT` SQLite workflow, package-level cron function with advancing `time.Time`, `AFTER DELETE` trigger / `ON DELETE CASCADE`, and `editado_em` idempotency (`TestWorkflowScale`)
- `testdata/marketplace/` — deep-search fixture: listing → offer → escrow state machine whose bugs need 7–13 step sequences, plus a TOCTOU race (`TestMarketplace`; the 12+ step paths run in the `deep` CI workflow)
- `testdata/pg_billing/` — PostgreSQL deep-search fixture: subscription periods driven by the controlled clock and a missing row lock (`TestPGBilling`)
- `testdata/dispatch/` — a domain core plus handlers that read the caller from the context: one bug needs correlated ids (the last offer's id, job and worker together), the other a worker caller on a staff-only path (`TestDispatch`)
- `testdata/http_api/` — native Go 1.22+ `net/http` `ServeMux` handlers (including unexported methods, `r.PathValue`, anonymous JSON body structs via local decode helpers, and `PlotholeRequest`) (`TestHTTPAPI`)

## Install

Requires Go 1.27+ (matching `go.mod`).

```sh
go install github.com/sh-lucas/plothole/cmd/plothole@latest
```

## GitHub Action

Runs `plothole check` on your module, writes the findings to the job summary and fails the job as `policy.fail_on` says:

```yaml
jobs:
  plothole:
    runs-on: ubuntu-latest
    services: # PostgreSQL modules only
      postgres:
        image: postgres:17-alpine
        env: { POSTGRES_PASSWORD: plothole }
        ports: ["5432:5432"]
        options: --health-cmd "pg_isready -U postgres" --health-interval 5s --health-retries 10
    env:
      PLOTHOLE_PG_DSN: postgres://postgres:plothole@localhost:5432/postgres?sslmode=disable
    steps:
      - uses: actions/checkout@v4
      - uses: actions/setup-go@v5
        with: { go-version-file: go.mod }
      - uses: sh-lucas/plothole@main # or a commit
        with:
          config: plothole.yaml # default
          args: -timeout 5m     # optional flags of check
```

The action builds plothole with your module's Go version, or downloads the one plothole needs if yours is older. There is no Docker image: plothole compiles your code, so an image would have to carry the Go toolchain and reach your module cache and private modules.

## Quickstart & CLI

Initialize a starter `plothole.yaml` (and `invariants.sql` stub if missing) in a Go + `sqlc` module:

```sh
plothole init -C /path/to/module
```

All commands read `./plothole.yaml` (or `./plothole.yml`) by default, or accept `-c FILE`:

```sh
# List exported entrypoints that write state and the tables/columns they modify
plothole entries -c plothole.yaml

# Find every entrypoint and call site writing a table or table.column
plothole writers -c plothole.yaml account.status

# Inspect the generated pre-state space for the configured invariants
plothole seeds -c plothole.yaml

# See which generated arguments each entrypoint accepts, and what it answers to the rest
plothole args -c plothole.yaml

# Switch off each rule of the code in turn and list the ones no invariant would miss
plothole guards -c plothole.yaml

# Run invariant, race, failure, idempotency, and clock checks against real module code
plothole check -c plothole.yaml -v

# Emit machine-readable JSON report (for CI), or a Markdown summary
plothole check -c plothole.yaml -format json
plothole check -c plothole.yaml -format markdown
```

### Exit Codes

| Code | Meaning |
|---|---|
| `0` | Ok — no findings matching `policy.fail_on` and no infrastructure errors |
| `1` | Policy failure — violation, race, non-idempotent entrypoint, or partial run matching `policy.fail_on` |
| `2` | Usage, config validation, harness build, or harness/seed infrastructure error, or an invariant whose query failed (`NOT CHECKED`) |

### `check` Override Flags

| Flag | Description |
|---|---|
| `-c FILE` | Path to `plothole.yaml` (default: `./plothole.yaml` or `./plothole.yml`) |
| `-entries RE` | Regexp of entrypoints to include (overrides `entries.include`) |
| `-only LIST` | Comma-separated subset of invariant names to check and report (the explored state space still comes from every invariant) |
| `-format FMT` | Output format override: `text`, `json` or `markdown` |
| `-reach N` | Reachability search depth from initial states (`0` disables) |
| `-reach-states N` | Max states expanded during reachability search |
| `-max-runs N` | Max runs budget |
| `-workers N` | Parallel harness workers (`0` = `NumCPU`, capped by `postgres.max_workers` on Postgres) |
| `-timeout DUR` | Time budget split across phases (`PARTIAL` report when spent) |
| `-keep` / `-work DIR` | Keep generated harness/plan directory or write artifacts to `DIR` |
| `-v` | Verbose progress on stderr |

## Configuration (`plothole.yaml`)

Unknown YAML fields are strictly rejected. Full configuration schema:

```yaml
version: 1
module: .
engine: auto # auto | sqlite | postgres (auto inspects sqlc.yaml)
invariants: invariants.sql
hooks: "" # directory of wiring hooks kept apart from the code, e.g. ../hooks or _hooks

postgres:
  dsn_env: PLOTHOLE_PG_DSN # env var name only (plain-text DSNs are disallowed)
  max_workers: 4
  intra_tx_races: true     # yield inside transactions + detect row locks via pg_blocking_pids
  lock_timeout: 2s

entries:
  include: "" # regexp over pkg.Type.Method
  exclude: "" # regexp over pkg.Type.Method, or internal/admin/pkg.Type.Method when two packages share that name

seeds:
  # Optional real SQL seed files (single seed per file or `-- name:` blocks inside a file)
  files:
    - seeds/base.sql
  only_files: false # true skips synthetic SeedGen pre-states (uses only seeds.files and/or PlotholeSeed)
  column_values:
    # Override or supplement CHECK/ENUM domains per table.column
    item.status: ["draft", "published", "archived"]

inputs:
  # Explicit argument tuples per pkg.Type.Method; {"$id":"table","col":"id","i":0} resolves live keys
  items.Service.AddStock:
    - [{"$id": "item", "col": "id", "i": 0}, 5]

state:
  log_tables: [] # append-only tables tracked by row existence instead of full row multiset
  numeric_buckets:
    # Track numeric columns in the abstract state via threshold buckets
    coupon.uses: [0, 1, 2]

checks:
  # Opt-in idempotency check: regexps matching pkg.Type.Method
  idempotency:
    - coupons.Service.Redeem
    - coupons.Service.Cancel
  # Opt-in thread-safe controlled clock
  clock:
    step: 24h     # positive Go duration; empty disables clock advancement
    max_steps: 2  # default 2 when step is set; max AdvanceClock transitions per path

search:
  reach_depth: 10
  reach_states: 800
  max_seeds: 2000
  max_runs: 400000
  arg_variants: 16
  synthesize: true  # learn arguments from the types, the schema and what the code answers
  faults: true      # repeat working calls with one SQL statement failing at a time
  race_states: 40
  no_legal: false
  workers: 0
  timeout: 30m

policy:
  fail_on:
    - reachable
    - race
    - partial
    - idempotency # also accepts "legal", "weak" (weak HOLDS), and "uncovered" (unreached -- cover:)
    - fault       # an invariant broken when a statement fails; "stuck" is for broken -- leaves:
  ignore: []      # invariant or cover names to ignore in policy evaluation

output:
  format: text    # text | json | markdown
  artifacts_dir: ""
```

### Invariants File Format

Each invariant is a named SQL violation query that must return **0 rows** when the rule holds. The first column identifies the offending row. Names are unique and cannot contain `|` or `,`.

```sql
-- name: balance_matches_ledger
-- The balance is the sum of the account's entries.
SELECT a.id FROM account a
WHERE a.balance <> COALESCE((SELECT SUM(e.amount) FROM entry e WHERE e.account_id = a.id), 0);

-- name: closed_is_final
-- A closed account never changes status again (transition invariant via pre.*).
SELECT a.id FROM account a JOIN pre.account o ON o.id = a.id
WHERE o.status = 'closed' AND a.status <> 'closed';

-- cover: reached_closed_account
-- Reachability milestone: covered iff some valid reachable state returns >= 1 row.
-- for: closed_is_final
SELECT id FROM account WHERE status = 'closed';
```

`-- cover:` queries live in the same SQL file as invariants and must not reference `pre.*`. When `-- for:` is omitted, a cover applies to every invariant sharing at least one table with it; use `-- for: inv1, inv2` (or `-- for: *`) to bind explicitly. Reaching a cover promotes that state to priority 0 in Phase 1; leaving a cover unreached demotes applicable `HOLDS` to `HOLDS (weak)` and fails CI when `uncovered` is in `policy.fail_on`.

An invariant says what must never happen. `-- leaves:` says what must stay possible, and finds the opposite bug: a valid operation the code refuses.

```sql
-- leaves: open_offer_can_be_refused
-- by: Service.Refuse
SELECT id FROM offer WHERE status = 'open';
```

For every reached state with such a row, some call must make the row leave the query. `-- by:` limits which entrypoints count; without it any does. The first column says which row it is. The verdicts are `LEAVES`, `STUCK` (rows left in other states but not in this one, shown with the path and the code's answers), `NEVER LEAVES` (nothing can, or no working arguments were found), and `unseen` or `unfinished` when it could not be checked.

## Learned Arguments

`inputs:` is optional. Plothole starts from the types, the schema and the texts the code compares a field with (including maps and lists of valid values), then reads each refusal to decide what to change next, and finally tries boundary values: a repeated id, blank text, more than the stored balance. `plothole args` shows the result. An entrypoint that rejects everything needs an entry in `inputs:`, a `PlotholeSeed` hook, or a dependency it was not given.

When no call ever creates a row in a table the invariants read, although one inserts there (it needs a file, or a service that is not running), the search also starts from a second initial state with made-up rows in that table, shown as `filled: <table>`. The report says so, and the rules about that table stay `HOLDS (weak)`.

## Failing Statements

`check` repeats working calls and makes one SQL statement fail at a time, comparing the whole database with what the call leaves normally:

- `VIOLATED (when a statement fails)`: an invariant broke.
- `SWALLOWED`: the call reported success, but something is missing.
- `HALF WRITTEN`: it reported an error, but part of the work stayed.
- `WRITTEN TWICE`: everything was saved, it reported an error, and the retry wrote again.
- `CHANGED ANYWAY`: it reported an error and wrote something else instead, often on purpose.

Columns that differ between two identical runs (times, random codes) are ignored. Only the first fails CI (`fault` in `policy.fail_on`, on by default); the others are for you to judge.

## Rules Nobody Watches

`plothole guards` switches off each `if … { return … }` and each `WHERE` condition that stopped a call. `UNWATCHED` means the database ended up different and no invariant objected, so deleting that rule would go unnoticed. `idle` rules were never tripped; a rule tripped only inside a goroutine also shows as idle.

## Reading the Verdicts

Every finding, in text and in Markdown, has what is needed to repeat it: the starting state, the calls that lead there, the call with its arguments and `file:line`, the statements that ran, and the state before and after. A race also names the statement `A` was paused before; a failing statement, where the code runs it. `STARTING STATES` shows how each one cited is created: its SQL, the seed file or the `PlotholeSeed` hook. The JSON report has every statement (`initial_states`), the text at most 12 of each.

- `VIOLATED (reachable)` comes with a call trace from an initial state that replays: a real bug, or a missing precondition.
- `VIOLATED (only from legal pre-states ...)` starts from a synthetic state that satisfies every invariant but was not reached from an initial one. It may be unreachable in practice; read it as a lead.
- `HOLDS (in scope)` means no run broke the invariant **and** every entrypoint that writes a table it reads completed at least once from a reachable state with a write (a call that succeeds without writing, like an empty batch, does not count), and the run did not stop at its time budget.
- `HOLDS (weak)` means no run broke it, but the search did not get far enough to say much: some of those entrypoints never completed with a write, did so only from synthetic pre-states, could not be wired, an applicable `-- cover:` milestone was never reached, the run hit `search.timeout`, or the rule does break when a statement fails, a call is repeated or two calls race.
- `NOT CHECKED` means the query of the invariant, or of the `-- leaves:` promise, itself failed on some state (a cast, a division by zero, malformed JSON), so nothing can be said about it. The run exits `2`, or `1` when another finding already fails it: fix the query.
- Neither `HOLDS` is a proof: the search is bounded. When it stops at `search.reach_states` with states left, the reachability line says so (`budget exhausted with N reachable states unexpanded`); with balances, counters or timestamps that is the normal case, so it does not make a hold weak by itself. The report lists which, and `COVERAGE` shows each entrypoint's top failure (usually the precondition the search could not satisfy). Add `weak` to `policy.fail_on` to fail CI when coverage regresses.

## Real-World Schema & Wiring Support

- **Entrypoint Discovery**:
  - Exported service methods taking `context.Context` as first parameter (supporting both concrete `*db.Queries` and `sqlc` `emit_interface: true` `db.Querier` interfaces).
  - Exported package-level functions taking `(ctx context.Context, db *sql.DB /* or *pgxpool.Pool / DBTX */, ...)`.
  - Hand-written code inside the sqlc output package (for example a `Store` embedding `*Queries` with a `TransferTx` method) counts as module code. Generated files (a `// Code generated` header, or a file declaring query methods) and the query methods a type promotes from `*Queries` do not.
  - Standard `net/http` handlers (`func(http.ResponseWriter, *http.Request)`) registered via `http.ServeMux.HandleFunc` / `Handle` (including unexported methods) or exported on a receiver type. Plothole statically infers Go 1.22+ route methods/patterns, `r.PathValue`, query/form parameters, and JSON request body structs (including anonymous local structs passed through local decode helpers), executing handlers in-memory with `httptest`.
- **UUIDs, Composite PKs, Regex `CHECK`s, and `$id` Resolution**: Plothole detects `UUID` columns (both SQLite and Postgres, including `gen_random_uuid()` defaults), generates deterministic UUIDs (`00000000-0000-4000-8000-...`) and format-valid unique values (CPF, CNPJ, email, E.164 phone, CEP) for regex/LIKE `CHECK` constraints, handles composite primary and foreign keys, decodes `encoding.TextUnmarshaler` / `json.Unmarshaler` inputs, and resolves `{"$id":"table","col":"id","i":0}` placeholders against live rows in the current state.
- **Correlated Arguments**: ids are generated per parameter (`PedidoID` → `pedido.id`, row 0 or 1), varying one position at a time. When an entrypoint takes several ids that must belong together (`{RequisicaoID, PedidoID, InstaladorID}` looked up in one `WHERE`), plothole also proposes them from one row of a *link table* the entrypoint touches: a table holding each id as its own key or as a foreign key (`requisicao.id`, `requisicao.pedido_id`, `requisicao.instalador_id`), taken from its first and its last row. List parameters named like ids (`PedidoIDs []int64`) get existing rows too.
- **Context Values (callers, tenants)**: every `ctx.Value(key).(T)` read by module code gets a harness value. When `T` has fields that select behavior (enum constants, booleans, small ints, e.g. `Principal{Kind, Role, ID}`), each action that reads the key also runs with other values, covering every pair of field values (at most 8 per key). Traces show them as `as auth.ctxKey={"Kind":"worker","ID":2}`. Middlewares are not run: plothole calls the handler or service directly with the caller already in the context, so a staff-only step and a worker-only step can both run in one sequence, and a missing authorization check shows up as a violation (pair it with an invariant over the actor columns your code records, such as `actor_kind` in an audit table). `PlotholeContext` hooks still run after and override these values.
- **Wiring Hooks (`//go:build plothole`)**: The harness compiles target code with `-tags plothole`. For services that need custom initialization, real fixture seeding, request context values, or HTTP auth headers/cookies, add a `//go:build plothole` file in your package defining:
  - `func PlotholeNew<Type>(db *sql.DB) *<Type>` (or `*pgxpool.Pool`) — overrides constructor wiring for `<Type>`
  - `func PlotholeSeed(db *sql.DB) error` (or `(ctx, db)` / `(pool)` / `(ctx, pool)`) — seeds a real initial state in Go before reachability search (can be combined with `seeds.only_files: true`)
  - `func PlotholeContext(ctx context.Context, db *sql.DB) context.Context` (or `(ctx)` / `(ctx, pool)`) — populates context values before each entrypoint call
  - `func PlotholeRequest(r *http.Request, db *sql.DB) *http.Request` (or `(r)` / `(r, pool)`) — customizes `*http.Request` (e.g. `BasicAuth`, `Authorization`, cookies, `Origin`) before invoking `net/http` handlers
- **Hooks Outside the Module (`hooks:`)**: to leave the module untouched, put those files in a directory that mirrors it and name it in `plothole.yaml`: `hooks/internal/store/wire.go` is compiled as if it were `internal/store/wire.go`, so it sees unexported fields and the helpers of other hook files.
  - The directory goes outside the module, or under one Go ignores (`_hooks`, `.plothole`, `testdata`); anywhere else `./...` would compile it as a package.
  - Files only add to packages the module already has: a path without a Go package, the name of an existing file, a `_test.go` file and `package main` are refused, and so is a file its build tags leave out.
  - They can only import what the module's `go.mod` already provides.
  - What they declare is wiring: never an entrypoint, never a rule in `plothole guards`.
- **PostgreSQL (`pgx/v5`)**:
  - Set `PLOTHOLE_PG_DSN` (or the env var named by `postgres.dsn_env`) to a PostgreSQL instance where `plothole` can create and drop isolated `plothole_<runid>_*` databases.
  - Child harness processes receive a sanitized environment (all `PG*`, `DATABASE_URL`, and `dsn_env` stripped) and only connect to isolated per-worker databases cloned from a template DB.
  - `intra_tx_races: true` (default) pauses transaction `A` inside open transactions via a `pgx.QueryTracer`, runs `B` concurrently, and monitors `pg_blocking_pids` to release `A` immediately when `B` is properly serialized by a row lock (such as `SELECT ... FOR UPDATE`).

## Opt-In Checks

### Idempotency (`checks.idempotency`)

When an entrypoint matches any regexp in `checks.idempotency` (anchor with `^...$` for exact matching) and succeeds with a state change from a reachable state, `plothole` re-executes the **exact same entrypoint with the exact same concrete resolved arguments** (without re-resolving `$id` placeholders) against the resulting post-state.

If the second call mutates any row across any database table (compared via a canonical full-database snapshot excluding auto-updated timestamp columns such as `updated_at` / `modified_at` / `editado_em`) or violates any invariant, `plothole` reports `NON-IDEMPOTENT <entry>` (and fails with exit code `1` when `"idempotency"` is in `policy.fail_on`, which is enabled by default).

### Controlled Clock (`checks.clock`)

When `checks.clock.step` is set (for example `24h` with `max_steps: 2`), `plothole`:
1. Injects a thread-safe per-request clock through `context.Context` (`zzplothole.WithClock` / `zzplothole.Now(ctx)`), anchored at the same base timestamp used to generate seed rows.
2. Automatically wires injected `func() time.Time` fields and constructor parameters to `func() time.Time { return zzplothole.Now(ctx) }`, and resolves `time.Time` entrypoint parameters dynamically to the current controlled clock step.
3. Explores synthetic `plothole.AdvanceClock(+<step>)` transitions during reachability search (up to `max_steps` per path), keeping states at different clock steps distinct.

> **Scope limitation**: `checks.clock` controls **injected `func() time.Time` clocks** and **`time.Time` entrypoint parameters** wired by `plothole`. It does **not** intercept direct `time.Now()` calls in Go code or database-side SQL functions such as `now()`, `CURRENT_TIMESTAMP`, or `datetime('now')`.

## Tests

```sh
# Fast unit tests only
go test -short -v ./...

# Full unit + SQLite integration suite
go test -v ./...

# Include PostgreSQL integration tests (requires a local PostgreSQL server)
PLOTHOLE_PG_DSN="postgres://postgres@localhost:5432/postgres?sslmode=disable" go test -v ./...
```

## CI

- `ci` workflow: `go vet`, the full test suite (SQLite + PostgreSQL) and the GitHub Action itself on every push and pull request.
- `deep` workflow: runs the deep-search fixtures with large search budgets (`ci/deep/run.sh`, or `just deep` locally), writes a Markdown summary of findings, shortest traces, and search size to the job summary, and fails when the findings differ from `ci/deep/expect.json`.

## License

[Mozilla Public License 2.0](LICENSE). You can use plothole in any project, proprietary or not. If you distribute a modified version of plothole's own files, those files must stay available as source under the MPL.
