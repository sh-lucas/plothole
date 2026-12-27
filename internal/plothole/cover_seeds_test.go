package plothole

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseSpecCover(t *testing.T) {
	dir := t.TempDir()

	valid := filepath.Join(dir, "valid.sql")
	if err := os.WriteFile(valid, []byte(`
-- name: inv_a
-- Doc for inv_a.
SELECT id FROM orders WHERE status = 'broken';

-- name: inv_b
-- Doc for inv_b.
SELECT id FROM payments WHERE amount < 0;

-- cover: reached_shipped
-- Reach shipped status.
-- for: inv_a, inv_b
SELECT id FROM orders WHERE status = 'shipped';

-- cover: global_milestone
-- for: *
-- Global reachability check.
SELECT id FROM payments WHERE status = 'settled';

-- cover: implicit_table_cover
-- Applies implicitly via shared table orders.
SELECT id FROM orders WHERE status = 'paid';
`), 0o644); err != nil {
		t.Fatal(err)
	}

	spec, err := ParseSpec(valid)
	if err != nil {
		t.Fatalf("ParseSpec(valid): %v", err)
	}
	invs, covers := spec.Invariants, spec.Covers
	if len(invs) != 2 {
		t.Fatalf("got %d invs, want 2", len(invs))
	}
	if len(covers) != 3 {
		t.Fatalf("got %d covers, want 3", len(covers))
	}
	if covers[0].Name != "reached_shipped" || covers[0].Doc != "Reach shipped status." {
		t.Fatalf("cover[0] = %+v", covers[0])
	}
	if !slices.Equal(covers[0].For, []string{"inv_a", "inv_b"}) {
		t.Fatalf("cover[0].For = %v, want [inv_a inv_b]", covers[0].For)
	}
	if !slices.Equal(covers[0].Refs.Tables, []string{"orders"}) {
		t.Fatalf("cover[0].Refs.Tables = %v, want [orders]", covers[0].Refs.Tables)
	}
	if covers[1].Name != "global_milestone" || !slices.Equal(covers[1].For, []string{"*"}) || covers[1].Doc != "Global reachability check." {
		t.Fatalf("cover[1] = %+v", covers[1])
	}
	if covers[2].Name != "implicit_table_cover" || len(covers[2].For) != 0 {
		t.Fatalf("cover[2] = %+v", covers[2])
	}

	// ParseInvariants remains compatible and returns only invariants.
	invsOnly, err := ParseInvariants(valid)
	if err != nil || len(invsOnly) != 2 {
		t.Fatalf("ParseInvariants(valid) = %d, %v; want 2, nil", len(invsOnly), err)
	}

	errCases := []struct {
		name    string
		content string
		wantSub string
	}{
		{
			name: "empty_cover_name",
			content: `
-- name: inv_a
SELECT id FROM orders WHERE 1=0;
-- cover:
SELECT id FROM orders;
`,
			wantSub: "empty -- cover:",
		},
		{
			name: "duplicate_cover_name",
			content: `
-- name: inv_a
SELECT id FROM orders WHERE 1=0;
-- cover: dup
SELECT id FROM orders;
-- cover: dup
SELECT id FROM orders;
`,
			wantSub: "duplicate -- cover:",
		},
		{
			name: "cover_references_pre",
			content: `
-- name: inv_a
SELECT id FROM orders WHERE 1=0;
-- cover: bad_pre
SELECT o.id FROM orders o JOIN pre.orders p ON p.id = o.id;
`,
			wantSub: "pre.*",
		},
		{
			name: "unknown_for_target",
			content: `
-- name: inv_a
SELECT id FROM orders WHERE 1=0;
-- cover: bad_for
-- for: inv_a, does_not_exist
SELECT id FROM orders;
`,
			wantSub: "unknown invariant",
		},
		{
			name: "empty_for_directive",
			content: `
-- name: inv_a
SELECT id FROM orders WHERE 1=0;
-- cover: empty_for
-- for:   ,
SELECT id FROM orders;
`,
			wantSub: "empty -- for:",
		},
		{
			name: "empty_cover_sql",
			content: `
-- name: inv_a
SELECT id FROM orders WHERE 1=0;
-- cover: no_sql
-- just a comment
`,
			wantSub: "empty SQL",
		},
		{
			name: "only_cover_no_invariants",
			content: `
-- cover: alone
SELECT id FROM orders;
`,
			wantSub: "no `-- name:`",
		},
	}

	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, tc.name+".sql")
			if err := os.WriteFile(p, []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := ParseSpec(p)
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("ParseSpec(%s) err = %v, want substring %q", tc.name, err, tc.wantSub)
			}
		})
	}
}

func TestParseSpecLeaves(t *testing.T) {
	p := filepath.Join(t.TempDir(), "inv.sql")
	parse := func(src string) (*Spec, error) {
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		return ParseSpec(p)
	}
	spec, err := parse("-- leaves: open_offer\n-- Somebody answers.\n-- by: Service.Accept, Service.Decline\nSELECT id FROM offer WHERE status = 'open';\n")
	if err != nil {
		t.Fatal(err) // a file may hold promises only
	}
	l := spec.Leaves[0]
	if l.Name != "open_offer" || l.Doc != "Somebody answers." || !slices.Equal(l.By, []string{"Service.Accept", "Service.Decline"}) || !slices.Equal(l.Refs.Tables, []string{"offer"}) {
		t.Errorf("got %+v", l)
	}
	for src, want := range map[string]string{
		"-- leaves: a\n-- by:\nSELECT id FROM offer;":                              "empty -- by:",
		"-- leaves: a\nSELECT id FROM pre.offer;":                                  "cannot reference pre",
		"-- leaves: a\nSELECT id FROM offer;\n-- leaves: a\nSELECT id FROM offer;": "duplicate",
		"-- name: a\nSELECT id FROM offer;\n-- leaves: a\nSELECT id FROM offer;":   "conflicts",
	} {
		if _, err := parse(src); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", src, err, want)
		}
	}
}

func TestLoadSeedFilesAndSplitSQL(t *testing.T) {
	dir := t.TempDir()

	single := filepath.Join(dir, "base.sql")
	if err := os.WriteFile(single, []byte(`
-- Leading comment with ; semicolon
INSERT INTO cfg (k, v) VALUES ('a;b', 'it''s;ok');
/* nested /* block ; comment */ still comment */
INSERT INTO cfg (k, v) VALUES (E'escaped\';semi', $$dollar;quoted$$);
INSERT INTO cfg (k, v) VALUES ($tag$custom;tag$tag$, 'last') -- trailing comment without newline
`), 0o644); err != nil {
		t.Fatal(err)
	}

	seeds, err := LoadSeedFiles([]string{single})
	if err != nil {
		t.Fatalf("LoadSeedFiles(single): %v", err)
	}
	if len(seeds) != 1 {
		t.Fatalf("got %d seeds, want 1", len(seeds))
	}
	if seeds[0].Name != "file:base.sql" || !seeds[0].Initial {
		t.Fatalf("seed[0] = %+v", seeds[0])
	}
	if len(seeds[0].Stmts) != 3 {
		t.Fatalf("got %d stmts, want 3: %#v", len(seeds[0].Stmts), seeds[0].Stmts)
	}

	multi := filepath.Join(dir, "scenarios.sql")
	if err := os.WriteFile(multi, []byte(`
-- Preamble comment ignored
-- name: alpha
INSERT INTO t (id) VALUES (1);
INSERT INTO t (id) VALUES (2);

-- name: beta
INSERT INTO t (id) VALUES (3);
`), 0o644); err != nil {
		t.Fatal(err)
	}
	mseeds, err := LoadSeedFiles([]string{multi})
	if err != nil {
		t.Fatalf("LoadSeedFiles(multi): %v", err)
	}
	if len(mseeds) != 2 {
		t.Fatalf("got %d seeds, want 2", len(mseeds))
	}
	if mseeds[0].Name != "file:alpha" || len(mseeds[0].Stmts) != 2 || !mseeds[0].Initial {
		t.Fatalf("mseeds[0] = %+v", mseeds[0])
	}
	if mseeds[1].Name != "file:beta" || len(mseeds[1].Stmts) != 1 || !mseeds[1].Initial {
		t.Fatalf("mseeds[1] = %+v", mseeds[1])
	}

	errCases := []struct {
		name    string
		content string
		wantSub string
	}{
		{"empty", "-- only comments\n", "no SQL statements"},
		{"sql_before_name", "INSERT INTO t VALUES (1);\n-- name: a\nINSERT INTO t VALUES (2);\n", "before first -- name:"},
		{"empty_name", "-- name:\nINSERT INTO t VALUES (1);\n", "empty -- name:"},
		{"dup_name", "-- name: x\nINSERT INTO t VALUES (1);\n-- name: x\nINSERT INTO t VALUES (2);\n", "duplicate seed name"},
		{"empty_block", "-- name: x\n-- comment only\n", "no SQL statements"},
	}
	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, tc.name+".sql")
			if err := os.WriteFile(p, []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := LoadSeedFiles([]string{p})
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("LoadSeedFiles(%s) err = %v, want %q", tc.name, err, tc.wantSub)
			}
		})
	}
}

