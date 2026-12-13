package plothole

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func copyModuleDeps(t *testing.T, fixtureDir, dstDir, modName string) {
	t.Helper()
	gomod, err := os.ReadFile(filepath.Join(fixtureDir, "go.mod"))
	if err != nil {
		t.Fatalf("read %s/go.mod: %v", fixtureDir, err)
	}
	lines := strings.Split(string(gomod), "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, "module ") {
			lines[i] = "module " + modName
			break
		}
	}
	if err := os.WriteFile(filepath.Join(dstDir, "go.mod"), []byte(strings.Join(lines, "\n")), 0o644); err != nil {
		t.Fatal(err)
	}
	gosum, err := os.ReadFile(filepath.Join(fixtureDir, "go.sum"))
	if err != nil {
		t.Fatalf("read %s/go.sum: %v", fixtureDir, err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, "go.sum"), gosum, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestSeedGenMultiFKTopoOrder verifies that cone() topologically orders tables for all NOT NULL
// foreign keys inside the cone — fixing associative tables with 2+ NOT NULL FKs (such as
// service_profiles referencing both users and oauth_clients) on Postgres and SQLite, and
// preventing orphan rows when one of two optional cone parents has 0 rows.
func TestSeedGenMultiFKTopoOrder(t *testing.T) {
	sqliteSchema := `
		CREATE TABLE users (
			id INTEGER PRIMARY KEY,
			status TEXT NOT NULL CHECK (status IN ('active', 'disabled'))
		);
		CREATE TABLE oauth_clients (
			id INTEGER PRIMARY KEY,
			kind TEXT NOT NULL CHECK (kind IN ('web', 'cli'))
		);
		CREATE TABLE service_profiles (
			id INTEGER PRIMARY KEY,
			user_id INTEGER NOT NULL REFERENCES users(id),
			client_id INTEGER NOT NULL REFERENCES oauth_clients(id),
			state TEXT NOT NULL CHECK (state IN ('active', 'revoked'))
		);
	`
	invSQL := `SELECT sp.id FROM service_profiles sp
		JOIN users u ON u.id = sp.user_id
		JOIN oauth_clients c ON c.id = sp.client_id
		WHERE u.status = 'disabled' AND c.kind = 'cli' AND sp.state = 'active'`

	s, db, err := LoadSchema([]string{sqliteSchema})
	if err != nil {
		t.Fatalf("LoadSchema: %v", err)
	}
	defer db.Close()

	sg := &SeedGen{
		S:           s,
		Invs:        []*Invariant{{Name: "disabled_user_no_active_cli_profile", SQL: invSQL, Refs: Refs(invSQL)}},
		Dialect:     "sqlite",
		Now:         "2026-01-01 00:00:00",
		MaxChildren: 2,
		MaxSeeds:    200,
		MaxCand:     20000,
	}
	seeds, sp, err := sg.Generate(db)
	if err != nil {
		t.Fatalf("SQLite SeedGen.Generate: %v", err)
	}
	pos := map[string]int{}
	for i, ct := range sp.Tables {
		pos[ct.T.Name] = i
	}
	if pos["users"] >= pos["service_profiles"] || pos["oauth_clients"] >= pos["service_profiles"] {
		t.Fatalf("expected users and oauth_clients before service_profiles in cone, got order %v", pos)
	}
	hasSP := false
	for _, sd := range seeds {
		for _, st := range sd.Stmts {
			if strings.Contains(st, `INSERT INTO "service_profiles"`) {
				hasSP = true
			}
		}
	}
	if !hasSP {
		t.Fatalf("expected SQLite seeds to include service_profiles rows; got %d seeds", len(seeds))
	}

	// Diamond multi-FK: join_tbl references both left_child and right_child (both Depth=1, optional).
	// Both must precede join_tbl, and no seed may insert join_tbl when either parent has 0 rows.
	diamondSchema := `
		CREATE TABLE root (id INTEGER PRIMARY KEY, status TEXT NOT NULL CHECK (status IN ('a', 'b')));
		CREATE TABLE left_child (id INTEGER PRIMARY KEY, root_id INTEGER NOT NULL REFERENCES root(id), v TEXT NOT NULL CHECK (v IN ('x', 'y')));
		CREATE TABLE right_child (id INTEGER PRIMARY KEY, root_id INTEGER NOT NULL REFERENCES root(id), v TEXT NOT NULL CHECK (v IN ('p', 'q')));
		CREATE TABLE join_tbl (
			id INTEGER PRIMARY KEY,
			left_id INTEGER NOT NULL REFERENCES left_child(id),
			right_id INTEGER NOT NULL REFERENCES right_child(id),
			flag TEXT NOT NULL CHECK (flag IN ('on', 'off'))
		);
	`
	diamondInv := `SELECT j.id FROM join_tbl j JOIN left_child l ON l.id = j.left_id JOIN right_child r ON r.id = j.right_id JOIN root o ON o.id = l.root_id WHERE o.status = 'b' AND l.v = 'y' AND r.v = 'q' AND j.flag = 'on'`
	sd2, db2, err := LoadSchema([]string{diamondSchema})
	if err != nil {
		t.Fatalf("LoadSchema diamond: %v", err)
	}
	defer db2.Close()
	sg2 := &SeedGen{
		S:           sd2,
		Invs:        []*Invariant{{Name: "diamond", SQL: diamondInv, Refs: Refs(diamondInv)}},
		Dialect:     "sqlite",
		Now:         "2026-01-01 00:00:00",
		MaxChildren: 1,
		MaxSeeds:    200,
		MaxCand:     20000,
	}
	dSeeds, dSp, err := sg2.Generate(db2)
	if err != nil {
		t.Fatalf("diamond SeedGen.Generate: %v", err)
	}
	dPos := map[string]int{}
	for i, ct := range dSp.Tables {
		dPos[ct.T.Name] = i
	}
	if dPos["left_child"] >= dPos["join_tbl"] || dPos["right_child"] >= dPos["join_tbl"] {
		t.Fatalf("expected left_child and right_child before join_tbl, got %v", dPos)
	}
	// Verify every generated diamond seed passes SQLite foreign_key_check with FKs enabled.
	hasJoin := false
	for _, sd := range dSeeds {
		_, checkDB, err := LoadSchema([]string{diamondSchema})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := checkDB.Exec("PRAGMA foreign_keys = ON"); err != nil {
			checkDB.Close()
			t.Fatal(err)
		}
		for _, stmt := range sd.Stmts {
			if strings.Contains(stmt, `INSERT INTO "join_tbl"`) {
				hasJoin = true
			}
			if _, err := checkDB.Exec(stmt); err != nil {
				checkDB.Close()
				t.Fatalf("seed %s failed under PRAGMA foreign_keys=ON on %q: %v", sd.Name, stmt, err)
			}
		}
		checkDB.Close()
	}
	if !hasJoin {
		t.Fatalf("expected at least one diamond seed with join_tbl rows")
	}

	// Real Postgres check: FKs are enforced during DFS, so associative multi-FK tables MUST
	// succeed and generate non-empty rows for service_profiles.
	dsn := os.Getenv("PLOTHOLE_PG_DSN")
	if dsn == "" {
		return
	}
	pgSchema := `
		CREATE TABLE users (
			id BIGINT PRIMARY KEY,
			status TEXT NOT NULL CHECK (status IN ('active', 'disabled'))
		);
		CREATE TABLE oauth_clients (
			id BIGINT PRIMARY KEY,
			kind TEXT NOT NULL CHECK (kind IN ('web', 'cli'))
		);
		CREATE TABLE service_profiles (
			id BIGINT PRIMARY KEY,
			user_id BIGINT NOT NULL REFERENCES users(id),
			client_id BIGINT NOT NULL REFERENCES oauth_clients(id),
			state TEXT NOT NULL CHECK (state IN ('active', 'revoked'))
		);
	`
	pgEnv, pgSch, err := NewPGRunEnv(context.Background(), dsn, []string{pgSchema})
	if err != nil {
		t.Fatalf("NewPGRunEnv: %v", err)
	}
	defer pgEnv.Cleanup()
	pgSeedDB, closePGSeedDB, err := pgEnv.OpenSeedDB(context.Background())
	if err != nil {
		t.Fatalf("OpenSeedDB: %v", err)
	}
	defer closePGSeedDB()
	sgPG := &SeedGen{
		S:           pgSch,
		Invs:        []*Invariant{{Name: "disabled_user_no_active_cli_profile", SQL: invSQL, Refs: Refs(invSQL)}},
		Dialect:     "postgres",
		Now:         "2026-01-01 00:00:00",
		MaxChildren: 2,
		MaxSeeds:    200,
		MaxCand:     20000,
	}
	pgSeeds, pgSp, err := sgPG.Generate(pgSeedDB)
	if err != nil {
		t.Fatalf("Postgres SeedGen.Generate: %v", err)
	}
	pgPos := map[string]int{}
	for i, ct := range pgSp.Tables {
		pgPos[ct.T.Name] = i
	}
	if pgPos["users"] >= pgPos["service_profiles"] || pgPos["oauth_clients"] >= pgPos["service_profiles"] {
		t.Fatalf("Postgres cone order wrong: %v", pgPos)
	}
	pgHasSP := false
	for _, sd := range pgSeeds {
		for _, st := range sd.Stmts {
			if strings.Contains(st, `INSERT INTO "service_profiles"`) {
				pgHasSP = true
			}
		}
	}
	if !pgHasSP {
		t.Fatalf("expected Postgres seeds to include service_profiles rows (multi-FK topo order); got %d seeds", len(pgSeeds))
	}
}

// TestStateTablesPreserveSetForTemporalColumnValues ensures temporal columns (matching reTimeCol
// or typed TIMESTAMP/TIMESTAMPTZ/DATETIME) stay abstracted as "set:<col>" in stateTables and
// focusTables even when seeds.column_values configures values for them.
func TestStateTablesPreserveSetForTemporalColumnValues(t *testing.T) {
	s, db, err := LoadSchema([]string{`
		CREATE TABLE token (
			id INTEGER PRIMARY KEY,
			status TEXT NOT NULL CHECK (status IN ('active', 'revoked')),
			update_mode TEXT NOT NULL CHECK (update_mode IN ('auto', 'manual')),
			data_source TEXT,
			verified_at TEXT,
			revoked_at TIMESTAMPTZ,
			expires_at DATETIME,
			consumed TIMESTAMP,
			created_at TIMESTAMPTZ NOT NULL,
			label TEXT
		);
	`})
	if err != nil {
		t.Fatalf("LoadSchema: %v", err)
	}
	defer db.Close()

	colValues := map[string][]string{
		"token.revoked_at":  {"2026-01-01T00:00:00Z"},
		"token.verified_at": {"null", "2026-01-01T00:00:00Z"},
		"token.expires_at":  {"2026-01-02T00:00:00Z"},
		"token.consumed":    {"2026-01-03T00:00:00Z"},
		"token.created_at":  {"2026-01-01T00:00:00Z"},
		"token.data_source": {"web", "api"},
		"token.label":       {"alpha", "beta"},
	}
	invSQL := `SELECT t.id FROM token t WHERE t.status = 'revoked' AND t.revoked_at IS NULL AND t.update_mode = 'auto'`
	sg := &SeedGen{
		S:            s,
		Invs:         []*Invariant{{Name: "revoked_has_timestamp", SQL: invSQL, Refs: Refs(invSQL)}},
		Now:          "2026-01-01 00:00:00",
		MaxChildren:  2,
		MaxSeeds:     50,
		MaxCand:      5000,
		ColumnValues: colValues,
	}
	_, sp, err := sg.Generate(db)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	_, stateTables, focusTables := buildStateTables(sp, colValues)
	stCols := stateTables["token"]
	fcCols := focusTables["token"]

	for _, want := range []string{"status", "update_mode", "data_source", "set:verified_at", "set:revoked_at", "set:expires_at", "set:consumed", "label"} {
		if !slices.Contains(stCols, want) {
			t.Errorf("stateTables[token] = %v, missing %q", stCols, want)
		}
	}
	for _, forbid := range []string{"revoked_at", "verified_at", "expires_at", "consumed", "created_at", "set:update_mode", "set:data_source"} {
		if slices.Contains(stCols, forbid) {
			t.Errorf("stateTables[token] = %v, must NOT track %q", stCols, forbid)
		}
	}
	if !slices.Contains(fcCols, "set:revoked_at") || slices.Contains(fcCols, "revoked_at") {
		t.Errorf("focusTables[token] = %v, want set:revoked_at (not raw revoked_at)", fcCols)
	}
	if !slices.Contains(fcCols, "update_mode") || slices.Contains(fcCols, "set:update_mode") {
		t.Errorf("focusTables[token] = %v, enum column matching reTimeCol must stay tracked by value", fcCols)
	}
}

// TestCrossPackageDBWrapperWiring verifies both sides of cross-package DB wrapper wiring:
//  1. A module package's struct with an unexported DB handle + exported Queries (and no DB-taking
//     constructor) is wired cleanly via an exported PlotholeWire<Type> factory in its own package,
//     compiling and executing end-to-end without nil-pointer panics.
//  2. An unbuildable cross-package DB wrapper (holding an unwirable DB handle alongside exported
//     Queries) is NOT half-wired with r.db=true; its entrypoints are honestly reported unwired.
func TestCrossPackageDBWrapperWiring(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a harness")
	}

	// Part 1: Buildable cross-package wrapper (end-to-end RunCheck).
	dir := t.TempDir()
	copyModuleDeps(t, filepath.Join("..", "..", "testdata", "toy"), dir, "xpkgwire")
	write := func(root, rel, content string) {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(dir, "sqlc.yaml", "version: '2'\nsql:\n  - engine: sqlite\n    queries: queries.sql\n    schema: schema.sql\n    gen:\n      go:\n        package: db\n        out: internal/db\n")
	write(dir, "schema.sql", "CREATE TABLE item (id INTEGER PRIMARY KEY, status TEXT NOT NULL CHECK (status IN ('open', 'broken')));\n")
	write(dir, "queries.sql", "-- name: MarkBroken :exec\nUPDATE item SET status = 'broken' WHERE id = ?;\n")
	write(dir, "invariants.sql", "-- name: never_broken\n-- Items must stay open.\nSELECT i.id FROM item i WHERE i.status = 'broken';\n")
	write(dir, "internal/db/db.go", `// Code generated by sqlc. DO NOT EDIT.
package db
import ("context"; "database/sql")
type DBTX interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}
type Queries struct { db DBTX }
func New(d DBTX) *Queries { return &Queries{db: d} }
func (q *Queries) WithTx(tx *sql.Tx) *Queries { return &Queries{db: tx} }
func (q *Queries) MarkBroken(ctx context.Context, id int64) error {
	_, err := q.db.ExecContext(ctx, "UPDATE item SET status = 'broken' WHERE id = ?", id)
	return err
}
`)
	// store.Wrapper has BOTH an unexported *sql.DB AND exported *db.Queries, and only a dangerous Open(dsn).
	// Also defines a Logger interface implemented by svc (which imports store) to verify cycle-free wiring.
	write(dir, "store/store.go", `package store
import ("context"; "database/sql"; "xpkgwire/internal/db")
type Logger interface { Log(string) }
type Wrapper struct {
	pool    *sql.DB
	Queries *db.Queries
	Log     Logger
}
func Open(ctx context.Context, dsn string) (*Wrapper, error) { panic("Open must never be called") }
func (w *Wrapper) BeginTx(ctx context.Context) (*sql.Tx, error) {
	return w.pool.BeginTx(ctx, nil)
}
`)
	// svc.Service holds *store.Wrapper from another package and uses BOTH w.BeginTx (unexported pool)
	// and w.Queries (exported Queries). Without PlotholeWireWrapper, w.pool would be nil and panic!
	write(dir, "svc/svc.go", `package svc
import ("context"; "xpkgwire/store")
type NoopLogger struct{}
func (NoopLogger) Log(string) {}
type Service struct { w *store.Wrapper }
func NewService(w *store.Wrapper) *Service { return &Service{w: w} }
func (s *Service) Break(ctx context.Context, id int64) error {
	tx, err := s.w.BeginTx(ctx)
	if err != nil {
		return err
	}
	if err := s.w.Queries.WithTx(tx).MarkBroken(ctx, id); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}
`)
	p, err := LoadProject(dir)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	a, err := Analyze(p)
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	rep, err := RunCheck(a, CheckOpts{
		Engine:      "sqlite",
		InvFile:     filepath.Join(dir, "invariants.sql"),
		MaxRuns:     1000,
		MaxSeeds:    50,
		Workers:     2,
		Reach:       2,
		ReachMax:    50,
		ArgVariants: 4,
		NoLegal:     true,
		Policy:      PolicyCfg{FailOn: []string{"reachable"}},
	})
	if err != nil {
		t.Fatalf("RunCheck: %v", err)
	}
	if len(rep.Unwired) != 0 {
		t.Fatalf("expected 0 unwired, got %+v", rep.Unwired)
	}
	if rep.HasInfraError() {
		t.Fatalf("unexpected infra errors: harness=%+v seed=%+v", rep.HarnessErrors, rep.SeedErrors)
	}
	if len(rep.Violations) != 1 || rep.Violations[0].Invariant != "never_broken" || !rep.Violations[0].Reachable {
		var buf bytes.Buffer
		_ = FormatText(&buf, rep)
		t.Fatalf("expected reachable never_broken violation via wired cross-package wrapper, got:\n%s", buf.String())
	}

	// Part 2: Unbuildable cross-package DB wrapper (unexported *pgx.Conn + exported *db.Queries)
	// MUST NOT be half-wired with raw == nil; it must be honestly reported unwired.
	dir2 := t.TempDir()
	copyModuleDeps(t, filepath.Join("..", "..", "testdata", "pg_bank"), dir2, "xpkgunwired")
	write(dir2, "sqlc.yaml", "version: '2'\nsql:\n  - engine: postgresql\n    queries: queries.sql\n    schema: schema.sql\n    gen:\n      go:\n        package: db\n        out: internal/db\n")
	write(dir2, "schema.sql", "CREATE TABLE item (id BIGINT PRIMARY KEY, status TEXT NOT NULL);\n")
	write(dir2, "queries.sql", "-- name: Touch :exec\nUPDATE item SET status = 'x' WHERE id = $1;\n")
	write(dir2, "internal/db/db.go", `// Code generated by sqlc. DO NOT EDIT.
package db
import ("context"; "github.com/jackc/pgx/v5/pgconn")
type DBTX interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}
type Queries struct { db DBTX }
func New(d DBTX) *Queries { return &Queries{db: d} }
func (q *Queries) Touch(ctx context.Context, id int64) error {
	_, err := q.db.Exec(ctx, "UPDATE item SET status = 'x' WHERE id = $1", id)
	return err
}
`)
	write(dir2, "store/store.go", `package store
import ("context"; "github.com/jackc/pgx/v5"; "xpkgunwired/internal/db")
type Broken struct {
	raw     *pgx.Conn
	Queries *db.Queries
}
func (b *Broken) Ping(ctx context.Context) error { return b.raw.Ping(ctx) }
`)
	write(dir2, "svc/svc.go", `package svc
import ("context"; "xpkgunwired/store")
type Service struct { b *store.Broken }
func (s *Service) Do(ctx context.Context, id int64) error {
	if err := s.b.Ping(ctx); err != nil {
		return err
	}
	return s.b.Queries.Touch(ctx, id)
}
`)
	p2, err := LoadProject(dir2)
	if err != nil {
		t.Fatalf("LoadProject(2): %v", err)
	}
	a2, err := Analyze(p2)
	if err != nil {
		t.Fatalf("Analyze(2): %v", err)
	}
	h2, err := a2.generate(t.TempDir(), a2.Entries, "postgres")
	if err != nil {
		t.Fatalf("generate(2): %v", err)
	}
	if _, ok := h2.unwired["svc.Service.Do"]; !ok {
		t.Fatalf("expected svc.Service.Do to be honestly reported unwired when store.Broken has unbuildable *pgx.Conn; wired=%d unwired=%v", len(h2.entries), h2.unwired)
	}
}

// TestSQLiteHarnessLoadSeedReuseNoLegalTimeoutAndWithoutRowID compiles the real SQLite harness
// templates (registry + harness_common + harness_runtime) and deterministically verifies:
//   - WITHOUT ROWID tables order by PK columns (never selected column) so correlated columns
//     always resolve from the same row
//   - loadSeed reuses worker DBs cleanly across many seeds (zero row leakage, clean pre.*, FK check)
//   - plan.NoLegal skips non-initial seeds
//   - expired DeadlineMS stops seed loading and marks the run partial
//   - explicit Ctx is delivered via WithCtxArgs without polluting Args
func TestSQLiteHarnessLoadSeedReuseNoLegalTimeoutAndWithoutRowID(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles and runs harness template test")
	}
	dir := t.TempDir()
	copyModuleDeps(t, filepath.Join("..", "..", "testdata", "toy"), dir, "sqliteruntime")
	if err := os.MkdirAll(filepath.Join(dir, "zzplothole"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "zzplothole", "registry.go"), []byte(registrySrc), 0o644); err != nil {
		t.Fatal(err)
	}

	harnessHeader := `package run

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	zzplothole "sqliteruntime/zzplothole"
	_ "modernc.org/sqlite"
)

var plotholePlanFile = ""
`
	if err := os.WriteFile(filepath.Join(dir, "harness.go"), []byte(harnessHeader+commonRuntimeSrc+runtimeSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	testSrc := `package run

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	zzplothole "sqliteruntime/zzplothole"
)

func TestWithoutRowIDCorrelatedResolve(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(` + "`" + `
		CREATE TABLE offer (
			id TEXT PRIMARY KEY,
			job_id TEXT NOT NULL,
			worker_id TEXT NOT NULL
		) WITHOUT ROWID;
		INSERT INTO offer (id, job_id, worker_id) VALUES ('a', 'j2', 'w2'), ('b', 'j1', 'w1');
	` + "`" + `); err != nil {
		t.Fatal(err)
	}
	pks := map[string][]string{"offer": {"id"}}
	cache := map[string][]any{}
	check := func(idx int, wantID, wantJob, wantWorker string) {
		t.Helper()
		raw := json.RawMessage(fmt.Sprintf(
			` + "`" + `{"id":{"$id":"offer","col":"id","i":%d},"job":{"$id":"offer","col":"job_id","i":%d},"worker":{"$id":"offer","col":"worker_id","i":%d}}` + "`" + `,
			idx, idx, idx))
		got, ok := plotholeResolve(db, raw, pks, "", cache)
		if !ok {
			t.Fatalf("idx %d: resolve failed", idx)
		}
		var m map[string]string
		if err := json.Unmarshal(got, &m); err != nil {
			t.Fatal(err)
		}
		if m["id"] != wantID || m["job"] != wantJob || m["worker"] != wantWorker {
			t.Fatalf("idx %d: got %v, want id=%s job=%s worker=%s", idx, m, wantID, wantJob, wantWorker)
		}
	}
	check(0, "a", "j2", "w2")
	check(-1, "b", "j1", "w1")
}

func runHarnessPlan(t *testing.T, pl plotholePlan) []plotholeOut {
	t.Helper()
	tmp := t.TempDir()
	pl.TmpDir = tmp
	pl.Out = filepath.Join(tmp, "out.jsonl")
	planPath := filepath.Join(tmp, "plan.json")
	b, err := json.Marshal(pl)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(planPath, b, 0o644); err != nil {
		t.Fatal(err)
	}
	plotholePlanFile = planPath
	plotholePartial.Store(false)
	plotholePhaseEnd.Store(0)
	TestPlothole(t)
	f, err := os.Open(pl.Out)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var outs []plotholeOut
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var o plotholeOut
		if err := json.Unmarshal(sc.Bytes(), &o); err != nil {
			t.Fatal(err)
		}
		outs = append(outs, o)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return outs
}

func TestLoadSeedReuseNoLegalTimeoutAndExplicitCtx(t *testing.T) {
	schema := []string{
		` + "`" + `CREATE TABLE parent (id INTEGER PRIMARY KEY, status TEXT NOT NULL);
		 CREATE TABLE child (id INTEGER PRIMARY KEY, parent_id INTEGER NOT NULL REFERENCES parent(id), tag TEXT NOT NULL);` + "`" + `,
	}
	// Register a Ctx hook and an entry that asserts Args are clean and CtxArg delivers the explicit value.
	zzplothole.RegisterCtx("caller", func(ctx context.Context, _ *sql.DB, _ any) context.Context {
		if raw, ok := zzplothole.CtxArg(ctx, "caller"); ok {
			return context.WithValue(ctx, "resolved_caller", string(raw))
		}
		return ctx
	})
	zzplothole.Register("test.Do", func(ctx context.Context, db *sql.DB, _ any, args []json.RawMessage) error {
		if len(args) != 1 {
			return fmt.Errorf("expected 1 clean arg, got %d: %v", len(args), args)
		}
		ctx = zzplothole.Ctx(ctx, db, nil)
		if got, _ := ctx.Value("resolved_caller").(string); got != ` + "`" + `"worker"` + "`" + ` {
			return fmt.Errorf("unexpected caller %q", got)
		}
		var id int64
		if err := zzplothole.Decode(args, 0, &id); err != nil {
			return err
		}
		_, err := db.ExecContext(ctx, "UPDATE parent SET status = 'bad' WHERE id = ?", id)
		return err
	})

	// 1. Reuse across 15 distinct seeds + 1 bad FK seed + transition invariant pre.parent.
	var seeds []plotholeSeed
	for i := 0; i < 15; i++ {
		st := []string{fmt.Sprintf("INSERT INTO parent (id, status) VALUES (1, 's%d')", i)}
		if i%2 == 1 {
			st = append(st, fmt.Sprintf("INSERT INTO child (id, parent_id, tag) VALUES (1, 1, 'c%d')", i))
		}
		seeds = append(seeds, plotholeSeed{Name: fmt.Sprintf("s%d", i), Stmts: st, Initial: i == 0})
	}
	seeds = append(seeds, plotholeSeed{
		Name:  "bad_fk",
		Stmts: []string{"INSERT INTO child (id, parent_id, tag) VALUES (1, 999, 'orphan')"},
	})
	basePlan := plotholePlan{
		Schema:      schema,
		Invariants:  []plotholeInv{{Name: "no_bad", SQL: "SELECT id FROM parent WHERE status = 'bad'"}, {Name: "trans", SQL: "SELECT p.id FROM parent p JOIN pre.parent o ON o.id = p.id WHERE p.status = 'never'"}},
		StateTables: map[string][]string{"parent": {"status"}, "child": {"tag"}},
		FocusTables: map[string][]string{"parent": {"status"}, "child": {"tag"}},
		RootTables:  map[string][]string{"parent": {"status"}},
		PreTables:   []string{"parent"},
		Seeds:       seeds,
		Actions: []plotholeAction{{
			Entry: "test.Do",
			Args:  []json.RawMessage{json.RawMessage(` + "`" + `{"$id":"parent","col":"id","i":0}` + "`" + `)},
			Ctx:   map[string]json.RawMessage{"caller": json.RawMessage(` + "`" + `"worker"` + "`" + `)},
		}},
		Depth:          1,
		MaxStates:      100,
		ReachDepth:     1,
		ReachStates:    10,
		ClockActionIdx: -1,
		Workers:        3,
		TimeoutMS:      2000,
	}

	outs := runHarnessPlan(t, basePlan)
	var seedNodes []*plotholeNode
	var seedErrs []string
	var viols []plotholeOut
	for _, o := range outs {
		switch o.Type {
		case "node":
			if o.Node.Parent < 0 {
				seedNodes = append(seedNodes, o.Node)
			}
		case "seed_error":
			seedErrs = append(seedErrs, o.Err)
		case "viol":
			viols = append(viols, o)
		}
	}
	if len(seedNodes) != 15 {
		t.Fatalf("loaded %d seed nodes, want 15", len(seedNodes))
	}
	for i, n := range seedNodes {
		if n.ID != i || n.Seed != fmt.Sprintf("s%d", i) {
			t.Fatalf("seed node %d has ID=%d Seed=%q (non-deterministic order)", i, n.ID, n.Seed)
		}
		// Even seeds must have no leaked child rows; odd seeds must have exactly their own child row.
		wantChild := i%2 == 1
		hasChild := strings.Contains(n.Key, "child(")
		if hasChild != wantChild {
			t.Fatalf("seed s%d key=%q: hasChild=%v want=%v (row leakage between reused DBs)", i, n.Key, hasChild, wantChild)
		}
	}
	if len(seedErrs) != 1 || !strings.Contains(seedErrs[0], "foreign_key_check") {
		t.Fatalf("expected 1 foreign_key_check seed_error, got %v", seedErrs)
	}
	if len(viols) == 0 {
		t.Fatalf("expected violation from test.Do with explicit Ctx")
	}
	if viols[0].Args != "1" || string(viols[0].Ctx["caller"]) != ` + "`" + `"worker"` + "`" + ` {
		t.Fatalf("viol args=%q ctx=%v, want args=\"1\" ctx={caller:\"worker\"}", viols[0].Args, viols[0].Ctx)
	}

	// 2. NoLegal: true must skip all 15 non-initial seeds (including bad_fk).
	noLegalPlan := basePlan
	noLegalPlan.NoLegal = true
	noLegalOuts := runHarnessPlan(t, noLegalPlan)
	initCount, nlSeedErrs := 0, 0
	for _, o := range noLegalOuts {
		if o.Type == "node" && o.Node.Parent < 0 {
			initCount++
			if !o.Node.Reach {
				t.Fatalf("NoLegal loaded non-initial seed %q", o.Node.Seed)
			}
		}
		if o.Type == "seed_error" {
			nlSeedErrs++
		}
	}
	if initCount != 1 || nlSeedErrs != 0 {
		t.Fatalf("NoLegal: initCount=%d seedErrs=%d, want 1 and 0", initCount, nlSeedErrs)
	}

	// 3. Expired DeadlineMS must stop seed loading immediately and mark partial=true.
	latePlan := basePlan
	latePlan.DeadlineMS = time.Now().Add(-time.Second).UnixMilli()
	lateOuts := runHarnessPlan(t, latePlan)
	lateNodes := 0
	partial := false
	for _, o := range lateOuts {
		if o.Type == "node" {
			lateNodes++
		}
		if o.Type == "done" {
			partial, _ = o.Stats["partial"].(bool)
		}
	}
	if lateNodes != 0 || !partial {
		t.Fatalf("expired deadline: loaded %d nodes, partial=%v, want 0 and true", lateNodes, partial)
	}
}
`
	if err := os.WriteFile(filepath.Join(dir, "runtime_test.go"), []byte(testSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "test", "-v", "-count=1", "-run", "^(TestWithoutRowIDCorrelatedResolve|TestLoadSeedReuseNoLegalTimeoutAndExplicitCtx)$", ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOFLAGS=-mod=mod")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("SQLite runtime template test failed: %v\n%s", err, out)
	}
}

// TestReportCoverageIncludesZeroRunEntries verifies that wired entrypoints with 0 executed runs
// (e.g., when $id placeholders never resolved to any row) remain visible in Report.Coverage and
// FormatText instead of disappearing.
func TestReportCoverageIncludesZeroRunEntries(t *testing.T) {
	invs := []*Invariant{{Name: "ok_inv", Doc: "always ok", Refs: &SQLRefs{Tables: []string{"t"}}}}
	sp := &SeedSpace{Root: "t"}
	eRan := &Entry{Key: "pkg.Svc.Ran", Writes: map[string]*Query{"q1": {DML: &DML{Table: "t"}}}}
	eZero := &Entry{Key: "pkg.Svc.NeverResolved", Writes: map[string]*Query{"q2": {DML: &DML{Table: "t"}}}}
	h := &harness{
		entries: []*Entry{eRan, eZero},
		unwired: map[string]string{},
	}
	actions := []planAction{
		{Entry: eRan.Key},
		{Entry: eZero.Key},
	}
	res := &results{
		nodes: map[int]*rNode{0: {ID: 0, Parent: -1, Action: -1, Seed: "i0", Reach: true}},
		stats: map[int]map[string]any{
			0: {"runs": float64(5), "reach_runs": float64(5), "reach_ok": float64(5), "ok_wrote": float64(5)},
			1: {"runs": float64(0), "reach_runs": float64(0), "reach_ok": float64(0), "ok_wrote": float64(0)},
		},
		violCount: map[string]int{},
		reachViol: map[string]int{},
	}
	rep := buildReport(invs, sp, nil, actions, h, res, time.Second, time.Second, PolicyCfg{})
	if len(rep.Coverage) != 2 {
		t.Fatalf("Coverage len = %d, want 2: %+v", len(rep.Coverage), rep.Coverage)
	}
	foundZero := false
	for _, c := range rep.Coverage {
		if c.Entry == eZero.Key {
			foundZero = true
			if c.TotalRuns != 0 || c.OkRuns != 0 {
				t.Fatalf("expected 0/0 runs for %s, got %+v", eZero.Key, c)
			}
		}
	}
	if !foundZero {
		t.Fatalf("Coverage missing 0-run entry %s: %+v", eZero.Key, rep.Coverage)
	}
	var buf bytes.Buffer
	if err := FormatText(&buf, rep); err != nil {
		t.Fatalf("FormatText: %v", err)
	}
	txt := buf.String()
	if !strings.Contains(txt, "pkg.Svc.NeverResolved") || !strings.Contains(txt, "0/0 runs") {
		t.Fatalf("FormatText missing 0/0 runs line for zero-run entry:\n%s", txt)
	}
}

// TestRunCheckNoLegalFiltersPlanSeeds verifies that CheckOpts.NoLegal strips non-initial seeds
// before writing plan.json and running the harness.
func TestRunCheckNoLegalFiltersPlanSeeds(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a harness")
	}
	dir := filepath.Join("..", "..", "testdata", "toy")
	p, err := LoadProject(dir)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	a, err := Analyze(p)
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	work := t.TempDir()
	rep, err := RunCheck(a, CheckOpts{
		Engine:      "sqlite",
		InvFile:     filepath.Join(dir, "invariants.sql"),
		MaxRuns:     20000,
		MaxSeeds:    500,
		Workers:     2,
		Reach:       4,
		ReachMax:    50,
		ArgVariants: 8,
		NoLegal:     true,
		Keep:        true,
		Out:         work,
	})
	if err != nil {
		t.Fatalf("RunCheck(NoLegal): %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(work, "plan.json"))
	if err != nil {
		t.Fatalf("read plan.json: %v", err)
	}
	var pl plan
	if err := json.Unmarshal(raw, &pl); err != nil {
		t.Fatalf("unmarshal plan.json: %v", err)
	}
	if len(pl.Seeds) == 0 || len(pl.Seeds) != rep.Reachability.Initial {
		t.Fatalf("plan.Seeds len = %d, want initial count %d", len(pl.Seeds), rep.Reachability.Initial)
	}
	for _, s := range pl.Seeds {
		if !s.Initial {
			t.Fatalf("NoLegal plan.json still contained non-initial seed %q", s.Name)
		}
	}
	if rep.Summary.PreStates != rep.Reachability.Initial {
		t.Fatalf("Summary.PreStates = %d, want %d (initial only)", rep.Summary.PreStates, rep.Reachability.Initial)
	}
	if rep.HasInfraError() {
		t.Fatalf("unexpected infra errors: %+v %+v", rep.HarnessErrors, rep.SeedErrors)
	}
}
