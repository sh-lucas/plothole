package plothole

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// An invariant whose query fails on a reached state says nothing about it. The rules below are the
// fixtures' own, which the code breaks, with a condition that fails at run time once the state they
// are about exists: they must be reported as not checked, never as holding.
func checkUnjudged(t *testing.T, a *Analysis, o CheckOpts, invariants string) {
	t.Helper()
	dir := t.TempDir()
	o.InvFile = filepath.Join(dir, "invariants.sql")
	if err := os.WriteFile(o.InvFile, []byte(invariants), 0o644); err != nil {
		t.Fatal(err)
	}
	o.MaxRuns, o.MaxSeeds, o.Reach, o.ReachMax, o.ArgVariants, o.Workers = 2000, 50, 5, 100, 4, 2
	o.Timeout, o.Policy = 60*time.Second, PolicyCfg{FailOn: []string{"reachable"}}
	rep, err := RunCheck(a, o)
	if err != nil {
		t.Fatalf("RunCheck: %v", err)
	}
	for _, h := range rep.Holds {
		if h.Invariant == "fails" {
			t.Errorf("a rule whose query failed is reported as holding: %+v", h)
		}
	}
	findHold(t, rep.Holds, "works") // the others are still judged
	if len(rep.Unjudged) != 1 || rep.Unjudged[0].Invariant != "fails" || rep.Unjudged[0].Err == "" {
		t.Fatalf("Unjudged = %+v, want the failing invariant with its error", rep.Unjudged)
	}
	if !rep.HasInfraError() {
		t.Error("HasInfraError() = false, so the run would exit 0")
	}
	var text, md bytes.Buffer
	if err := FormatText(&text, rep); err != nil {
		t.Fatal(err)
	}
	if err := FormatMarkdown(&md, rep); err != nil {
		t.Fatal(err)
	}
	for name, out := range map[string]string{"text": text.String(), "markdown": md.String()} {
		if !strings.Contains(out, "NOT CHECKED") {
			t.Errorf("%s report does not say the rule was not checked:\n%s", name, out)
		}
	}
}

func analyzeDir(t *testing.T, dir string) *Analysis {
	t.Helper()
	p, err := LoadProject(dir)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	a, err := Analyze(p)
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	return a
}

func TestFailingInvariantIsNotAHoldSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	a := analyzeDir(t, setupCoverSQLiteModule(t))
	seed := filepath.Join(t.TempDir(), "seed.sql")
	if err := os.WriteFile(seed, []byte("INSERT INTO job (id, status) VALUES (1, 'open');"), 0o644); err != nil {
		t.Fatal(err)
	}
	checkUnjudged(t, a, CheckOpts{SeedFiles: []string{seed}, OnlySeedFiles: true}, `
-- name: works
SELECT id FROM job WHERE status = 'nope';
-- name: fails
SELECT id FROM job WHERE status = 'done' AND json_extract(status, '$.x') IS NULL;
`)
}

func TestFailingInvariantIsNotAHoldPostgres(t *testing.T) {
	if testing.Short() || os.Getenv("PLOTHOLE_PG_DSN") == "" {
		t.Skip("needs PLOTHOLE_PG_DSN")
	}
	a := analyzeDir(t, setupCoverAndSeedsPGModule(t, ""))
	seed := filepath.Join(t.TempDir(), "seed.sql")
	if err := os.WriteFile(seed, []byte(`
INSERT INTO app_config (key, enabled) VALUES ('feature', TRUE);
INSERT INTO account (id, status, balance) VALUES (1, 'open', 100);`), 0o644); err != nil {
		t.Fatal(err)
	}
	checkUnjudged(t, a, CheckOpts{Engine: "postgres", Postgres: PostgresCfg{MaxWorkers: 2}, SeedFiles: []string{seed}, OnlySeedFiles: true}, `
-- name: works
SELECT id FROM account WHERE status = 'nope';
-- name: fails
SELECT id FROM account WHERE status = 'ready' AND status::int = 1;
`)
}