func TestConfigSeedsAndUncoveredPolicy(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "plothole.yaml")
	if err := os.WriteFile(cfgPath, []byte(`version: 1
module: .
invariants: invariants.sql
seeds:
  files:
    - seeds/init.sql
  only_files: true
policy:
  fail_on:
    - reachable
    - uncovered
  ignore:
    - some_cover
`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	wantSeed := filepath.Join(dir, "seeds", "init.sql")
	if !slices.Equal(cfg.Seeds.Files, []string{wantSeed}) {
		t.Fatalf("Seeds.Files = %v, want [%s]", cfg.Seeds.Files, wantSeed)
	}
	if !cfg.Seeds.OnlyFiles {
		t.Fatalf("Seeds.OnlyFiles = false, want true")
	}
	opts := cfg.CheckOpts()
	if !opts.OnlySeedFiles || !slices.Equal(opts.SeedFiles, []string{wantSeed}) {
		t.Fatalf("CheckOpts seed fields = %v, %v", opts.OnlySeedFiles, opts.SeedFiles)
	}

	badCfg := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(badCfg, []byte("version: 1\nseeds:\n  files:\n    - \"\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(badCfg); err == nil || !strings.Contains(err.Error(), "seeds.files[0]") {
		t.Fatalf("expected empty seeds.files error, got %v", err)
	}
}

func setupCoverSQLiteModule(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	copyModuleDeps(t, filepath.Join("..", "..", "testdata", "orders"), dir, "example.com/covermod")

	files := map[string]string{
		"sqlc.yaml": `version: "2"
sql:
  - engine: "sqlite"
    queries: "db/queries.sql"
    schema: "db/schema.sql"
    gen: { go: { package: "db", out: "internal/db" } }
`,
		"db/schema.sql": `
CREATE TABLE job (
	id INTEGER PRIMARY KEY,
	status TEXT NOT NULL CHECK (status IN ('open', 'running', 'done', 'archived'))
);
CREATE TABLE audit_item (
	id INTEGER PRIMARY KEY,
	state TEXT NOT NULL CHECK (state IN ('draft', 'locked'))
);
`,
		"db/queries.sql": `
-- name: GetJob :one
SELECT id, status FROM job WHERE id = ?;

-- name: SetJobStatus :exec
UPDATE job SET status = ? WHERE id = ?;

-- name: GetAuditItem :one
SELECT id, state FROM audit_item WHERE id = ?;

-- name: SetAuditState :exec
UPDATE audit_item SET state = ? WHERE id = ?;
`,
		"internal/db/db.go": `// Code generated by sqlc. DO NOT EDIT.
package db

import (
	"context"
	"database/sql"
)

type DBTX interface {
	ExecContext(context.Context, string, ...interface{}) (sql.Result, error)
	QueryRowContext(context.Context, string, ...interface{}) *sql.Row
}

type Queries struct{ db DBTX }

func New(db DBTX) *Queries { return &Queries{db: db} }
`,
		"internal/db/queries.sql.go": `// Code generated by sqlc. DO NOT EDIT.
package db

import "context"

type Job struct {
	ID     int64
	Status string
}

type AuditItem struct {
	ID    int64
	State string
}

func (q *Queries) GetJob(ctx context.Context, id int64) (Job, error) {
	var j Job
	err := q.db.QueryRowContext(ctx, "-- name: GetJob :one\nSELECT id, status FROM job WHERE id = ?", id).Scan(&j.ID, &j.Status)
	return j, err
}

func (q *Queries) SetJobStatus(ctx context.Context, status string, id int64) error {
	_, err := q.db.ExecContext(ctx, "-- name: SetJobStatus :exec\nUPDATE job SET status = ? WHERE id = ?", status, id)
	return err
}

func (q *Queries) GetAuditItem(ctx context.Context, id int64) (AuditItem, error) {
	var a AuditItem
	err := q.db.QueryRowContext(ctx, "-- name: GetAuditItem :one\nSELECT id, state FROM audit_item WHERE id = ?", id).Scan(&a.ID, &a.State)
	return a, err
}

func (q *Queries) SetAuditState(ctx context.Context, state string, id int64) error {
	_, err := q.db.ExecContext(ctx, "-- name: SetAuditState :exec\nUPDATE audit_item SET state = ? WHERE id = ?", state, id)
	return err
}
`,
		"svc/svc.go": `package svc

import (
	"context"
	"database/sql"
	"errors"

	"example.com/covermod/internal/db"
)

type Service struct {
	db *sql.DB
	q  *db.Queries
}

func NewService(d *sql.DB) *Service {
	return &Service{db: d, q: db.New(d)}
}

func (s *Service) Start(ctx context.Context, id int64) error {
	j, err := s.q.GetJob(ctx, id)
	if err != nil {
		return err
	}
	if j.Status != "open" {
		return errors.New("not open")
	}
	return s.q.SetJobStatus(ctx, "running", id)
}

func (s *Service) Finish(ctx context.Context, id int64) error {
	j, err := s.q.GetJob(ctx, id)
	if err != nil {
		return err
	}
	if j.Status != "running" {
		return errors.New("not running")
	}
	return s.q.SetJobStatus(ctx, "done", id)
}

func (s *Service) LockAudit(ctx context.Context, id int64) error {
	a, err := s.q.GetAuditItem(ctx, id)
	if err != nil {
		return err
	}
	if a.State != "draft" {
		return errors.New("not draft")
	}
	return s.q.SetAuditState(ctx, "locked", id)
}
`,
	}
	for rel, content := range files {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func findHold(t *testing.T, holds []ReportHold, name string) ReportHold {
	t.Helper()
	for _, h := range holds {
		if h.Invariant == name {
			return h
		}
	}
	t.Fatalf("hold %q not found in %+v", name, holds)
	return ReportHold{}
}

func findCover(t *testing.T, covers []ReportCover, name string) ReportCover {
	t.Helper()
	for _, c := range covers {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("cover %q not found in %+v", name, covers)
	return ReportCover{}
}

func TestCoverQueriesSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}
	dir := setupCoverSQLiteModule(t)
	p, err := LoadProject(dir)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	a, err := Analyze(p)
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}

	// Base seed ensuring both job(open) and audit_item(draft) start as reachable initial states.
	seedPath := filepath.Join(dir, "seed.sql")
	if err := os.WriteFile(seedPath, []byte(`
INSERT INTO job (id, status) VALUES (1, 'open');
INSERT INTO audit_item (id, state) VALUES (1, 'draft');
`), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("covered_keeps_strong_hold", func(t *testing.T) {
		invPath := filepath.Join(dir, "inv_covered.sql")
		if err := os.WriteFile(invPath, []byte(`
-- name: job_valid
-- Job status is always known.
SELECT id FROM job WHERE status NOT IN ('open', 'running', 'done', 'archived');

-- name: audit_valid
-- Audit state is always known.
SELECT id FROM audit_item WHERE state NOT IN ('draft', 'locked');

-- cover: reached_done
-- Reaches done state via Start -> Finish.
SELECT id FROM job WHERE status = 'done';
`), 0o644); err != nil {
			t.Fatal(err)
		}
		rep, err := RunCheck(a, CheckOpts{
			InvFile:       invPath,
			SeedFiles:     []string{seedPath},
			OnlySeedFiles: true,
			MaxRuns:       2000,
			MaxSeeds:      50,
			Reach:         5,
			ReachMax:      100,
			NoLegal:       true,
			ArgVariants:   4,
			Workers:       2,
			Timeout:       30 * time.Second,
			Policy:        PolicyCfg{FailOn: []string{"reachable", "uncovered"}},
		})
		if err != nil {
			t.Fatalf("RunCheck: %v", err)
		}
		if rep.Failed || rep.HasInfraError() {
			t.Fatalf("expected pass, got failed=%v reasons=%v infra=%v", rep.Failed, rep.FailReasons, rep.HarnessErrors)
		}
		c := findCover(t, rep.Covers, "reached_done")
		if !c.Covered {
			t.Fatalf("expected reached_done to be covered, got %+v", c)
		}
		if len(c.Trace) < 2 || c.Seed != "file:seed.sql" || len(c.Rows) == 0 {
			t.Fatalf("unexpected cover trace/rows: %+v", c)
		}
		if h := findHold(t, rep.Holds, "job_valid"); h.Strength != "strong" {
			t.Fatalf("expected job_valid strong hold, got %+v", h)
		}
		var txt bytes.Buffer
		if err := FormatText(&txt, rep); err != nil {
			t.Fatal(err)
		}
		out := txt.String()
		if !strings.Contains(out, "COVER\n") || !strings.Contains(out, "COVERED") || !strings.Contains(out, "reached_done") || !strings.Contains(out, "state:") {
			t.Fatalf("FormatText missing COVER section:\n%s", out)
		}
	})

	t.Run("uncovered_demotes_scoped_invariants_and_policy", func(t *testing.T) {
		invPath := filepath.Join(dir, "inv_uncovered.sql")
		if err := os.WriteFile(invPath, []byte(`
-- name: job_valid
SELECT id FROM job WHERE status NOT IN ('open', 'running', 'done', 'archived');

-- name: audit_valid
SELECT id FROM audit_item WHERE state NOT IN ('draft', 'locked');

-- cover: reached_archived
-- Never reached; shares table job with job_valid only.
SELECT id FROM job WHERE status = 'archived';
`), 0o644); err != nil {
			t.Fatal(err)
		}
		rep, err := RunCheck(a, CheckOpts{
			InvFile:       invPath,
			SeedFiles:     []string{seedPath},
			OnlySeedFiles: true,
			MaxRuns:       2000,
			MaxSeeds:      50,
			Reach:         5,
			ReachMax:      100,
			NoLegal:       true,
			ArgVariants:   4,
			Workers:       2,
			Timeout:       30 * time.Second,
			Policy:        PolicyCfg{FailOn: []string{"reachable", "uncovered"}},
		})
		if err != nil {
			t.Fatalf("RunCheck: %v", err)
		}
		c := findCover(t, rep.Covers, "reached_archived")
		if c.Covered || c.Ignored {
			t.Fatalf("expected uncovered & not ignored, got %+v", c)
		}
		hj := findHold(t, rep.Holds, "job_valid")
		if hj.Strength != "weak" || !slices.Equal(hj.UncoveredCovers, []string{"reached_archived"}) {
			t.Fatalf("expected job_valid weak due to reached_archived, got %+v", hj)
		}
		if !slices.Contains(hj.Reasons, "cover reached_archived not reached") {
			t.Fatalf("job_valid reasons missing cover message: %v", hj.Reasons)
		}
		ha := findHold(t, rep.Holds, "audit_valid")
		if ha.Strength != "strong" || len(ha.UncoveredCovers) != 0 {
			t.Fatalf("disjoint invariant audit_valid must stay strong, got %+v", ha)
		}
		if !rep.Failed || !slices.Contains(rep.FailReasons, "uncovered property: reached_archived") {
			t.Fatalf("expected fail_on uncovered failure, got failed=%v reasons=%v", rep.Failed, rep.FailReasons)
		}

		// With policy.ignore: [reached_archived], hold stays strong, policy passes, and no unknown-invariant warning.
		repIgn, err := RunCheck(a, CheckOpts{
			InvFile:       invPath,
			SeedFiles:     []string{seedPath},
			OnlySeedFiles: true,
			MaxRuns:       2000,
			MaxSeeds:      50,
			Reach:         5,
			ReachMax:      100,
			NoLegal:       true,
			ArgVariants:   4,
			Workers:       2,
			Timeout:       30 * time.Second,
			Policy:        PolicyCfg{FailOn: []string{"reachable", "uncovered"}, Ignore: []string{"reached_archived"}},
		})
		if err != nil {
			t.Fatalf("RunCheck(ignore): %v", err)
		}
		if repIgn.Failed {
			t.Fatalf("expected ignored cover to pass, got %v", repIgn.FailReasons)
		}
		if !findCover(t, repIgn.Covers, "reached_archived").Ignored {
			t.Fatalf("expected Ignored=true on cover")
		}
		if h := findHold(t, repIgn.Holds, "job_valid"); h.Strength != "strong" {
			t.Fatalf("expected ignored cover not to weaken hold, got %+v", h)
		}
		for _, w := range repIgn.Warnings {
			if strings.Contains(w, "reached_archived") {
				t.Fatalf("unexpected unknown-invariant warning for ignored cover: %s", w)
			}
		}

		// Explicit -- for: binds cover to audit_valid instead of job_valid.
		invForPath := filepath.Join(dir, "inv_for.sql")
		if err := os.WriteFile(invForPath, []byte(`
-- name: job_valid
SELECT id FROM job WHERE status NOT IN ('open', 'running', 'done', 'archived');

-- name: audit_valid
SELECT id FROM audit_item WHERE state NOT IN ('draft', 'locked');

-- cover: explicit_audit_cover
-- for: audit_valid
SELECT id FROM job WHERE status = 'archived';
`), 0o644); err != nil {
			t.Fatal(err)
		}
		repFor, err := RunCheck(a, CheckOpts{
			InvFile:       invForPath,
			SeedFiles:     []string{seedPath},
			OnlySeedFiles: true,
			MaxRuns:       2000,
			MaxSeeds:      50,
			Reach:         5,
			ReachMax:      100,
			NoLegal:       true,
			ArgVariants:   4,
			Workers:       2,
			Timeout:       30 * time.Second,
			Policy:        PolicyCfg{FailOn: []string{"reachable"}},
		})
		if err != nil {
			t.Fatalf("RunCheck(for): %v", err)
		}
		if h := findHold(t, repFor.Holds, "job_valid"); h.Strength != "strong" {
			t.Fatalf("job_valid should remain strong when -- for: only targets audit_valid, got %+v", h)
		}
		if h := findHold(t, repFor.Holds, "audit_valid"); h.Strength != "weak" || !slices.Equal(h.UncoveredCovers, []string{"explicit_audit_cover"}) {
			t.Fatalf("audit_valid should be weak via -- for:, got %+v", h)
		}
	})

	t.Run("invalid_cover_sql_is_infra_error", func(t *testing.T) {
		invPath := filepath.Join(dir, "inv_broken_cover.sql")
		if err := os.WriteFile(invPath, []byte(`
-- name: job_valid
SELECT id FROM job WHERE status NOT IN ('open', 'running', 'done', 'archived');

-- cover: broken_query
SELECT no_such_col FROM no_such_table;
`), 0o644); err != nil {
			t.Fatal(err)
		}
		rep, err := RunCheck(a, CheckOpts{
			InvFile:       invPath,
			SeedFiles:     []string{seedPath},
			OnlySeedFiles: true,
			MaxRuns:       2000,
			MaxSeeds:      50,
			Reach:         3,
			ReachMax:      50,
			NoLegal:       true,
			ArgVariants:   4,
			Workers:       2,
			Timeout:       30 * time.Second,
			Policy:        PolicyCfg{FailOn: []string{"reachable"}},
		})
		if err != nil {
			t.Fatalf("RunCheck: %v", err)
		}
		c := findCover(t, rep.Covers, "broken_query")
		if c.Err == "" {
			t.Fatalf("expected SQL error on broken_query cover, got %+v", c)
		}
		if !rep.HasInfraError() || len(rep.HarnessErrors) == 0 {
			t.Fatalf("expected HasInfraError()=true and HarnessErrors, got %+v", rep.HarnessErrors)
		}
	})
}

func setupSeedPreservationSQLiteModule(t *testing.T, withHook string) string {
	t.Helper()
	dir := t.TempDir()
	copyModuleDeps(t, filepath.Join("..", "..", "testdata", "orders"), dir, "example.com/seedmod")

	files := map[string]string{
		"sqlc.yaml": `version: "2"
sql:
  - engine: "sqlite"
    queries: "db/queries.sql"
    schema: "db/schema.sql"
    gen: { go: { package: "db", out: "internal/db" } }
`,
		"db/schema.sql": `
CREATE TABLE app_config (
	key TEXT PRIMARY KEY,
	enabled INTEGER NOT NULL
);
CREATE TABLE account (
	id INTEGER PRIMARY KEY,
	status TEXT NOT NULL CHECK (status IN ('open', 'ready', 'done')),
	balance INTEGER NOT NULL
);
CREATE TABLE audit_log (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	note TEXT NOT NULL
);
`,
		"db/queries.sql": `
-- name: GetConfig :one
SELECT enabled FROM app_config WHERE key = ?;

-- name: GetAccount :one
SELECT id, status, balance FROM account WHERE id = ?;

-- name: SetAccountStatus :exec
UPDATE account SET status = ? WHERE id = ?;

-- name: SetAccountBalance :exec
UPDATE account SET balance = balance - ? WHERE id = ?;

-- name: AddAudit :exec
INSERT INTO audit_log (note) VALUES (?);
`,
		"internal/db/db.go": `// Code generated by sqlc. DO NOT EDIT.
package db

import (
	"context"
	"database/sql"
)

type DBTX interface {
	ExecContext(context.Context, string, ...interface{}) (sql.Result, error)
	QueryRowContext(context.Context, string, ...interface{}) *sql.Row
}

type Queries struct{ db DBTX }

func New(db DBTX) *Queries { return &Queries{db: db} }
`,
		"internal/db/queries.sql.go": `// Code generated by sqlc. DO NOT EDIT.
package db

import "context"

type Account struct {
	ID      int64
	Status  string
	Balance int64
}

func (q *Queries) GetConfig(ctx context.Context, key string) (int64, error) {
	var en int64
	err := q.db.QueryRowContext(ctx, "-- name: GetConfig :one\nSELECT enabled FROM app_config WHERE key = ?", key).Scan(&en)
	return en, err
}

func (q *Queries) GetAccount(ctx context.Context, id int64) (Account, error) {
	var a Account
	err := q.db.QueryRowContext(ctx, "-- name: GetAccount :one\nSELECT id, status, balance FROM account WHERE id = ?", id).Scan(&a.ID, &a.Status, &a.Balance)
	return a, err
}

func (q *Queries) SetAccountStatus(ctx context.Context, status string, id int64) error {
	_, err := q.db.ExecContext(ctx, "-- name: SetAccountStatus :exec\nUPDATE account SET status = ? WHERE id = ?", status, id)
	return err
}

func (q *Queries) SetAccountBalance(ctx context.Context, delta int64, id int64) error {
	_, err := q.db.ExecContext(ctx, "-- name: SetAccountBalance :exec\nUPDATE account SET balance = balance - ? WHERE id = ?", delta, id)
	return err
}

func (q *Queries) AddAudit(ctx context.Context, note string) error {
	_, err := q.db.ExecContext(ctx, "-- name: AddAudit :exec\nINSERT INTO audit_log (note) VALUES (?)", note)
	return err
}
`,
		"svc/svc.go": `package svc

import (
	"context"
	"database/sql"
	"errors"

	"example.com/seedmod/internal/db"
)

type Service struct {
	db *sql.DB
	q  *db.Queries
}

func NewService(d *sql.DB) *Service {
	return &Service{db: d, q: db.New(d)}
}

func (s *Service) requireEnabled(ctx context.Context) error {
	en, err := s.q.GetConfig(ctx, "feature")
	if err != nil || en != 1 {
		return errors.New("feature disabled")
	}
	return nil
}

// Prepare moves open -> ready and always appends to audit_log (non-idempotent on repeat).
// Requires non-cone table app_config.enabled == 1.
func (s *Service) Prepare(ctx context.Context, id int64) error {
	if err := s.requireEnabled(ctx); err != nil {
		return err
	}
	a, err := s.q.GetAccount(ctx, id)
	if err != nil {
		return err
	}
	if a.Status == "open" {
		if err := s.q.SetAccountStatus(ctx, "ready", id); err != nil {
			return err
		}
	}
	return s.q.AddAudit(ctx, "prepared")
}

// Complete moves ready -> done. Requires app_config.enabled == 1.
func (s *Service) Complete(ctx context.Context, id int64) error {
	if err := s.requireEnabled(ctx); err != nil {
		return err
	}
	a, err := s.q.GetAccount(ctx, id)
	if err != nil {
		return err
	}
	if a.Status != "ready" {
		return errors.New("not ready")
	}
	return s.q.SetAccountStatus(ctx, "done", id)
}

// Withdraw has a TOCTOU race when interleaved on balance=100, and requires app_config.enabled == 1.
func (s *Service) Withdraw(ctx context.Context, id int64) error {
	if err := s.requireEnabled(ctx); err != nil {
		return err
	}
	a, err := s.q.GetAccount(ctx, id)
	if err != nil {
		return err
	}
	if a.Balance < 100 {
		return errors.New("insufficient balance")
	}
	return s.q.SetAccountBalance(ctx, 100, id)
}
`,
		"invariants.sql": `
-- name: non_negative_balance
-- Account balance must never go negative.
SELECT id FROM account WHERE balance < 0;

-- cover: reached_done
-- Reached done via Prepare -> Complete (requires preserved app_config).
SELECT id FROM account WHERE status = 'done';
`,
	}
	if withHook != "" {
		files["svc/plothole_seed.go"] = withHook
	}
	for rel, content := range files {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestSeedFilesAndOnlyFilesSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}
	dir := setupSeedPreservationSQLiteModule(t, "")
	p, err := LoadProject(dir)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	a, err := Analyze(p)
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}

	// Single seed file populating non-cone app_config(enabled=1) + cone account(open, 100).
	singleSeed := filepath.Join(dir, "base.sql")
	if err := os.WriteFile(singleSeed, []byte(`
INSERT INTO app_config (key, enabled) VALUES ('feature', 1);
INSERT INTO account (id, status, balance) VALUES (1, 'open', 100);
`), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := RunCheck(a, CheckOpts{
		InvFile:        filepath.Join(dir, "invariants.sql"),
		SeedFiles:      []string{singleSeed},
		OnlySeedFiles:  true,
		MaxRuns:        2000,
		MaxSeeds:       50,
		Reach:          5,
		ReachMax:       100,
		Race:           10,
		NoLegal:        true,
		ArgVariants:    4,
		Workers:        2,
		Timeout:        30 * time.Second,
		Checks:         ChecksCfg{Idempotency: []string{`^svc\.Service\.Prepare$`}},
		NumericBuckets: map[string][]float64{"account.balance": {0, 100}},
		Policy:         PolicyCfg{FailOn: []string{"reachable", "race", "idempotency", "uncovered"}},
	})
	if err != nil {
		t.Fatalf("RunCheck(singleSeed): %v", err)
	}
	if rep.HasInfraError() {
		t.Fatalf("unexpected infra errors: harness=%v seed=%v", rep.HarnessErrors, rep.SeedErrors)
	}
	if rep.Scope.Legal != 0 || rep.Scope.Candidates != 0 {
		t.Fatalf("OnlySeedFiles should skip synthetic SeedGen, got legal=%d cand=%d", rep.Scope.Legal, rep.Scope.Candidates)
	}
	if rep.Reachability.Initial != 1 {
		t.Fatalf("Reachability.Initial = %d, want 1", rep.Reachability.Initial)
	}
	// 1. Non-cone app_config preserved across expand (Prepare -> Complete reaches cover).
	c := findCover(t, rep.Covers, "reached_done")
	if !c.Covered || c.Seed != "file:base.sql" {
		t.Fatalf("expected reached_done covered from file:base.sql, got %+v", c)
	}
	// 2. Non-cone app_config preserved across runIdem (Prepare mutates audit_log on repeat).
	if len(rep.Idempotency) == 0 {
		t.Fatalf("expected Prepare idempotency failure (proving app_config preserved in runIdem), got none")
	}
	// 3. Non-cone app_config preserved across runPair (Withdraw || Withdraw causes race on balance=100).
	if len(rep.Races) == 0 {
		t.Fatalf("expected Withdraw || Withdraw race (proving app_config preserved in runPair), got none")
	}

	// Named -- name: blocks seed file: two seeds with IDENTICAL cone state (account open/100)
	// differing only in non-cone app_config (disabled vs enabled). Both must load and enabled must reach cover!
	namedSeed := filepath.Join(dir, "named.sql")
	if err := os.WriteFile(namedSeed, []byte(`
-- name: disabled_cfg
INSERT INTO app_config (key, enabled) VALUES ('feature', 0);
INSERT INTO account (id, status, balance) VALUES (1, 'open', 100);

-- name: enabled_cfg
INSERT INTO app_config (key, enabled) VALUES ('feature', 1);
INSERT INTO account (id, status, balance) VALUES (1, 'open', 100);
`), 0o644); err != nil {
		t.Fatal(err)
	}
	repNamed, err := RunCheck(a, CheckOpts{
		InvFile:       filepath.Join(dir, "invariants.sql"),
		SeedFiles:     []string{namedSeed},
		OnlySeedFiles: true,
		MaxRuns:       2000,
		MaxSeeds:      50,
		Reach:         5,
		ReachMax:      100,
		NoLegal:       true,
		ArgVariants:   4,
		Workers:       2,
		Timeout:       30 * time.Second,
		Policy:        PolicyCfg{FailOn: []string{"reachable", "uncovered"}},
	})
	if err != nil {
		t.Fatalf("RunCheck(namedSeed): %v", err)
	}
	if repNamed.Reachability.Initial != 2 {
		t.Fatalf("Reachability.Initial = %d, want 2", repNamed.Reachability.Initial)
	}
	cn := findCover(t, repNamed.Covers, "reached_done")
	if !cn.Covered || cn.Seed != "file:enabled_cfg" {
		t.Fatalf("expected reached_done covered from file:enabled_cfg, got %+v", cn)
	}
}

func TestPlotholeSeedHookSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}

	t.Run("hook_seeds_real_state_with_only_files", func(t *testing.T) {
		hookSrc := `//go:build plothole

package svc

import (
	"context"
	"database/sql"
)

func PlotholeSeed(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, "INSERT INTO app_config (key, enabled) VALUES ('feature', 1)"); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, "INSERT INTO account (id, status, balance) VALUES (1, 'open', 100)")
	return err
}
`
		dir := setupSeedPreservationSQLiteModule(t, hookSrc)
		p, err := LoadProject(dir)
		if err != nil {
			t.Fatalf("LoadProject: %v", err)
		}
		a, err := Analyze(p)
		if err != nil {
			t.Fatalf("Analyze: %v", err)
		}
		rep, err := RunCheck(a, CheckOpts{
			InvFile:       filepath.Join(dir, "invariants.sql"),
			OnlySeedFiles: true, // NO seeds.files, only PlotholeSeed hook!
			MaxRuns:       2000,
			MaxSeeds:      50,
			Reach:         5,
			ReachMax:      100,
			NoLegal:       true,
			ArgVariants:   4,
			Workers:       2,
			Timeout:       30 * time.Second,
			Policy:        PolicyCfg{FailOn: []string{"reachable", "uncovered"}},
		})
		if err != nil {
			t.Fatalf("RunCheck(hook): %v", err)
		}
		if rep.HasInfraError() || rep.Failed {
			t.Fatalf("expected pass, got failed=%v reasons=%v seedErrs=%v harnessErrs=%v",
				rep.Failed, rep.FailReasons, rep.SeedErrors, rep.HarnessErrors)
		}
		c := findCover(t, rep.Covers, "reached_done")
		if !c.Covered || c.Seed != "hook:svc" {
			t.Fatalf("expected reached_done covered from hook:svc, got %+v", c)
		}
	})

	t.Run("hook_error_propagates_as_seed_error", func(t *testing.T) {
		hookSrc := `//go:build plothole

package svc

import (
	"database/sql"
	"errors"
)

func PlotholeSeed(db *sql.DB) error {
	return errors.New("seed boom")
}
`
		dir := setupSeedPreservationSQLiteModule(t, hookSrc)
		p, err := LoadProject(dir)
		if err != nil {
			t.Fatalf("LoadProject: %v", err)
		}
		a, err := Analyze(p)
		if err != nil {
			t.Fatalf("Analyze: %v", err)
		}
		rep, err := RunCheck(a, CheckOpts{
			InvFile:       filepath.Join(dir, "invariants.sql"),
			OnlySeedFiles: true,
			MaxRuns:       1000,
			MaxSeeds:      50,
			Reach:         3,
			ReachMax:      50,
			NoLegal:       true,
			ArgVariants:   4,
			Workers:       1,
			Timeout:       30 * time.Second,
			Policy:        PolicyCfg{FailOn: []string{"reachable"}},
		})
		if err != nil {
			t.Fatalf("RunCheck(hookErr): %v", err)
		}
		if !rep.HasInfraError() || len(rep.SeedErrors) == 0 || !strings.Contains(rep.SeedErrors[0], "seed boom") {
			t.Fatalf("expected SeedErrors containing 'seed boom', got %v", rep.SeedErrors)
		}
	})

	t.Run("hook_uncommitted_tx_reports_seed_error", func(t *testing.T) {
		hookSrc := `//go:build plothole

package svc

import (
	"context"
	"database/sql"
)

func PlotholeSeed(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO account (id, status, balance) VALUES (1, 'open', 100)")
	return err // forgot tx.Commit()
}
`
		dir := setupSeedPreservationSQLiteModule(t, hookSrc)
		p, err := LoadProject(dir)
		if err != nil {
			t.Fatalf("LoadProject: %v", err)
		}
		a, err := Analyze(p)
		if err != nil {
			t.Fatalf("Analyze: %v", err)
		}
		rep, err := RunCheck(a, CheckOpts{
			InvFile:       filepath.Join(dir, "invariants.sql"),
			OnlySeedFiles: true,
			MaxRuns:       1000,
			MaxSeeds:      50,
			Reach:         3,
			ReachMax:      50,
			NoLegal:       true,
			ArgVariants:   4,
			Workers:       1,
			Timeout:       30 * time.Second,
			Policy:        PolicyCfg{FailOn: []string{"reachable"}},
		})
		if err != nil {
			t.Fatalf("RunCheck(hookUncommitted): %v", err)
		}
		if !rep.HasInfraError() || len(rep.SeedErrors) == 0 || !strings.Contains(rep.SeedErrors[0], "missing Commit") {
			t.Fatalf("expected SeedErrors containing 'missing Commit', got %v", rep.SeedErrors)
		}
	})

	t.Run("seed_at_max_rows_can_still_grow", func(t *testing.T) {
		dir := t.TempDir()
		copyModuleDeps(t, filepath.Join("..", "..", "testdata", "orders"), dir, "example.com/growseed")
		files := map[string]string{
			"sqlc.yaml": `version: "2"
sql:
  - engine: "sqlite"
    queries: "db/queries.sql"
    schema: "db/schema.sql"
    gen: { go: { package: "db", out: "internal/db" } }
`,
			"db/schema.sql": `CREATE TABLE orders (id INTEGER PRIMARY KEY AUTOINCREMENT, status TEXT NOT NULL);`,
			"db/queries.sql": `
-- name: InsertOrder :exec
INSERT INTO orders (status) VALUES (?);

-- name: CloseOrder :exec
UPDATE orders SET status = 'closed' WHERE id = ?;
`,
			"internal/db/db.go": `// Code generated by sqlc. DO NOT EDIT.
package db

import (
	"context"
	"database/sql"
)

type Queries struct{ db *sql.DB }
func New(db *sql.DB) *Queries { return &Queries{db: db} }
func (q *Queries) InsertOrder(ctx context.Context, status string) error {
	_, err := q.db.ExecContext(ctx, "INSERT INTO orders (status) VALUES (?)", status)
	return err
}
func (q *Queries) CloseOrder(ctx context.Context, id int64) error {
	_, err := q.db.ExecContext(ctx, "UPDATE orders SET status = 'closed' WHERE id = ?", id)
	return err
}
`,
			"internal/svc/svc.go": `package svc

import (
	"context"
	"database/sql"
	"example.com/growseed/internal/db"
)

type Service struct{ q *db.Queries }
func NewService(conn *sql.DB) *Service { return &Service{q: db.New(conn)} }
func (s *Service) AddOrder(ctx context.Context) error { return s.q.InsertOrder(ctx, "open") }
func (s *Service) Close(ctx context.Context, id int64) error { return s.q.CloseOrder(ctx, id) }
`,
			"internal/svc/seed_plothole.go": `//go:build plothole

package svc

import (
	"context"
	"database/sql"
)

func PlotholeSeed(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, "INSERT INTO orders (status) VALUES ('open'), ('open')"); err != nil {
		return err
	}
	return nil
}
`,
			"invariants.sql": `
-- name: at_most_two_orders
SELECT id FROM orders WHERE (SELECT COUNT(*) FROM orders) > 2;
`,
		}
		for rel, content := range files {
			full := filepath.Join(dir, rel)
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		p, err := LoadProject(dir)
		if err != nil {
			t.Fatalf("LoadProject: %v", err)
		}
		a, err := Analyze(p)
		if err != nil {
			t.Fatalf("Analyze: %v", err)
		}
		rep, err := RunCheck(a, CheckOpts{
			InvFile:       filepath.Join(dir, "invariants.sql"),
			OnlySeedFiles: true,
			MaxRuns:       500,
			MaxSeeds:      20,
			Reach:         4,
			ReachMax:      50,
			NoLegal:       true,
			ArgVariants:   2,
			Workers:       1,
			Timeout:       30 * time.Second,
			Policy:        PolicyCfg{FailOn: []string{"reachable"}},
		})
		if err != nil {
			t.Fatalf("RunCheck(grow): %v", err)
		}
		if rep.HasInfraError() {
			t.Fatalf("unexpected infra error: seed=%v harness=%v", rep.SeedErrors, rep.HarnessErrors)
		}
		found := false
		for _, v := range rep.Violations {
			if v.Invariant == "at_most_two_orders" && v.Reachable {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected at_most_two_orders to be VIOLATED (reachable) after growing from 2-row seed; got violations=%+v holds=%+v", rep.Violations, rep.Holds)
		}
	})
}

func setupCoverAndSeedsPGModule(t *testing.T, withHook string) string {
	t.Helper()
	dir := t.TempDir()
	copyModuleDeps(t, filepath.Join("..", "..", "testdata", "pg_bank"), dir, "example.com/pgcover")

	files := map[string]string{
		"sqlc.yaml": `version: "2"
sql:
  - engine: postgresql
    queries: db/queries.sql
    schema: db/schema.sql
    gen:
      go:
        package: db
        out: internal/db
        sql_package: pgx/v5
`,
		"db/schema.sql": `
CREATE TABLE app_config (
	key TEXT PRIMARY KEY,
	enabled BOOLEAN NOT NULL
);
CREATE TABLE account (
	id BIGSERIAL PRIMARY KEY,
	status TEXT NOT NULL CHECK (status IN ('open', 'ready', 'done', 'archived')),
	balance BIGINT NOT NULL
);
CREATE TABLE audit_item (
	id BIGSERIAL PRIMARY KEY,
	state TEXT NOT NULL CHECK (state IN ('draft', 'locked'))
);
CREATE TABLE audit_log (
	id BIGSERIAL PRIMARY KEY,
	note TEXT NOT NULL
);
`,
		"db/queries.sql": `
-- name: GetConfig :one
SELECT enabled FROM app_config WHERE key = $1;

-- name: GetAccount :one
SELECT id, status, balance FROM account WHERE id = $1;

-- name: SetAccountStatus :exec
UPDATE account SET status = $1 WHERE id = $2;

-- name: SetAccountBalance :exec
UPDATE account SET balance = balance - $1 WHERE id = $2;

-- name: AddAudit :exec
INSERT INTO audit_log (note) VALUES ($1);

-- name: GetAuditItem :one
SELECT id, state FROM audit_item WHERE id = $1;

-- name: SetAuditState :exec
UPDATE audit_item SET state = $1 WHERE id = $2;
`,
		"internal/db/db.go": `// Code generated by sqlc. DO NOT EDIT.
package db

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type DBTX interface {
	Exec(context.Context, string, ...interface{}) (pgconn.CommandTag, error)
	QueryRow(context.Context, string, ...interface{}) pgx.Row
}

type Queries struct{ db DBTX }

func New(db DBTX) *Queries { return &Queries{db: db} }
`,
		"internal/db/queries.sql.go": `// Code generated by sqlc. DO NOT EDIT.
package db

import "context"

type Account struct {
	ID      int64
	Status  string
	Balance int64
}

type AuditItem struct {
	ID    int64
	State string
}

func (q *Queries) GetConfig(ctx context.Context, key string) (bool, error) {
	var en bool
	err := q.db.QueryRow(ctx, "-- name: GetConfig :one\nSELECT enabled FROM app_config WHERE key = $1", key).Scan(&en)
	return en, err
}

func (q *Queries) GetAccount(ctx context.Context, id int64) (Account, error) {
	var a Account
	err := q.db.QueryRow(ctx, "-- name: GetAccount :one\nSELECT id, status, balance FROM account WHERE id = $1", id).Scan(&a.ID, &a.Status, &a.Balance)
	return a, err
}

func (q *Queries) SetAccountStatus(ctx context.Context, status string, id int64) error {
	_, err := q.db.Exec(ctx, "-- name: SetAccountStatus :exec\nUPDATE account SET status = $1 WHERE id = $2", status, id)
	return err
}

func (q *Queries) SetAccountBalance(ctx context.Context, delta int64, id int64) error {
	_, err := q.db.Exec(ctx, "-- name: SetAccountBalance :exec\nUPDATE account SET balance = balance - $1 WHERE id = $2", delta, id)
	return err
}

func (q *Queries) AddAudit(ctx context.Context, note string) error {
	_, err := q.db.Exec(ctx, "-- name: AddAudit :exec\nINSERT INTO audit_log (note) VALUES ($1)", note)
	return err
}

func (q *Queries) GetAuditItem(ctx context.Context, id int64) (AuditItem, error) {
	var a AuditItem
	err := q.db.QueryRow(ctx, "-- name: GetAuditItem :one\nSELECT id, state FROM audit_item WHERE id = $1", id).Scan(&a.ID, &a.State)
	return a, err
}

func (q *Queries) SetAuditState(ctx context.Context, state string, id int64) error {
	_, err := q.db.Exec(ctx, "-- name: SetAuditState :exec\nUPDATE audit_item SET state = $1 WHERE id = $2", state, id)
	return err
}
`,
		"svc/svc.go": `package svc

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/pgcover/internal/db"
)

type Service struct {
	pool *pgxpool.Pool
	q    *db.Queries
}

func NewService(pool *pgxpool.Pool) *Service {
	return &Service{pool: pool, q: db.New(pool)}
}

func (s *Service) requireEnabled(ctx context.Context) error {
	en, err := s.q.GetConfig(ctx, "feature")
	if err != nil || !en {
		return errors.New("feature disabled")
	}
	return nil
}

func (s *Service) Prepare(ctx context.Context, id int64) error {
	if err := s.requireEnabled(ctx); err != nil {
		return err
	}
	a, err := s.q.GetAccount(ctx, id)
	if err != nil {
		return err
	}
	if a.Status == "open" {
		if err := s.q.SetAccountStatus(ctx, "ready", id); err != nil {
			return err
		}
	}
	return s.q.AddAudit(ctx, "prepared")
}

func (s *Service) Complete(ctx context.Context, id int64) error {
	if err := s.requireEnabled(ctx); err != nil {
		return err
	}
	a, err := s.q.GetAccount(ctx, id)
	if err != nil {
		return err
	}
	if a.Status != "ready" {
		return errors.New("not ready")
	}
	return s.q.SetAccountStatus(ctx, "done", id)
}

func (s *Service) Withdraw(ctx context.Context, id int64) error {
	if err := s.requireEnabled(ctx); err != nil {
		return err
	}
	a, err := s.q.GetAccount(ctx, id)
	if err != nil {
		return err
	}
	if a.Balance < 100 {
		return errors.New("insufficient balance")
	}
	return s.q.SetAccountBalance(ctx, 100, id)
}

func (s *Service) LockAudit(ctx context.Context, id int64) error {
	a, err := s.q.GetAuditItem(ctx, id)
	if err != nil {
		return err
	}
	if a.State != "draft" {
		return errors.New("not draft")
	}
	return s.q.SetAuditState(ctx, "locked", id)
}
`,
	}
	if withHook != "" {
		files["svc/plothole_seed.go"] = withHook
	}
	for rel, content := range files {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestCoverAndSeedsPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Postgres integration test in -short mode")
	}
	if strings.TrimSpace(os.Getenv("PLOTHOLE_PG_DSN")) == "" {
		t.Skip("PLOTHOLE_PG_DSN not set")
	}

	dir := setupCoverAndSeedsPGModule(t, "")
	p, err := LoadProject(dir)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	a, err := Analyze(p)
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}

	seedPath := filepath.Join(dir, "seed.sql")
	if err := os.WriteFile(seedPath, []byte(`
-- name: disabled_cfg
INSERT INTO app_config (key, enabled) VALUES ('feature', FALSE);
INSERT INTO account (id, status, balance) VALUES (1, 'open', 100);
INSERT INTO audit_item (id, state) VALUES (1, 'draft');

-- name: enabled_cfg
INSERT INTO app_config (key, enabled) VALUES ('feature', TRUE);
INSERT INTO account (id, status, balance) VALUES (1, 'open', 100);
INSERT INTO audit_item (id, state) VALUES (1, 'draft');
`), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("seeds_files_cover_idem_race_and_scoped_weak", func(t *testing.T) {
		invPath := filepath.Join(dir, "inv.sql")
		if err := os.WriteFile(invPath, []byte(`
-- name: non_negative_balance
SELECT id FROM account WHERE balance < 0;

-- name: account_status_ok
SELECT id FROM account WHERE status NOT IN ('open', 'ready', 'done', 'archived');

-- name: audit_state_ok
SELECT id FROM audit_item WHERE state NOT IN ('draft', 'locked');

-- cover: reached_done
SELECT id FROM account WHERE status = 'done';

-- cover: never_archived
SELECT id FROM account WHERE status = 'archived';
`), 0o644); err != nil {
			t.Fatal(err)
		}
		rep, err := RunCheck(a, CheckOpts{
			Engine:         "postgres",
			Postgres:       PostgresCfg{DSNEnv: "PLOTHOLE_PG_DSN", MaxWorkers: 2, IntraTxRaces: boolPtr(true), LockTimeout: "2s"},
			InvFile:        invPath,
			SeedFiles:      []string{seedPath},
			OnlySeedFiles:  true,
			MaxRuns:        2000,
			MaxSeeds:       50,
			Reach:          5,
			ReachMax:       100,
			Race:           10,
			NoLegal:        true,
			ArgVariants:    4,
			Workers:        2,
			Timeout:        60 * time.Second,
			Checks:         ChecksCfg{Idempotency: []string{`^svc\.Service\.Prepare$`}},
			NumericBuckets: map[string][]float64{"account.balance": {0, 100}},
			Policy:         PolicyCfg{FailOn: []string{"reachable", "race", "idempotency", "uncovered"}},
		})
		if err != nil {
			t.Fatalf("RunCheck(pg): %v", err)
		}
		if rep.HasInfraError() {
			t.Fatalf("unexpected PG infra errors: harness=%v seed=%v", rep.HarnessErrors, rep.SeedErrors)
		}
		if rep.Scope.Legal != 0 || rep.Scope.Candidates != 0 {
			t.Fatalf("OnlySeedFiles should skip synthetic SeedGen, got legal=%d cand=%d", rep.Scope.Legal, rep.Scope.Candidates)
		}
		cDone := findCover(t, rep.Covers, "reached_done")
		if !cDone.Covered || cDone.Seed != "file:enabled_cfg" || len(cDone.Trace) < 2 {
			t.Fatalf("expected reached_done covered from file:enabled_cfg, got %+v", cDone)
		}
		cArch := findCover(t, rep.Covers, "never_archived")
		if cArch.Covered {
			t.Fatalf("expected never_archived uncovered, got %+v", cArch)
		}
		if h := findHold(t, rep.Holds, "account_status_ok"); h.Strength != "weak" || !slices.Equal(h.UncoveredCovers, []string{"never_archived"}) {
			t.Fatalf("expected account_status_ok weak due to never_archived, got %+v", h)
		}
		if h := findHold(t, rep.Holds, "audit_state_ok"); h.Strength != "strong" {
			t.Fatalf("disjoint invariant audit_state_ok must stay strong, got %+v", h)
		}
		if len(rep.Idempotency) == 0 {
			t.Fatalf("expected PG Prepare idempotency failure (proving app_config preserved in runIdem)")
		}
		if len(rep.Races) == 0 {
			t.Fatalf("expected PG Withdraw || Withdraw race (proving app_config preserved in runPair)")
		}
		if !slices.Contains(rep.FailReasons, "uncovered property: never_archived") {
			t.Fatalf("expected fail_on uncovered reason, got %v", rep.FailReasons)
		}
	})

	t.Run("invalid_cover_sql_pg", func(t *testing.T) {
		invPath := filepath.Join(dir, "inv_bad.sql")
		if err := os.WriteFile(invPath, []byte(`
-- name: account_status_ok
SELECT id FROM account WHERE status NOT IN ('open', 'ready', 'done', 'archived');

-- cover: bad_pg_cover
SELECT missing_col FROM missing_tbl;
`), 0o644); err != nil {
			t.Fatal(err)
		}
		rep, err := RunCheck(a, CheckOpts{
			Engine:        "postgres",
			Postgres:      PostgresCfg{DSNEnv: "PLOTHOLE_PG_DSN", MaxWorkers: 2, LockTimeout: "2s"},
			InvFile:       invPath,
			SeedFiles:     []string{seedPath},
			OnlySeedFiles: true,
			MaxRuns:       500,
			MaxSeeds:      20,
			Reach:         2,
			ReachMax:      20,
			NoLegal:       true,
			ArgVariants:   2,
			Workers:       1,
			Timeout:       45 * time.Second,
			Policy:        PolicyCfg{FailOn: []string{"reachable"}},
		})
		if err != nil {
			t.Fatalf("RunCheck(pg bad cover): %v", err)
		}
		if c := findCover(t, rep.Covers, "bad_pg_cover"); c.Err == "" {
			t.Fatalf("expected PG cover SQL error, got %+v", c)
		}
		if !rep.HasInfraError() {
			t.Fatalf("expected HasInfraError()=true on broken PG cover")
		}
	})

	t.Run("plothole_seed_hook_pg", func(t *testing.T) {
		hookSrc := `//go:build plothole

package svc

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

func PlotholeSeed(ctx context.Context, pool *pgxpool.Pool) error {
	if _, err := pool.Exec(ctx, "INSERT INTO app_config (key, enabled) VALUES ('feature', TRUE)"); err != nil {
		return err
	}
	if _, err := pool.Exec(ctx, "INSERT INTO account (id, status, balance) VALUES (1, 'open', 100)"); err != nil {
		return err
	}
	_, err := pool.Exec(ctx, "INSERT INTO audit_item (id, state) VALUES (1, 'draft')")
	return err
}
`
		hDir := setupCoverAndSeedsPGModule(t, hookSrc)
		invPath := filepath.Join(hDir, "inv.sql")
		if err := os.WriteFile(invPath, []byte(`
-- name: account_status_ok
SELECT id FROM account WHERE status NOT IN ('open', 'ready', 'done', 'archived');

-- cover: reached_done
SELECT id FROM account WHERE status = 'done';
`), 0o644); err != nil {
			t.Fatal(err)
		}
		hp, err := LoadProject(hDir)
		if err != nil {
			t.Fatalf("LoadProject(pg hook): %v", err)
		}
		ha, err := Analyze(hp)
		if err != nil {
			t.Fatalf("Analyze(pg hook): %v", err)
		}
		rep, err := RunCheck(ha, CheckOpts{
			Engine:        "postgres",
			Postgres:      PostgresCfg{DSNEnv: "PLOTHOLE_PG_DSN", MaxWorkers: 2, LockTimeout: "2s"},
			InvFile:       invPath,
			OnlySeedFiles: true, // NO seeds.files, only PlotholeSeed(ctx, pool)!
			MaxRuns:       2000,
			MaxSeeds:      50,
			Reach:         5,
			ReachMax:      100,
			NoLegal:       true,
			ArgVariants:   4,
			Workers:       2,
			Timeout:       60 * time.Second,
			Policy:        PolicyCfg{FailOn: []string{"reachable", "uncovered"}},
		})
		if err != nil {
			t.Fatalf("RunCheck(pg hook): %v", err)
		}
		if rep.HasInfraError() || rep.Failed {
			t.Fatalf("expected PG hook pass, got failed=%v reasons=%v seedErrs=%v harnessErrs=%v",
				rep.Failed, rep.FailReasons, rep.SeedErrors, rep.HarnessErrors)
		}
		c := findCover(t, rep.Covers, "reached_done")
		if !c.Covered || c.Seed != "hook:svc" {
			t.Fatalf("expected reached_done covered from hook:svc, got %+v", c)
		}
	})

	t.Run("plothole_seed_hook_error_pg", func(t *testing.T) {
		hookSrc := `//go:build plothole

package svc

import (
	"errors"

	"github.com/jackc/pgx/v5/pgxpool"
)

func PlotholeSeed(pool *pgxpool.Pool) error {
	return errors.New("pg seed boom")
}
`
		hDir := setupCoverAndSeedsPGModule(t, hookSrc)
		invPath := filepath.Join(hDir, "inv.sql")
		if err := os.WriteFile(invPath, []byte(`
-- name: account_status_ok
SELECT id FROM account WHERE status NOT IN ('open', 'ready', 'done', 'archived');
`), 0o644); err != nil {
			t.Fatal(err)
		}
		hp, err := LoadProject(hDir)
		if err != nil {
			t.Fatalf("LoadProject(pg hook err): %v", err)
		}
		ha, err := Analyze(hp)
		if err != nil {
			t.Fatalf("Analyze(pg hook err): %v", err)
		}
		rep, err := RunCheck(ha, CheckOpts{
			Engine:        "postgres",
			Postgres:      PostgresCfg{DSNEnv: "PLOTHOLE_PG_DSN", MaxWorkers: 1, LockTimeout: "2s"},
			InvFile:       invPath,
			OnlySeedFiles: true,
			MaxRuns:       500,
			MaxSeeds:      20,
			Reach:         2,
			ReachMax:      20,
			NoLegal:       true,
			ArgVariants:   2,
			Workers:       1,
			Timeout:       45 * time.Second,
			Policy:        PolicyCfg{FailOn: []string{"reachable"}},
		})
		if err != nil {
			t.Fatalf("RunCheck(pg hook err): %v", err)
		}
		if !rep.HasInfraError() || len(rep.SeedErrors) == 0 || !strings.Contains(rep.SeedErrors[0], "pg seed boom") {
			t.Fatalf("expected SeedErrors containing 'pg seed boom', got %v", rep.SeedErrors)
		}
	})

	t.Run("plothole_seed_hook_uncommitted_tx_pg", func(t *testing.T) {
		cases := []struct {
			name    string
			hookSrc string
		}{
			{
				name: "pgxpool",
				hookSrc: `//go:build plothole

package svc

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

func PlotholeSeed(ctx context.Context, pool *pgxpool.Pool) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "INSERT INTO account (id, status, balance) VALUES (1, 'open', 100)")
	return err // forgot tx.Commit(ctx)
}
`,
			},
			{
				name: "sqldb",
				hookSrc: `//go:build plothole

package svc

import (
	"context"
	"database/sql"
)

func PlotholeSeed(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO account (id, status, balance) VALUES (1, 'open', 100)")
	return err // forgot tx.Commit()
}
`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				hDir := setupCoverAndSeedsPGModule(t, tc.hookSrc)
				invPath := filepath.Join(hDir, "inv.sql")
				if err := os.WriteFile(invPath, []byte(`
-- name: account_status_ok
SELECT id FROM account WHERE status NOT IN ('open', 'ready', 'done', 'archived');

-- cover: reached_done
SELECT id FROM account WHERE status = 'done';
`), 0o644); err != nil {
					t.Fatal(err)
				}
				// Include a follow-up seed file on worker 0 to prove a leaked tx does not lock subsequent resets.
				followSeed := filepath.Join(hDir, "seed.sql")
				if err := os.WriteFile(followSeed, []byte(`
-- name: after_leak
INSERT INTO app_config (key, enabled) VALUES ('feature', TRUE);
INSERT INTO account (id, status, balance) VALUES (1, 'open', 100);
INSERT INTO audit_item (id, state) VALUES (1, 'draft');
`), 0o644); err != nil {
					t.Fatal(err)
				}
				hp, err := LoadProject(hDir)
				if err != nil {
					t.Fatalf("LoadProject(pg hook uncommitted %s): %v", tc.name, err)
				}
				ha, err := Analyze(hp)
				if err != nil {
					t.Fatalf("Analyze(pg hook uncommitted %s): %v", tc.name, err)
				}
				rep, err := RunCheck(ha, CheckOpts{
					Engine:        "postgres",
					Postgres:      PostgresCfg{DSNEnv: "PLOTHOLE_PG_DSN", MaxWorkers: 1, LockTimeout: "2s"},
					InvFile:       invPath,
					SeedFiles:     []string{followSeed},
					OnlySeedFiles: true,
					MaxRuns:       500,
					MaxSeeds:      20,
					Reach:         4,
					ReachMax:      30,
					NoLegal:       true,
					ArgVariants:   2,
					Workers:       1,
					Timeout:       45 * time.Second,
					Policy:        PolicyCfg{FailOn: []string{"reachable"}},
				})
				if err != nil {
					t.Fatalf("RunCheck(pg hook uncommitted %s): %v", tc.name, err)
				}
				if !rep.HasInfraError() || len(rep.SeedErrors) == 0 || !strings.Contains(rep.SeedErrors[0], "missing Commit") {
					t.Fatalf("expected SeedErrors containing 'missing Commit', got seedErrs=%v harnessErrs=%v", rep.SeedErrors, rep.HarnessErrors)
				}
				if len(rep.HarnessErrors) > 0 {
					t.Fatalf("expected no harness errors after leaked hook tx cleanup, got %v", rep.HarnessErrors)
				}
				c := findCover(t, rep.Covers, "reached_done")
				if !c.Covered || c.Seed != "file:after_leak" {
					t.Fatalf("expected follow-up seed file:after_leak to still run cleanly and cover reached_done, got %+v", c)
				}
			})
		}
	})
}
