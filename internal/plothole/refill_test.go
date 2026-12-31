package plothole

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const visitSchema = `CREATE TABLE city (id INTEGER PRIMARY KEY, status TEXT NOT NULL CHECK (status IN ('on', 'off')));
CREATE TABLE installer (id INTEGER PRIMARY KEY, city_id INTEGER NOT NULL REFERENCES city(id), kind TEXT NOT NULL CHECK (kind IN ('own', 'partner', 'ghost')));
CREATE TABLE visit (id INTEGER PRIMARY KEY, installer_id INTEGER NOT NULL REFERENCES installer(id), status TEXT NOT NULL CHECK (status IN ('open', 'done')));
`

// Register inserts installers, but sends a message first and that never works here. Visit, the call
// with the bug, needs an installer.
const visitService = `package shop

import (
	"context"
	"database/sql"
	"errors"
)

type Service struct{ DB *sql.DB }

func send() error { return errors.New("no message service") }

func (s *Service) Register(ctx context.Context, city int64) error {
	if err := send(); err != nil {
		return err
	}
	_, err := s.DB.ExecContext(ctx, "INSERT INTO installer (city_id, kind) VALUES (?, 'own')", city)
	return err
}

func (s *Service) Visit(ctx context.Context, installer int64) error {
	var id int64
	if err := s.DB.QueryRowContext(ctx, "SELECT id FROM installer WHERE id = ?", installer).Scan(&id); err != nil {
		return err
	}
	_, err := s.DB.ExecContext(ctx, "INSERT INTO visit (installer_id, status) VALUES (?, 'open')", id)
	return err
}

func (s *Service) Close(ctx context.Context, city int64) error {
	_, err := s.DB.ExecContext(ctx, "UPDATE city SET status = 'off' WHERE id = ?", city)
	return err
}
`

const visitRules = `-- name: one_open_visit
SELECT v.installer_id FROM city c JOIN installer i ON i.city_id = c.id JOIN visit v ON v.installer_id = i.id
WHERE v.status = 'open' GROUP BY v.installer_id HAVING count(*) > 1;

-- name: no_ghosts
SELECT id FROM installer WHERE kind = 'ghost';
`

func visitOpts(t *testing.T) CheckOpts {
	t.Helper()
	inv := filepath.Join(t.TempDir(), "inv.sql")
	if err := os.WriteFile(inv, []byte(visitRules), 0o644); err != nil {
		t.Fatal(err)
	}
	return CheckOpts{InvFile: inv, MaxRuns: 2000, MaxSeeds: 30, Reach: 4, ReachMax: 60, ArgVariants: 3, Workers: 2,
		Timeout: 2 * time.Minute, Synthesize: true, Policy: PolicyCfg{FailOn: []string{"reachable"}}}
}

func TestInserterThatNeverWorks(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	a := analyzeDir(t, rawModule(t, visitSchema, map[string]string{"shop/shop.go": visitService}))
	o := visitOpts(t)
	rep, err := RunCheck(a, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Violations) != 1 || rep.Violations[0].Invariant != "one_open_visit" || !rep.Violations[0].Reachable {
		t.Fatalf("violations = %+v", rep.Violations)
	}
	ex := rep.Violations[0].By[0].Examples[0]
	if ex.Seed != "filled: installer" || len(ex.Trace) == 0 { // the visit table is the code's to fill
		t.Errorf("reached from %q by %q", ex.Seed, ex.Trace)
	}
	if notes := strings.Join(rep.ContextNotes, "\n"); !strings.Contains(notes, "installer (shop.Service.Register never got that far)") {
		t.Errorf("the report does not say what was made up:\n%s", notes)
	}
	if h := findHold(t, rep.Holds, "no_ghosts"); h.Strength != "weak" || !slices.Contains(h.NeverEntries, "shop.Service.Register") {
		t.Errorf("Register never wrote, so nothing vouches for it: %+v", h)
	}
	alone := visitOpts(t)
	alone.Reach = 0 // no search: nothing to add to
	usual, err := RunCheck(a, alone)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Reachability.Initial != usual.Reachability.Initial+1 {
		t.Errorf("%d initial states, %d without the search: one is added, none replaced", rep.Reachability.Initial, usual.Reachability.Initial)
	}

	few := visitOpts(t)
	few.MaxRuns = 1 // cuts the seeds, but not the one the report says it starts from
	if rep, err = RunCheck(a, few); err != nil {
		t.Fatal(err)
	}
	if len(rep.Violations) != 1 || !rep.Violations[0].Reachable {
		t.Errorf("with few runs: violations = %+v", rep.Violations)
	}

	o.Synthesize = false
	if rep, err = RunCheck(a, o); err != nil {
		t.Fatal(err)
	}
	if w := strings.Join(rep.Warnings, "\n"); !strings.Contains(w, "no call created a row in installer") || strings.Contains(w, "row in city") {
		t.Errorf("without learning the report must warn about it: %q", w)
	}
}

// An installer that the code does create needs no made-up one.
func TestInserterThatWorks(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	works := strings.Replace(visitService, `errors.New("no message service")`, "errors.Join()", 1)
	rep, err := RunCheck(analyzeDir(t, rawModule(t, visitSchema, map[string]string{"shop/shop.go": works})), visitOpts(t))
	if err != nil {
		t.Fatal(err)
	}
	if notes := strings.Join(append(rep.ContextNotes, rep.Warnings...), "\n"); strings.Contains(notes, "no call created") {
		t.Errorf("notes:\n%s", notes)
	}
}