// seeds must show the states that check starts from, limits included.
func TestInspectSeedsShowsWhatCheckUses(t *testing.T) {
	a := analyzeDir(t, filepath.Join("..", "..", "testdata", "orders"))
	o := CheckOpts{InvFile: filepath.Join("..", "..", "testdata", "orders", "invariants.sql"), MaxSeeds: 3}
	spec, err := ParseSpec(o.InvFile)
	if err != nil {
		t.Fatal(err)
	}
	st, err := a.openStates(o, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	var out bytes.Buffer
	if err := InspectSeeds(&out, a, o); err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf(" kept %d ", len(st.seeds)); len(st.seeds) >= st.space.Legal || !strings.Contains(out.String(), want) {
		t.Fatalf("check keeps %d of %d legal states with max_seeds 3; seeds says:\n%s", len(st.seeds), st.space.Legal, out.String())
	}
}

// A call that holds a lock hides the state from the checker for a while. That says nothing about
// the invariants, so it is neither NOT CHECKED nor a harness error.
func TestLockedCheckIsNotAFailure(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	run := func(t *testing.T, dir, code, seed, inv string, o CheckOpts) *Report {
		t.Helper()
		tmp := t.TempDir()
		for p, s := range map[string]string{
			filepath.Join(dir, "svc", "locks.go"): code, filepath.Join(tmp, "seed.sql"): seed, filepath.Join(tmp, "inv.sql"): inv,
		} {
			if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		o.InvFile, o.SeedFiles, o.OnlySeedFiles = filepath.Join(tmp, "inv.sql"), []string{filepath.Join(tmp, "seed.sql")}, true
		o.MaxRuns, o.MaxSeeds, o.Reach, o.ReachMax, o.ArgVariants, o.Workers, o.Timeout = 2000, 50, 2, 20, 4, 2, time.Minute
		o.Entries = "Lock|Note"
		rep, err := RunCheck(analyzeDir(t, dir), o)
		if err != nil {
			t.Fatalf("RunCheck: %v", err)
		}
		if rep.Summary.Runs == 0 || rep.HasInfraError() {
			t.Errorf("runs=%d harness=%v unjudged=%v covers=%+v", rep.Summary.Runs, rep.HarnessErrors, rep.Unjudged, rep.Covers)
		}
		findHold(t, rep.Holds, "valid")
		return rep
	}
	t.Run("sqlite_transaction_left_open", func(t *testing.T) {
		run(t, setupCoverSQLiteModule(t), `package svc

import (
	"context"
	"database/sql"

	"example.com/covermod/internal/db"
)

func LockAndLeave(ctx context.Context, conn *sql.DB, id int64) error {
	c, err := conn.Conn(context.Background())
	if err != nil {
		return err
	}
	if _, err := c.ExecContext(context.Background(), "BEGIN EXCLUSIVE"); err != nil {
		return err
	}
	return db.New(c).SetJobStatus(context.Background(), "done", id)
}
`, "INSERT INTO job (id, status) VALUES (1, 'open');", `
-- name: valid
SELECT id FROM job WHERE status = 'nope';
-- cover: never
SELECT id FROM job WHERE status = 'archived';
`, CheckOpts{})
	})
	t.Run("postgres_table_locked_by_a_paused_call", func(t *testing.T) {
		if os.Getenv("PLOTHOLE_PG_DSN") == "" {
			t.Skip("needs PLOTHOLE_PG_DSN")
		}
		rep := run(t, setupCoverAndSeedsPGModule(t, ""), `package svc

import (
	"context"

	"example.com/pgcover/internal/db"
	"github.com/jackc/pgx/v5/pgxpool"
)

func LockAccounts(ctx context.Context, pool *pgxpool.Pool) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, "LOCK TABLE account IN ACCESS EXCLUSIVE MODE"); err != nil {
		return err
	}
	if err := db.New(tx).SetAccountStatus(ctx, "done", 1); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func Note(ctx context.Context, pool *pgxpool.Pool) error {
	q := db.New(pool)
	if err := q.AddAudit(ctx, "note"); err != nil {
		return err
	}
	_, err := q.GetAccount(ctx, 1)
	return err
}
`, "INSERT INTO account (id, status, balance) VALUES (1, 'open', 100);", `
-- name: valid
SELECT a.id FROM account a WHERE a.status = 'nope' OR EXISTS (SELECT 1 FROM audit_log WHERE note = 'nope');
`, CheckOpts{Engine: "postgres", Race: 10, LogTables: []string{"audit_log"}, Postgres: PostgresCfg{MaxWorkers: 2, IntraTxRaces: boolPtr(true), LockTimeout: "2s"}})
		if !slices.ContainsFunc(rep.Warnings, func(w string) bool { return strings.Contains(w, "held a lock") }) {
			t.Errorf("no warning about the skipped checks: %v (races %+v, coverage %+v)", rep.Warnings, rep.RaceStats, rep.Coverage)
		}
	})
}