// A table that took no made-up row, but got one from a call once its parent was there, was checked.
// And a parent table created only to satisfy a foreign key of an empty child is not blamed either.
func TestRefillNotesGoByTheEnd(t *testing.T) {
	st := &states{
		entries: []*Entry{
			{Key: "shop.Service.Register", Writes: map[string]*Query{"Ins": {DML: []*DML{{Kind: "INSERT", Table: "installer"}}}}},
			{Key: "shop.Service.Visit", Writes: map[string]*Query{"Ins": {DML: []*DML{{Kind: "INSERT", Table: "visit"}}}}},
		},
	}
	r := &refill{
		st:     st,
		seed:   &Seed{Name: "filled: installer, visit"},
		filled: []string{"installer", "visit"},
		empty:  []string{"visit"},
		failed: []string{"bill"},
	}
	notes := strings.Join(r.notes(map[string]bool{"installer": true}), "\n")
	if strings.Contains(notes, "Register never got that far") {
		t.Errorf("notes blamed a working parent inserter:\n%s", notes)
	}
	if !strings.Contains(notes, "no call created a row in visit") || !strings.Contains(notes, "no call created a row in bill") {
		t.Errorf("notes:\n%s", notes)
	}
}

// runProbe with no jobs must not mark accepted arguments as already sent to the session.
func TestRunProbeEmptyDoesNotConsumeGrown(t *testing.T) {
	c := &candidate{}
	s := &synthEntry{accepted: []*candidate{c}, grown: map[*candidate]bool{}}
	y := &synthesizer{entries: []*synthEntry{s}}
	if err := y.runProbe("empty", nil); err != nil {
		t.Fatal(err)
	}
	if s.grown[c] {
		t.Fatalf("empty runProbe marked accepted candidate as grown")
	}
}

func TestInserterThatNeverWorksPostgres(t *testing.T) {
	if os.Getenv("PLOTHOLE_PG_DSN") == "" || testing.Short() {
		t.Skip("PLOTHOLE_PG_DSN not set")
	}
	service := strings.NewReplacer(`"database/sql"
	"errors"
`, `"errors"

	"github.com/jackc/pgx/v5/pgxpool"
`, "*sql.DB", "*pgxpool.Pool", "ExecContext", "Exec", "QueryRowContext", "QueryRow", "(?, 'own')", "($1, 'own')",
		"id = ?", "id = $1", "(?, 'open')", "($1, 'open')").Replace(visitService)
	a := analyzeDir(t, writeModule(t, "pg_patterns", "example.com/shop", map[string]string{
		"sqlc.yaml": `version: "2"
sql:
  - engine: "postgresql"
    queries: "db/queries.sql"
    schema: "db/schema.sql"
    gen: { go: { package: "db", out: "internal/db", sql_package: "pgx/v5" } }
`,
		"db/schema.sql":     strings.ReplaceAll(visitSchema, "id INTEGER PRIMARY KEY", "id BIGSERIAL PRIMARY KEY"),
		"db/queries.sql":    "-- name: One :one\nSELECT 1;\n",
		"internal/db/db.go": "// Code generated by sqlc. DO NOT EDIT.\npackage db\n",
		"shop/shop.go":      service,
	}))
	rep, err := RunCheck(a, visitOpts(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Violations) != 1 || !rep.Violations[0].Reachable || rep.Violations[0].By[0].Examples[0].Seed != "filled: installer" {
		t.Errorf("violations = %+v", rep.Violations)
	}
}

func fillVisits(t *testing.T, schema string, invs []*Invariant, tables ...string) (*sql.DB, []string) {
	t.Helper()
	s, db, err := LoadSchema([]string{schema})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	base := Seed{Name: "i0", Initial: true, Stmts: []string{"INSERT INTO city (id, status) VALUES (1, 'on')"}}
	seed, filled, err := (&SeedGen{S: s, Invs: invs, Now: "2026-01-01 00:00:00"}).fill(db, base, tables)
	if err != nil {
		t.Fatal(err)
	}
	if len(base.Stmts) != 1 || seed.Stmts[0] != base.Stmts[0] {
		t.Errorf("the state is not base and more: %q", seed.Stmts)
	}
	for _, stmt := range seed.Stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	return db, filled
}

// A promise is about rows that calls bring in: made-up ones stay out of its query, and a table that
// has no other kind of row stays empty.
func TestFillKeepsPromises(t *testing.T) {
	open := &Invariant{Name: "open_visit", SQL: "SELECT id FROM visit WHERE status = 'open'", Promise: true}
	count := func(db *sql.DB, q string) (n int) {
		if err := db.QueryRowContext(context.Background(), "SELECT count(*) FROM "+q).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	db, filled := fillVisits(t, visitSchema, []*Invariant{open}, "visit")
	if !slices.Equal(filled, []string{"installer", "visit"}) {
		t.Errorf("filled %q: a visit needs its installer", filled)
	}
	if count(db, "visit WHERE status = 'open'") != 0 || count(db, "visit") == 0 || count(db, "city") != 1 {
		t.Errorf("%d visits, %d of them open, in %d cities", count(db, "visit"), count(db, "visit WHERE status = 'open'"), count(db, "city"))
	}
	db, filled = fillVisits(t, strings.Replace(visitSchema, "('open', 'done')", "('open')", 1), []*Invariant{open}, "visit")
	if slices.Contains(filled, "visit") || count(db, "visit") != 0 {
		t.Errorf("filled %q, with %d open visits", filled, count(db, "visit"))
	}
}
