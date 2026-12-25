package plothole

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/types"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

func TestSQLParseStringParensAndClassify(t *testing.T) {
	// String literals containing '(' or ')' must not corrupt parenthesis depth.
	d, _ := ParseStatement(`INSERT INTO notes (a, b, c) VALUES ('(', ')', 'ok')`)
	if d == nil || d.Kind != "INSERT" || d.Table != "notes" {
		t.Fatalf("unexpected DML: %+v", d)
	}
	want := []Assign{
		{Col: "a", Val: ValExpr{Kind: "const", Text: "("}},
		{Col: "b", Val: ValExpr{Kind: "const", Text: ")"}},
		{Col: "c", Val: ValExpr{Kind: "const", Text: "ok"}},
	}
	if !reflect.DeepEqual(d.Set, want) {
		t.Fatalf("Set = %+v, want %+v", d.Set, want)
	}

	// Non-matching outer parens like (a) + (b) must not be stripped.
	got := classify(tokenize("(a) + (b)"))
	if got.Kind != "expr" || got.Text != "( a ) + ( b )" {
		t.Fatalf("classify((a)+(b)) = %+v, want expr '( a ) + ( b )'", got)
	}

	// Matching outer parens and CAST should still unwrap.
	if got := classify(tokenize("((CAST('open' AS TEXT)))")); got != (ValExpr{Kind: "const", Text: "open"}) {
		t.Fatalf("classify(CAST) = %+v, want const 'open'", got)
	}
}

func TestSQLRefsDeterministicAndPre(t *testing.T) {
	q := `SELECT a.id FROM account a JOIN pre.account o ON o.id = a.id
	      WHERE o.status = 'closed' AND a.balance <> o.balance AND a.status <> 'closed'`
	for i := 0; i < 20; i++ {
		r := Refs(q)
		wantCols := []string{"balance", "id", "status"}
		if !reflect.DeepEqual(r.Columns["account"], wantCols) {
			t.Fatalf("iter %d: Columns[account] = %v, want %v", i, r.Columns["account"], wantCols)
		}
		if !reflect.DeepEqual(r.Pre, []string{"account"}) {
			t.Fatalf("Pre = %v, want [account]", r.Pre)
		}
	}
}

func TestParseInvariantsErrors(t *testing.T) {
	dir := t.TempDir()

	emptyName := filepath.Join(dir, "empty_name.sql")
	if err := os.WriteFile(emptyName, []byte("-- name:\nSELECT 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseInvariants(emptyName); err == nil || !strings.Contains(err.Error(), "empty -- name:") {
		t.Fatalf("expected empty -- name: error, got %v", err)
	}

	noBlocks := filepath.Join(dir, "no_blocks.sql")
	if err := os.WriteFile(noBlocks, []byte("SELECT 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseInvariants(noBlocks); err == nil {
		t.Fatalf("expected error for file with no -- name: blocks")
	}
}

func TestLoadProjectModCommentAndDotOutDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/my-app // inline comment\n\ngo 1.27\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "schema.sql"), []byte("CREATE TABLE t (id INTEGER PRIMARY KEY);\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "queries.sql"), []byte("-- name: GetT :one\nSELECT id FROM t WHERE id = ?;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sqlcYAML := "version: '2'\nsql:\n  - engine: sqlite\n    queries: queries.sql\n    schema: schema.sql\n    gen:\n      go:\n        package: app\n        out: .\n"
	if err := os.WriteFile(filepath.Join(dir, "sqlc.yaml"), []byte(sqlcYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	p, err := LoadProject(dir)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	if p.ModulePath != "example.com/my-app" {
		t.Fatalf("ModulePath = %q, want %q", p.ModulePath, "example.com/my-app")
	}
	if len(p.Sets) != 1 || p.Sets[0].PkgPath != "example.com/my-app" {
		t.Fatalf("PkgPath = %+v, want example.com/my-app", p.Sets)
	}
	if p.Queries["example.com/my-app.GetT"] == nil {
		t.Fatalf("query not indexed under root package path: %+v", p.Queries)
	}
}

func TestLoadSchemaCheckDomainAndError(t *testing.T) {
	s, db, err := LoadSchema([]string{
		`CREATE TABLE item (
			id INTEGER PRIMARY KEY,
			state TEXT NOT NULL CHECK (state IN ('open', 'closed', 'a,b'))
		);`,
	})
	if err != nil {
		t.Fatalf("LoadSchema: %v", err)
	}
	defer db.Close()

	want := []string{"open", "closed", "a,b"}
	if got := s.Tables["item"].ByName["state"].Domain; !reflect.DeepEqual(got, want) {
		t.Fatalf("Domain = %v, want %v", got, want)
	}

	if _, _, err := LoadSchema([]string{"CREATE TABLE broken ("}); err == nil {
		t.Fatalf("expected error on invalid SQL schema")
	}
}

func TestReportMissingNodeNoPanic(t *testing.T) {
	var buf bytes.Buffer
	invs := []*Invariant{{Name: "r1", Doc: "rule 1"}}
	sp := &SeedSpace{Root: "t"}
	actions := []planAction{{Entry: "pkg.Svc.Do"}}
	h := &harness{unwired: map[string]string{}}
	res := &results{
		nodes:     map[int]*rNode{}, // intentionally missing From=99
		viols:     []*rOut{{Type: "viol", From: 99, Action: 0, Viol: []rViol{{Inv: "r1", Rows: []string{"1"}, At: 1}}, Log: []string{"UpdateT"}}},
		stats:     map[int]map[string]any{0: {"runs": float64(1)}},
		violCount: map[string]int{"r1|0": 1},
		reachViol: map[string]int{},
	}
	rep := buildReport(invs, sp, nil, actions, h, res, time.Second, time.Second, PolicyCfg{FailOn: []string{"reachable", "race"}})
	if err := FormatText(&buf, rep); err != nil {
		t.Fatalf("FormatText: %v", err)
	}
	if !strings.Contains(buf.String(), "legal pre-state ?") {
		t.Fatalf("expected fallback seed name '?', got:\n%s", buf.String())
	}
	if rep.Failed {
		t.Fatalf("unreached legal violation should not fail with default fail_on [reachable, race]")
	}
	rep.EvaluatePolicy(PolicyCfg{FailOn: []string{"legal"}})
	if !rep.Failed {
		t.Fatalf("expected legal violation to fail when fail_on includes legal")
	}
	rep.EvaluatePolicy(PolicyCfg{FailOn: []string{"legal"}, Ignore: []string{"r1"}})
	if rep.Failed || !rep.Violations[0].Ignored {
		t.Fatalf("expected ignored invariant r1 not to fail: failed=%v ignored=%v", rep.Failed, rep.Violations[0].Ignored)
	}

	var jbuf bytes.Buffer
	if err := FormatJSON(&jbuf, rep); err != nil {
		t.Fatalf("FormatJSON: %v", err)
	}
	var decoded Report
	if err := json.Unmarshal(jbuf.Bytes(), &decoded); err != nil {
		t.Fatalf("JSON round-trip failed: %v", err)
	}
	if decoded.SchemaVersion != ReportSchemaVersion || len(decoded.Violations) != 1 || !decoded.Violations[0].Ignored {
		t.Fatalf("unexpected decoded JSON report: %+v", decoded)
	}
}

func TestConfigLoadValidationAndInit(t *testing.T) {
	dir := t.TempDir()
	// Strict unknown field rejection
	badCfg := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(badCfg, []byte("version: 1\nunknown_key: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(badCfg); err == nil || !strings.Contains(err.Error(), "unknown_key") {
		t.Fatalf("expected unknown field error, got %v", err)
	}

	// Valid config with explicit zero overrides and empty fail_on
	okCfg := filepath.Join(dir, "ok.yaml")
	content := `version: 1
module: .
invariants: inv.sql
search:
  reach_depth: 0
  race_states: 0
policy:
  fail_on: []
  ignore: [foo]
output:
  format: json
`
	if err := os.WriteFile(okCfg, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(okCfg)
	if err != nil {
		t.Fatalf("LoadConfig(ok): %v", err)
	}
	if *cfg.Search.ReachDepth != 0 || *cfg.Search.RaceStates != 0 {
		t.Fatalf("explicit 0 values were overwritten: reach=%d race=%d", *cfg.Search.ReachDepth, *cfg.Search.RaceStates)
	}
	if len(cfg.Policy.FailOn) != 0 {
		t.Fatalf("explicit empty fail_on was overwritten: %v", cfg.Policy.FailOn)
	}
	if cfg.Invariants != filepath.Join(dir, "inv.sql") {
		t.Fatalf("Invariants path not resolved relative to config: %q", cfg.Invariants)
	}
	if cfg.Output.Format != "json" {
		t.Fatalf("Format = %q, want json", cfg.Output.Format)
	}

	// InitConfig on minimal Go+sqlc project
	proj := t.TempDir()
	os.WriteFile(filepath.Join(proj, "go.mod"), []byte("module example.com/p\n\ngo 1.27\n"), 0o644)
	os.WriteFile(filepath.Join(proj, "schema.sql"), []byte("CREATE TABLE t (id INTEGER PRIMARY KEY);\n"), 0o644)
	os.WriteFile(filepath.Join(proj, "queries.sql"), []byte("-- name: GetT :one\nSELECT id FROM t;\n"), 0o644)
	os.WriteFile(filepath.Join(proj, "sqlc.yaml"), []byte("version: '2'\nsql:\n  - engine: sqlite\n    queries: queries.sql\n    schema: schema.sql\n    gen:\n      go:\n        package: db\n        out: db\n"), 0o644)
	cfgPath, invCreated, err := InitConfig(proj, false)
	if err != nil || !invCreated {
		t.Fatalf("InitConfig failed: path=%q invCreated=%v err=%v", cfgPath, invCreated, err)
	}
	if _, err := LoadConfig(cfgPath); err != nil {
		t.Fatalf("generated plothole.yaml failed LoadConfig: %v", err)
	}
	if _, _, err := InitConfig(proj, false); err == nil {
		t.Fatalf("expected InitConfig without -force to fail when plothole.yaml exists")
	}
}

func TestExpandSQLPathsIgnoresDownMigrations(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"001_init.up.sql", "001_init.down.sql", "002_extra.sql", "003_drop.DOWN.SQL"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("-- sql\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := expandSQLPaths(dir)
	if err != nil {
		t.Fatalf("expandSQLPaths: %v", err)
	}
	want := []string{
		filepath.Join(dir, "001_init.up.sql"),
		filepath.Join(dir, "002_extra.sql"),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("expandSQLPaths = %v, want %v", got, want)
	}
}

func TestReportHasInfraError(t *testing.T) {
	r := &Report{}
	if r.HasInfraError() {
		t.Fatalf("empty report should not have infra error")
	}
	r.SeedErrors = []string{"s0: foreign_key_check failed"}
	if !r.HasInfraError() {
		t.Fatalf("seed error should trigger HasInfraError")
	}
	r2 := &Report{HarnessErrors: []ReportHarnessError{{Message: "reset: busy", Count: 1}}}
	if !r2.HasInfraError() {
		t.Fatalf("harness error should trigger HasInfraError")
	}

	// Domain errors starting with "open:" or "restore:" must NOT become harness infra errors.
	invs := []*Invariant{{Name: "r1", Doc: "rule 1"}}
	sp := &SeedSpace{Root: "t"}
	actions := []planAction{{Entry: "pkg.Svc.Do"}}
	h := &harness{unwired: map[string]string{}}
	res := &results{
		nodes: map[int]*rNode{},
		stats: map[int]map[string]any{
			0: {
				"runs":       float64(2),
				"errs":       map[string]any{"open: account already open": float64(1)},
				"infra_errs": map[string]any{},
			},
		},
		violCount: map[string]int{},
		reachViol: map[string]int{},
		partial:   true,
	}
	rep := buildReport(invs, sp, nil, actions, h, res, time.Second, time.Second, PolicyCfg{
		FailOn: []string{"reachable", "race", "partial"},
		Ignore: []string{"nonexistent_inv"},
	})
	if rep.HasInfraError() {
		t.Fatalf("domain error 'open: ...' wrongly classified as infra error: %+v", rep.HarnessErrors)
	}
	if !rep.Failed || len(rep.FailReasons) == 0 || !strings.Contains(rep.FailReasons[0], "partial") {
		t.Fatalf("expected partial failure, got failed=%v reasons=%v", rep.Failed, rep.FailReasons)
	}
	if len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], "nonexistent_inv") {
		t.Fatalf("expected unknown ignore warning, got %v", rep.Warnings)
	}
}

func TestSeedGenFKOutsideConePassesFKCheck(t *testing.T) {
	s, db, err := LoadSchema([]string{`
		CREATE TABLE customer (id INTEGER PRIMARY KEY, name TEXT NOT NULL);
		CREATE TABLE orders (
			id INTEGER PRIMARY KEY,
			customer_id INTEGER NOT NULL REFERENCES customer(id),
			status TEXT NOT NULL CHECK (status IN ('open', 'closed'))
		);
	`})
	if err != nil {
		t.Fatalf("LoadSchema: %v", err)
	}
	defer db.Close()
	invs := []*Invariant{{
		Name: "no_closed",
		SQL:  "SELECT o.id FROM orders o WHERE o.status = 'closed'",
		Refs: Refs("SELECT o.id FROM orders o WHERE o.status = 'closed'"),
	}}
	sg := &SeedGen{S: s, Invs: invs, Now: "2026-01-01 00:00:00", MaxChildren: 2, MaxSeeds: 100, MaxCand: 10000}
	seeds, sp, err := sg.Generate(db)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if len(seeds) == 0 || len(sp.Catalog) != 1 || sp.Catalog[0] != "customer" {
		t.Fatalf("expected customer catalog seed, got seeds=%d catalog=%v", len(seeds), sp.Catalog)
	}
	// Verify every generated seed passes PRAGMA foreign_key_check on a fresh DB.
	for _, sd := range seeds {
		_, checkDB, err := LoadSchema(s.SQL)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := checkDB.Exec("PRAGMA foreign_keys=ON"); err != nil {
			t.Fatal(err)
		}
		for _, st := range sd.Stmts {
			if _, err := checkDB.Exec(st); err != nil {
				checkDB.Close()
				t.Fatalf("seed %s stmt %s failed: %v", sd.Name, st, err)
			}
		}
		rows, err := checkDB.Query("PRAGMA foreign_key_check")
		if err != nil {
			checkDB.Close()
			t.Fatal(err)
		}
		hasFKViolation := rows.Next()
		rows.Close()
		checkDB.Close()
		if hasFKViolation {
			t.Fatalf("seed %s failed PRAGMA foreign_key_check", sd.Name)
		}
	}
}

func TestSyncBufferConcurrent(t *testing.T) {
	var sb syncBuffer
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_, _ = sb.Write([]byte("line\n"))
			}
		}()
	}
	wg.Wait()
	if got := strings.Count(string(sb.Bytes()), "line\n"); got != 1600 {
		t.Fatalf("got %d lines, want 1600", got)
	}
}

func TestRunCheckOnlyNoMatch(t *testing.T) {
	toyDir := filepath.Join("..", "..", "testdata", "toy")
	p, err := LoadProject(toyDir)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	a, err := Analyze(p)
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	_, err = RunCheck(a, CheckOpts{
		InvFile: filepath.Join(toyDir, "invariants.sql"),
		Only:    "does_not_exist",
	})
	if err == nil || !strings.Contains(err.Error(), "no invariants matched") {
		t.Fatalf("expected no invariants matched error, got %v", err)
	}
}

func TestLoadSchemaCompositePKAndFK(t *testing.T) {
	s, db, err := LoadSchema([]string{`
		CREATE TABLE parent (
			b TEXT NOT NULL,
			a INTEGER NOT NULL,
			PRIMARY KEY (b, a)
		);
		CREATE TABLE doc (
			id UUID PRIMARY KEY,
			alt_id TEXT NOT NULL DEFAULT (uuid()),
			code TEXT NOT NULL
		);
		CREATE TABLE child (
			id INTEGER PRIMARY KEY,
			doc_id UUID NOT NULL REFERENCES doc,
			pb TEXT NOT NULL,
			pa INTEGER NOT NULL,
			FOREIGN KEY (pb, pa) REFERENCES parent(b, a)
		);
	`})
	if err != nil {
		t.Fatalf("LoadSchema: %v", err)
	}
	defer db.Close()

	// Composite PK order (b=1, a=2)
	parent := s.Tables["parent"]
	pks := parent.PKCols()
	if len(pks) != 2 || pks[0].Name != "b" || pks[0].PKOrder != 1 || pks[1].Name != "a" || pks[1].PKOrder != 2 {
		t.Fatalf("parent.PKCols() = %+v, want [b(1), a(2)]", pks)
	}
	if parent.PK() != "rowid" {
		t.Fatalf("parent.PK() = %q, want rowid for composite PK", parent.PK())
	}

	// IsUUID detection (declared type & default)
	doc := s.Tables["doc"]
	if !doc.ByName["id"].IsUUID() {
		t.Fatalf("doc.id should be UUID")
	}
	if !doc.ByName["alt_id"].IsUUID() {
		t.Fatalf("doc.alt_id with DEFAULT (uuid()) should be UUID")
	}
	if doc.ByName["code"].IsUUID() {
		t.Fatalf("doc.code plain TEXT should not be UUID")
	}

	// Single-column FK (with omitted target column resolved to doc.id) + composite FK
	child := s.Tables["child"]
	if child.ByName["doc_id"].FKTable != "doc" || child.ByName["doc_id"].FKColumn != "id" {
		t.Fatalf("doc_id FK = (%q, %q), want (doc, id)", child.ByName["doc_id"].FKTable, child.ByName["doc_id"].FKColumn)
	}
	if child.ByName["pb"].FKTable != "" || child.ByName["pa"].FKTable != "" {
		t.Fatalf("composite FK columns should not populate single-column FKTable shortcut")
	}
	if len(child.FKs) != 2 {
		t.Fatalf("child.FKs len = %d, want 2: %+v", len(child.FKs), child.FKs)
	}
	var foundComp bool
	for _, fk := range child.FKs {
		if fk.RefTable == "parent" {
			foundComp = true
			if !reflect.DeepEqual(fk.Cols, []string{"pb", "pa"}) || !reflect.DeepEqual(fk.RefCols, []string{"b", "a"}) {
				t.Fatalf("composite FK = %+v, want cols=[pb pa] ref=[b a]", fk)
			}
		}
	}
	if !foundComp {
		t.Fatalf("composite FK to parent not found in %+v", child.FKs)
	}
}

func TestSeedGenUUIDCompositePKAndColumnValues(t *testing.T) {
	s, db, err := LoadSchema([]string{`
		CREATE TABLE tag (
			id TEXT PRIMARY KEY,
			label TEXT NOT NULL
		);
		CREATE TABLE item (
			id UUID PRIMARY KEY,
			status TEXT NOT NULL,
			tier TEXT NOT NULL
		);
		CREATE TABLE item_tag (
			item_id UUID NOT NULL REFERENCES item(id),
			tag_id TEXT NOT NULL REFERENCES tag(id),
			active INTEGER NOT NULL CHECK (active IN (0, 1)),
			PRIMARY KEY (item_id, tag_id)
		);
	`})
	if err != nil {
		t.Fatalf("LoadSchema: %v", err)
	}
	defer db.Close()

	invSQL := `SELECT i.id FROM item i WHERE i.status = 'archived' AND EXISTS (SELECT 1 FROM item_tag t WHERE t.item_id = i.id AND t.active = 1)`
	invs := []*Invariant{{Name: "archived_no_tag", SQL: invSQL, Refs: Refs(invSQL)}}
	sg := &SeedGen{
		S:           s,
		Invs:        invs,
		Now:         "2026-01-01 00:00:00",
		MaxChildren: 3,
		MaxSeeds:    200,
		MaxCand:     50000,
		ColumnValues: map[string][]string{
			"item.status": {"draft", "published", "archived"},
			"item.tier":   {"pro", "free"},
		},
	}
	seeds, sp, err := sg.Generate(db)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if sp.Root != "item" {
		t.Fatalf("Root = %q, want item", sp.Root)
	}
	if len(seeds) == 0 {
		t.Fatalf("expected non-empty seeds")
	}

	sawUUID := false
	sawMultiChild := false
	sawTierOverride := false
	statuses := map[string]bool{}

	for _, sd := range seeds {
		_, checkDB, err := LoadSchema(s.SQL)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := checkDB.Exec("PRAGMA foreign_keys=ON"); err != nil {
			t.Fatal(err)
		}
		for _, st := range sd.Stmts {
			if regexp.MustCompile(`00000000-\d{4}-4000-8000-000000000001`).MatchString(st) {
				sawUUID = true
			}
			if strings.Contains(st, "'pro'") {
				sawTierOverride = true
			}
			if _, err := checkDB.Exec(st); err != nil {
				checkDB.Close()
				t.Fatalf("seed %s stmt %s failed: %v", sd.Name, st, err)
			}
		}
		var st string
		if err := checkDB.QueryRow("SELECT status FROM item LIMIT 1").Scan(&st); err == nil {
			statuses[st] = true
		}
		var nTag, nItemTag int
		_ = checkDB.QueryRow("SELECT COUNT(*) FROM tag").Scan(&nTag)
		_ = checkDB.QueryRow("SELECT COUNT(*) FROM item_tag").Scan(&nItemTag)
		if nTag < 3 {
			checkDB.Close()
			t.Fatalf("catalog table tag has %d rows, want >= MaxChildren (3)", nTag)
		}
		if nItemTag >= 2 {
			sawMultiChild = true
		}
		rows, err := checkDB.Query("PRAGMA foreign_key_check")
		if err != nil {
			checkDB.Close()
			t.Fatal(err)
		}
		hasFKViolation := rows.Next()
		rows.Close()
		checkDB.Close()
		if hasFKViolation {
			t.Fatalf("seed %s failed PRAGMA foreign_key_check", sd.Name)
		}
	}
	if !sawUUID {
		t.Fatalf("expected deterministic UUID in generated seeds")
	}
	if !sawMultiChild {
		t.Fatalf("expected seeds with >=2 composite-PK child rows")
	}
	if !sawTierOverride {
		t.Fatalf("expected seeds.column_values override 'pro' in fillValue for item.tier")
	}
	for _, want := range []string{"draft", "published", "archived"} {
		if !statuses[want] {
			t.Fatalf("missing configured status %q in generated seeds: %v", want, statuses)
		}
	}
}

// A PK domain from seeds.column_values smaller than the catalog row count must not insert
// duplicate keys (it aborted the whole run); refs to every catalog row must still resolve.
func TestSeedGenCatalogPKDomainSmallerThanRows(t *testing.T) {
	s, db, err := LoadSchema([]string{`
		CREATE TABLE client (
			id TEXT PRIMARY KEY,
			secret TEXT NOT NULL
		);
		CREATE TABLE profile (
			id INTEGER PRIMARY KEY,
			client_id TEXT NOT NULL REFERENCES client(id),
			status TEXT NOT NULL CHECK (status IN ('linked', 'unlinked'))
		);
	`})
	if err != nil {
		t.Fatalf("LoadSchema: %v", err)
	}
	defer db.Close()
	invSQL := `SELECT p.id FROM profile p WHERE p.status = 'gone'`
	sg := &SeedGen{
		S:            s,
		Invs:         []*Invariant{{Name: "never_gone", SQL: invSQL, Refs: Refs(invSQL)}},
		Now:          "2026-01-01 00:00:00",
		MaxChildren:  3,
		MaxSeeds:     200,
		MaxCand:      50000,
		ColumnValues: map[string][]string{"client.id": {"acme"}},
	}
	seeds, sp, err := sg.Generate(db)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if len(sp.Catalog) != 1 || sp.Catalog[0] != "client" {
		t.Fatalf("Catalog = %v, want [client]", sp.Catalog)
	}
	if len(seeds) == 0 {
		t.Fatal("expected seeds")
	}
	for _, sd := range seeds {
		_, checkDB, err := LoadSchema(s.SQL)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := checkDB.Exec("PRAGMA foreign_keys=ON"); err != nil {
			t.Fatal(err)
		}
		for _, st := range sd.Stmts {
			if _, err := checkDB.Exec(st); err != nil {
				checkDB.Close()
				t.Fatalf("seed %s stmt %s failed: %v", sd.Name, st, err)
			}
		}
		var ids []string
		rows, err := checkDB.Query("SELECT id FROM client ORDER BY id")
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var id string
			rows.Scan(&id)
			ids = append(ids, id)
		}
		rows.Close()
		var bad int
		checkDB.QueryRow("SELECT COUNT(*) FROM profile WHERE client_id <> 'acme'").Scan(&bad)
		checkDB.Close()
		if len(ids) != 1 || ids[0] != "acme" {
			t.Fatalf("seed %s: client ids = %v, want [acme]", sd.Name, ids)
		}
		if bad != 0 {
			t.Fatalf("seed %s: %d profile rows reference a client other than acme", sd.Name, bad)
		}
	}
}

func TestConfigPhase2Fields(t *testing.T) {
	dir := t.TempDir()
	okCfg := filepath.Join(dir, "phase2.yaml")
	content := `version: 1
module: .
invariants: inv.sql
seeds:
  column_values:
    Item.Status: ["draft", "published"]
inputs:
  items.Service.AddStock:
    - [{"$id": "item", "col": "id", "i": 0}, 5]
state:
  log_tables: ["Audit_Log"]
  numeric_buckets:
    Item.Stock: [100, 0, 100, -5]
`
	if err := os.WriteFile(okCfg, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(okCfg)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if !reflect.DeepEqual(cfg.Seeds.ColumnValues["item.status"], []string{"draft", "published"}) {
		t.Fatalf("ColumnValues = %+v", cfg.Seeds.ColumnValues)
	}
	if !reflect.DeepEqual(cfg.State.LogTables, []string{"audit_log"}) {
		t.Fatalf("LogTables = %+v", cfg.State.LogTables)
	}
	if !reflect.DeepEqual(cfg.State.NumericBuckets["item.stock"], []float64{-5, 0, 100}) {
		t.Fatalf("NumericBuckets = %+v, want [-5 0 100]", cfg.State.NumericBuckets)
	}
	if len(cfg.Inputs["items.Service.AddStock"]) != 1 {
		t.Fatalf("Inputs = %+v", cfg.Inputs)
	}
	opts := cfg.CheckOpts()
	if len(opts.ColumnValues) != 1 || len(opts.ExplicitInputs) != 1 || len(opts.LogTables) != 1 || len(opts.NumericBuckets) != 1 {
		t.Fatalf("CheckOpts did not propagate Phase 2 config: %+v", opts)
	}

	// Invalid table.col formats and empty values must be rejected.
	for name, badYAML := range map[string]string{
		"bad_col_val_key": "version: 1\nseeds:\n  column_values:\n    nodot: [a]\n",
		"empty_col_val":   "version: 1\nseeds:\n  column_values:\n    t.c: []\n",
		"bad_bucket_key":  "version: 1\nstate:\n  numeric_buckets:\n    a.b.c: [1]\n",
		"empty_bucket":    "version: 1\nstate:\n  numeric_buckets:\n    t.c: []\n",
		"unknown_seeds":   "version: 1\nseeds:\n  bogus: 1\n",
		"unknown_state":   "version: 1\nstate:\n  bogus: 1\n",
	} {
		p := filepath.Join(dir, name+".yaml")
		if err := os.WriteFile(p, []byte(badYAML), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadConfig(p); err == nil {
			t.Errorf("%s: expected validation error, got nil", name)
		}
	}
}

func TestInputGenIDInferenceAndExplicit(t *testing.T) {
	itemsDir := filepath.Join("..", "..", "testdata", "uuid_items")
	p, err := LoadProject(itemsDir)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	a, err := Analyze(p)
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	files, err := p.SchemaSQLText()
	if err != nil {
		t.Fatalf("SchemaSQLText: %v", err)
	}
	s, db, err := LoadSchema(files)
	if err != nil {
		t.Fatalf("LoadSchema: %v", err)
	}
	defer db.Close()

	byKey := map[string]*Entry{}
	for _, e := range a.Entries {
		byKey[e.Key] = e
	}
	addStock := byKey["items.Service.AddStock"]
	attachTag := byKey["items.Service.AttachTag"]
	if addStock == nil || attachTag == nil {
		t.Fatalf("expected AddStock and AttachTag entries, got %v", byKey)
	}

	// Auto-generated: itemID -> {"$id":"item","col":"id","i":0/1}, delta -> boundary ints including -1, 0, 1, 100
	ig := newInputGen(s, addStock, a.consts, nil, nil, "item")
	acts := ig.actions(addStock, 16)
	var sawID0, sawNeg, sawZero, sawOne, sawHundred bool
	for _, args := range acts {
		if len(args) != 2 {
			t.Fatalf("AddStock args len = %d, want 2", len(args))
		}
		if strings.Contains(string(args[0]), `"$id":"item"`) && strings.Contains(string(args[0]), `"col":"id"`) && strings.Contains(string(args[0]), `"i":0`) {
			sawID0 = true
		}
		switch string(args[1]) {
		case "-1":
			sawNeg = true
		case "0":
			sawZero = true
		case "1":
			sawOne = true
		case "100":
			sawHundred = true
		}
	}
	if !sawID0 || !sawNeg || !sawZero || !sawOne || !sawHundred {
		t.Fatalf("unexpected AddStock actions: id0=%v neg=%v zero=%v one=%v 100=%v", sawID0, sawNeg, sawZero, sawOne, sawHundred)
	}

	// AttachTag: itemID -> item.id, tagID -> tag.id
	igTag := newInputGen(s, attachTag, a.consts, nil, nil, "item")
	tagActs := igTag.actions(attachTag, 16)
	var sawItemAndTag bool
	for _, args := range tagActs {
		if len(args) == 2 && strings.Contains(string(args[0]), `"$id":"item"`) && strings.Contains(string(args[1]), `"$id":"tag"`) {
			sawItemAndTag = true
		}
	}
	if !sawItemAndTag {
		t.Fatalf("expected AttachTag to infer $id for both item and tag, got %v", tagActs)
	}

	// ExplicitInputs overrides generated actions for that entry
	explicit := map[string][][]any{
		"items.Service.AddStock": {
			{map[string]any{"$id": "item", "col": "id", "i": 0}, 42},
		},
	}
	igExp := newInputGen(s, addStock, a.consts, nil, explicit, "item")
	expActs := igExp.actions(addStock, 16)
	if len(expActs) != 1 || string(expActs[0][1]) != "42" {
		t.Fatalf("ExplicitInputs override failed: got %v", expActs)
	}
}

func TestRegistryAssignUnmarshalers(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module regtest\n\ngo 1.27\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	regSrc, err := renderRegistryTemplate()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "registry.go"), regSrc, 0o644); err != nil {
		t.Fatal(err)
	}
	testSrc := `package zzplothole

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

type fakeUUID [16]byte

func (u *fakeUUID) UnmarshalText(b []byte) error {
	if len(b) < 4 {
		return fmt.Errorf("short uuid")
	}
	copy(u[:], b)
	return nil
}

type customJSON struct {
	Raw string
}

func (c *customJSON) UnmarshalJSON(b []byte) error {
	c.Raw = "json:" + string(b)
	return nil
}

type holder struct {
	ID    fakeUUID
	IDPtr *fakeUUID
	Meta  customJSON
	MetaP *customJSON
	When  *time.Time
}

func TestAssignUnmarshalers(t *testing.T) {
	var h holder
	arg := json.RawMessage(` + "`" + `{"ID":"00000000-0000-4000-8000-000000000001","IDPtr":"00000000-0000-4000-8000-000000000002","Meta":{"k":1},"MetaP":99,"When":"2026-01-02T03:04:05Z"}` + "`" + `)
	if err := Decode([]json.RawMessage{arg}, 0, &h); err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if string(h.ID[:8]) != "00000000" {
		t.Fatalf("ID = %q", string(h.ID[:]))
	}
	if h.IDPtr == nil || string(h.IDPtr[:8]) != "00000000" {
		t.Fatalf("IDPtr = %v", h.IDPtr)
	}
	if h.Meta.Raw != ` + "`" + `json:{"k":1}` + "`" + ` {
		t.Fatalf("Meta.Raw = %q", h.Meta.Raw)
	}
	if h.MetaP == nil || h.MetaP.Raw != "json:99" {
		t.Fatalf("MetaP = %+v", h.MetaP)
	}
	if h.When == nil || h.When.UTC().Format(time.RFC3339) != "2026-01-02T03:04:05Z" {
		t.Fatalf("When = %v", h.When)
	}
	// Top-level direct TextUnmarshaler & pointer
	var u fakeUUID
	if err := Decode([]json.RawMessage{json.RawMessage(` + "`" + `"abcd-1234"` + "`" + `)}, 0, &u); err != nil {
		t.Fatalf("Decode top-level fakeUUID: %v", err)
	}
	if string(u[:9]) != "abcd-1234" {
		t.Fatalf("u = %q", string(u[:]))
	}
	var up *fakeUUID
	if err := Decode([]json.RawMessage{json.RawMessage(` + "`" + `"efgh-5678"` + "`" + `)}, 0, &up); err != nil {
		t.Fatalf("Decode top-level *fakeUUID: %v", err)
	}
	if up == nil || string(up[:9]) != "efgh-5678" {
		t.Fatalf("up = %v", up)
	}

	// Thread-safe context clock
	fixed := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	cctx := WithClock(context.Background(), fixed)
	if got := Now(cctx); !got.Equal(fixed) {
		t.Fatalf("Now(WithClock) = %v, want %v", got, fixed)
	}
	if got := Now(context.Background()); got.IsZero() {
		t.Fatalf("Now(bg) returned zero time")
	}
}
`
	if err := os.WriteFile(filepath.Join(dir, "registry_test.go"), []byte(testSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "test", "-v", ".")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("registry template test failed: %v\n%s", err, out)
	}
}

func TestPhase2ReviewFixes(t *testing.T) {
	// 1. SeedGen with composite PK where both columns are FKs into cone tables must not abort on UNIQUE.
	s, db, err := LoadSchema([]string{`
		CREATE TABLE item (id INTEGER PRIMARY KEY, status TEXT NOT NULL CHECK (status IN ('open', 'closed')));
		CREATE TABLE tag (id INTEGER PRIMARY KEY, kind TEXT NOT NULL CHECK (kind IN ('a', 'b')));
		CREATE TABLE item_tag (
			item_id INTEGER NOT NULL REFERENCES item(id),
			tag_id INTEGER NOT NULL REFERENCES tag(id),
			PRIMARY KEY (item_id, tag_id)
		);
	`})
	if err != nil {
		t.Fatalf("LoadSchema: %v", err)
	}
	defer db.Close()
	invSQL := "SELECT i.id FROM item i JOIN item_tag it ON it.item_id = i.id JOIN tag t ON t.id = it.tag_id WHERE i.status = 'closed' AND t.kind = 'b'"
	sg := &SeedGen{S: s, Invs: []*Invariant{{Name: "r", SQL: invSQL, Refs: Refs(invSQL)}}, Now: "2026-01-01 00:00:00", MaxChildren: 2, MaxSeeds: 100, MaxCand: 10000}
	seeds, _, err := sg.Generate(db)
	if err != nil {
		t.Fatalf("Generate composite cone FK failed: %v", err)
	}
	if len(seeds) == 0 {
		t.Fatalf("expected legal seeds for composite cone FK schema")
	}

	// 2. SeedGen with FK to non-PK UNIQUE column uses consistent fillValue.
	s2, db2, err := LoadSchema([]string{`
		CREATE TABLE acct (id INTEGER PRIMARY KEY, email TEXT NOT NULL UNIQUE);
		CREATE TABLE post (
			id INTEGER PRIMARY KEY,
			author TEXT NOT NULL REFERENCES acct(email),
			state TEXT NOT NULL CHECK (state IN ('draft', 'pub'))
		);
	`})
	if err != nil {
		t.Fatalf("LoadSchema(2): %v", err)
	}
	defer db2.Close()
	invSQL2 := "SELECT p.id FROM post p WHERE p.state = 'pub'"
	sg2 := &SeedGen{S: s2, Invs: []*Invariant{{Name: "r2", SQL: invSQL2, Refs: Refs(invSQL2)}}, Now: "2026-01-01 00:00:00", MaxChildren: 2, MaxSeeds: 100, MaxCand: 10000}
	seeds2, _, err := sg2.Generate(db2)
	if err != nil {
		t.Fatalf("Generate(2): %v", err)
	}
	for _, sd := range seeds2 {
		_, checkDB, err := LoadSchema(s2.SQL)
		if err != nil {
			t.Fatal(err)
		}
		checkDB.Exec("PRAGMA foreign_keys=ON")
		for _, st := range sd.Stmts {
			if _, err := checkDB.Exec(st); err != nil {
				checkDB.Close()
				t.Fatalf("seed %s failed (%s): %v", sd.Name, st, err)
			}
		}
		rows, _ := checkDB.Query("PRAGMA foreign_key_check")
		bad := rows.Next()
		rows.Close()
		checkDB.Close()
		if bad {
			t.Fatalf("seed %s failed PRAGMA foreign_key_check for non-PK UNIQUE FK", sd.Name)
		}
	}

	// 3. validateOptsAgainstSchema catches typos in config keys.
	ws := validateOptsAgainstSchema(s, []*Entry{{Key: "pkg.Svc.Do"}}, CheckOpts{
		ColumnValues:   map[string][]string{"typo.col": {"a"}, "item.badcol": {"b"}},
		NumericBuckets: map[string][]float64{"item.missing": {0}},
		LogTables:      []string{"no_such_log"},
		ExplicitInputs: map[string][][]any{"pkg.Svc.Nope": {{1}}},
	})
	if len(ws) != 5 {
		t.Fatalf("expected 5 warnings for config typos, got %d: %v", len(ws), ws)
	}
}

func TestConfigPostgresAndEngineResolution(t *testing.T) {
	dir := t.TempDir()

	// Reject plain-text dsn key via KnownFields(true)
	badDSN := filepath.Join(dir, "bad_dsn.yaml")
	if err := os.WriteFile(badDSN, []byte("version: 1\nengine: postgres\npostgres:\n  dsn: postgres://user:pass@localhost/db\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(badDSN); err == nil || !strings.Contains(err.Error(), "dsn") {
		t.Fatalf("expected plain-text postgres.dsn to be rejected, got %v", err)
	}

	// Reject invalid engine value
	badEng := filepath.Join(dir, "bad_eng.yaml")
	if err := os.WriteFile(badEng, []byte("version: 1\nengine: mysql\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(badEng); err == nil || !strings.Contains(err.Error(), "engine") {
		t.Fatalf("expected invalid engine error, got %v", err)
	}

	// Valid defaults + explicit postgres overrides
	okPG := filepath.Join(dir, "ok_pg.yaml")
	if err := os.WriteFile(okPG, []byte("version: 1\nengine: postgres\npostgres:\n  dsn_env: MY_PG_DSN\n  max_workers: 3\n  intra_tx_races: false\n  lock_timeout: 1500ms\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(okPG)
	if err != nil {
		t.Fatalf("LoadConfig(ok_pg): %v", err)
	}
	if cfg.Engine != "postgres" || cfg.Postgres.DSNEnv != "MY_PG_DSN" || cfg.Postgres.MaxWorkers != 3 ||
		cfg.Postgres.IntraTxRaces == nil || *cfg.Postgres.IntraTxRaces != false || cfg.Postgres.LockTimeout != "1500ms" {
		t.Fatalf("unexpected postgres config: %+v", cfg.Postgres)
	}

	// Defaults when omitted
	defCfgPath := filepath.Join(dir, "def.yaml")
	if err := os.WriteFile(defCfgPath, []byte("version: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	defCfg, err := LoadConfig(defCfgPath)
	if err != nil {
		t.Fatalf("LoadConfig(def): %v", err)
	}
	if defCfg.Engine != "auto" || defCfg.Postgres.DSNEnv != "PLOTHOLE_PG_DSN" || defCfg.Postgres.MaxWorkers != 4 ||
		defCfg.Postgres.IntraTxRaces == nil || *defCfg.Postgres.IntraTxRaces != true || defCfg.Postgres.LockTimeout != "2s" {
		t.Fatalf("unexpected defaults: engine=%q pg=%+v", defCfg.Engine, defCfg.Postgres)
	}

	// ResolveEngine auto detection against sqlc.yaml sets
	pgProj := &Project{Sets: []*SQLCSet{{Engine: "postgresql"}}}
	sqProj := &Project{Sets: []*SQLCSet{{Engine: "sqlite"}}}
	if got := ResolveEngine("auto", pgProj); got != "postgres" {
		t.Fatalf("ResolveEngine(auto, postgresql) = %q, want postgres", got)
	}
	if got := ResolveEngine("auto", sqProj); got != "sqlite" {
		t.Fatalf("ResolveEngine(auto, sqlite) = %q, want sqlite", got)
	}
	if got := ResolveEngine("sqlite", pgProj); got != "sqlite" {
		t.Fatalf("ResolveEngine(sqlite, postgresql) = %q, want sqlite", got)
	}
}

func TestSchemaTopoOrder(t *testing.T) {
	s := &Schema{
		Order: []string{"z_leaf", "a_root", "b_mid", "c_self", "v_view"},
		Tables: map[string]*Table{
			"a_root": {Name: "a_root"},
			"b_mid":  {Name: "b_mid", FKs: []*FK{{RefTable: "a_root"}}},
			"z_leaf": {Name: "z_leaf", FKs: []*FK{{RefTable: "b_mid"}, {RefTable: "c_self"}}},
			"c_self": {Name: "c_self", FKs: []*FK{{RefTable: "c_self"}}},
			"v_view": {Name: "v_view", View: true},
		},
	}
	got := s.TopoOrder()
	want := []string{"a_root", "b_mid", "c_self", "z_leaf"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("TopoOrder() = %v, want %v", got, want)
	}
}

func TestParseCheckDomainsPostgresNormalization(t *testing.T) {
	cases := []struct {
		def     string
		wantCol string
		wantVal []string
	}{
		{
			def:     `CHECK ((status = ANY (ARRAY['open'::text, 'frozen'::text, 'closed'::text])))`,
			wantCol: "status",
			wantVal: []string{"open", "frozen", "closed"},
		},
		{
			def:     `CHECK (((role)::text = ANY ((ARRAY['admin'::character varying, 'member'::character varying])::text[])))`,
			wantCol: "role",
			wantVal: []string{"admin", "member"},
		},
		{
			def:     `CHECK ((tier = ANY (ARRAY[1, 2, 3])))`,
			wantCol: "tier",
			wantVal: []string{"1", "2", "3"},
		},
		{
			def:     `CHECK (kind IN ('a', 'b'))`,
			wantCol: "kind",
			wantVal: []string{"a", "b"},
		},
	}
	for _, tc := range cases {
		got := parseCheckDomains(tc.def)
		if len(got) != 1 || got[0].col != tc.wantCol || !reflect.DeepEqual(got[0].vals, tc.wantVal) {
			t.Errorf("parseCheckDomains(%q) = %+v, want col=%q vals=%v", tc.def, got, tc.wantCol, tc.wantVal)
		}
	}
}

func TestSQLParsePostgresFeatures(t *testing.T) {
	// Qualified table + cast + RETURNING
	d, _ := ParseStatement(`UPDATE public.account SET status = 'closed'::account_status WHERE id = $1::uuid RETURNING id`)
	if d == nil || d.Kind != "UPDATE" || d.Table != "account" {
		t.Fatalf("UPDATE public.account: %+v", d)
	}
	if len(d.Set) != 1 || d.Set[0].Col != "status" || d.Set[0].Val != (ValExpr{Kind: "const", Text: "closed"}) {
		t.Fatalf("UPDATE Set = %+v", d.Set)
	}
	if len(d.WhereAtoms) != 1 || d.WhereAtoms[0].Col != "id" || d.WhereAtoms[0].Vals[0] != (ValExpr{Kind: "param", Text: "$1"}) {
		t.Fatalf("UPDATE WhereAtoms = %+v", d.WhereAtoms)
	}

	// WITH ... UPDATE
	d2, reads2 := ParseStatement(`WITH target AS (SELECT id FROM public.account WHERE id = $1 FOR UPDATE) UPDATE public.account SET balance = balance - $2 WHERE id IN (SELECT id FROM target)`)
	if d2 == nil || d2.Kind != "UPDATE" || d2.Table != "account" {
		t.Fatalf("WITH ... UPDATE: %+v (reads=%v)", d2, reads2)
	}

	// Data-modifying CTE: WITH u AS (INSERT INTO public.entry ...) SELECT * FROM u
	d3, _ := ParseStatement(`WITH ins AS (INSERT INTO public.entry (account_id, amount) VALUES ($1, $2) RETURNING id) SELECT id FROM ins`)
	if d3 == nil || d3.Kind != "INSERT" || d3.Table != "entry" {
		t.Fatalf("WITH (INSERT) SELECT: %+v", d3)
	}

	// Refs with public.<table>, pre.<table>, and FOR UPDATE (must not treat FOR as alias)
	r := Refs(`SELECT a.id FROM public.account a JOIN pre.account o ON o.id = a.id WHERE o.status = 'closed' FOR UPDATE OF a`)
	if !reflect.DeepEqual(r.Tables, []string{"account"}) || !reflect.DeepEqual(r.Pre, []string{"account"}) {
		t.Fatalf("Refs = %+v", r)
	}
	if _, badAlias := r.Alias["for"]; badAlias {
		t.Fatalf("FOR wrongly captured as table alias: %+v", r.Alias)
	}
}

func TestCodegenRejectsDBLessConstructor(t *testing.T) {
	dir := t.TempDir()
	// Create a small synthetic Go + sqlc module with:
	// 1. store.Store having unexported db *sql.DB and dangerous Open(ctx, dsn) (*Store, error) (no DB param).
	//    When wired inside package store, construct() must REJECT Open() and fall back to literal &Store{db: db}!
	// 2. app.Service holding an unexported *store.Store from another package (cannot inject unexported field),
	//    with dangerous NewFromDSN(ctx, dsn) (*Service, error). entryWrapper must REJECT wiring it (unwired)
	//    and NEVER generate store.Open(...) or NewFromDSN(...)!
	write := func(rel, content string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module secwire\n\ngo 1.27\n")
	write("sqlc.yaml", "version: '2'\nsql:\n  - engine: sqlite\n    queries: queries.sql\n    schema: schema.sql\n    gen:\n      go:\n        package: db\n        out: internal/db\n")
	write("schema.sql", "CREATE TABLE item (id INTEGER PRIMARY KEY);\n")
	write("queries.sql", "-- name: Touch :exec\nINSERT INTO item (id) VALUES (?);\n")
	write("internal/db/db.go", `package db
import ("context"; "database/sql")
type Queries struct { db *sql.DB }
func New(d *sql.DB) *Queries { return &Queries{db: d} }
func (q *Queries) Touch(ctx context.Context, id int64) error { _, err := q.db.ExecContext(ctx, "INSERT INTO item (id) VALUES (?)", id); return err }
`)
	write("store/store.go", `package store
import ("context"; "database/sql"; "secwire/internal/db")
type Store struct { db *sql.DB }
func Open(ctx context.Context, dsn string) (*Store, error) { panic("must never be called") }
func (s *Store) Do(ctx context.Context, id int64) error { return db.New(s.db).Touch(ctx, id) }
`)
	write("app/app.go", `package app
import ("context"; "secwire/store")
type Service struct { st *store.Store }
func NewFromDSN(ctx context.Context, dsn string) (*Service, error) { panic("must never be called") }
func (s *Service) Run(ctx context.Context, id int64) error { return s.st.Do(ctx, id) }
`)

	p, err := LoadProject(dir)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	a, err := Analyze(p)
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	work := t.TempDir()
	h, err := a.generate(work, a.Entries, "sqlite", false)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}

	// store.Store.Do MUST be wired via literal &Store{db: db}, NEVER calling Open(...).
	// app.Service.Run MUST be wired via generated cross-package factory store.PlotholeWireStore(...),
	// NEVER calling store.Open(...) or NewFromDSN(...).
	var storeWired, appWired bool
	for _, e := range h.entries {
		if e.Key == "store.Store.Do" {
			storeWired = true
		}
		if e.Key == "app.Service.Run" {
			appWired = true
		}
	}
	if !storeWired {
		t.Fatalf("expected store.Store.Do to be wired via literal fallback; unwired=%v", h.unwired)
	}
	if !appWired {
		t.Fatalf("expected app.Service.Run to be wired via cross-package PlotholeWireStore; unwired=%v", h.unwired)
	}
	genStoreFile := h.overlay[filepath.Join(dir, "store", "zz_plothole_gen.go")]
	srcBytes, err := os.ReadFile(genStoreFile)
	if err != nil {
		t.Fatalf("read generated store wrapper: %v", err)
	}
	src := string(srcBytes)
	if strings.Contains(src, "Open(") {
		t.Fatalf("generated store code dangerously called Open():\n%s", src)
	}
	if !strings.Contains(src, "&Store{db: db}") {
		t.Fatalf("expected literal fallback &Store{db: db}, got:\n%s", src)
	}
	if !strings.Contains(src, "func PlotholeWireStore(") {
		t.Fatalf("expected cross-package factory PlotholeWireStore in store overlay, got:\n%s", src)
	}
	genAppFile := h.overlay[filepath.Join(dir, "app", "zz_plothole_gen.go")]
	appBytes, err := os.ReadFile(genAppFile)
	if err != nil {
		t.Fatalf("read generated app wrapper: %v", err)
	}
	appSrc := string(appBytes)
	if strings.Contains(appSrc, "NewFromDSN(") || strings.Contains(appSrc, "Open(") {
		t.Fatalf("generated app code dangerously called DB-less constructor:\n%s", appSrc)
	}
	if !strings.Contains(appSrc, "PlotholeWireStore(ctx, db, pg)") {
		t.Fatalf("expected app overlay to call PlotholeWireStore(ctx, db, pg), got:\n%s", appSrc)
	}
}

func TestSanitizedChildEnv(t *testing.T) {
	t.Setenv("PGHOST", "prod.example.com")
	t.Setenv("PGPASSWORD", "secret")
	t.Setenv("DATABASE_URL", "postgres://prod")
	t.Setenv("MY_CUSTOM_DSN", "postgres://custom")
	env := sanitizedChildEnv("MY_CUSTOM_DSN", "PLOTHOLE_PG_ADMIN_DSN=postgres://admin")
	var hasAdmin bool
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "PG") || k == "DATABASE_URL" || k == "MY_CUSTOM_DSN" {
			t.Fatalf("leaked forbidden env var %q in child env", k)
		}
		if kv == "PLOTHOLE_PG_ADMIN_DSN=postgres://admin" {
			hasAdmin = true
		}
	}
	if !hasAdmin {
		t.Fatalf("missing PLOTHOLE_PG_ADMIN_DSN in sanitized child env")
	}
}

func TestConfigPhase4Checks(t *testing.T) {
	dir := t.TempDir()

	// Defaults: fail_on includes idempotency; clock disabled when step omitted.
	defPath := filepath.Join(dir, "def.yaml")
	if err := os.WriteFile(defPath, []byte("version: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	defCfg, err := LoadConfig(defPath)
	if err != nil {
		t.Fatalf("LoadConfig(def): %v", err)
	}
	wantFailOn := []string{"reachable", "race", "partial", "idempotency", "fault"}
	if !reflect.DeepEqual(defCfg.Policy.FailOn, wantFailOn) {
		t.Fatalf("default FailOn = %v, want %v", defCfg.Policy.FailOn, wantFailOn)
	}
	if defCfg.Checks.Clock.Step != "" || defCfg.Checks.Clock.StepDuration != 0 || defCfg.Checks.Clock.MaxSteps != nil {
		t.Fatalf("expected disabled clock by default, got %+v", defCfg.Checks.Clock)
	}

	// Valid checks.idempotency + checks.clock with default max_steps=2.
	okPath := filepath.Join(dir, "ok.yaml")
	okYAML := `version: 1
checks:
  idempotency:
    - "coupons.Service.Redeem"
    - "^coupons\\.Service\\.Cancel$"
  clock:
    step: 24h
`
	if err := os.WriteFile(okPath, []byte(okYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(okPath)
	if err != nil {
		t.Fatalf("LoadConfig(ok): %v", err)
	}
	if len(cfg.Checks.Idempotency) != 2 || cfg.Checks.Clock.StepDuration != 24*time.Hour ||
		cfg.Checks.Clock.MaxSteps == nil || *cfg.Checks.Clock.MaxSteps != 2 {
		t.Fatalf("unexpected checks config: %+v", cfg.Checks)
	}
	opts := cfg.CheckOpts()
	if len(opts.Checks.Idempotency) != 2 || opts.Checks.Clock.StepDuration != 24*time.Hour {
		t.Fatalf("CheckOpts did not propagate Checks: %+v", opts.Checks)
	}

	// Explicit max_steps: 0 must be preserved (not overwritten with default 2).
	zeroPath := filepath.Join(dir, "zero.yaml")
	if err := os.WriteFile(zeroPath, []byte("version: 1\nchecks:\n  clock:\n    step: 1h\n    max_steps: 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	zCfg, err := LoadConfig(zeroPath)
	if err != nil {
		t.Fatalf("LoadConfig(zero): %v", err)
	}
	if zCfg.Checks.Clock.MaxSteps == nil || *zCfg.Checks.Clock.MaxSteps != 0 {
		t.Fatalf("explicit max_steps=0 overwritten: %+v", zCfg.Checks.Clock)
	}

	// Invalid configurations must be rejected.
	for name, badYAML := range map[string]string{
		"empty_idem":     "version: 1\nchecks:\n  idempotency: ['']\n",
		"bad_idem_regex": "version: 1\nchecks:\n  idempotency: ['[unclosed']\n",
		"bad_clock_step": "version: 1\nchecks:\n  clock:\n    step: notadur\n",
		"zero_step":      "version: 1\nchecks:\n  clock:\n    step: 0s\n",
		"neg_step":       "version: 1\nchecks:\n  clock:\n    step: -1h\n",
		"neg_max_steps":  "version: 1\nchecks:\n  clock:\n    step: 1h\n    max_steps: -1\n",
		"unknown_checks": "version: 1\nchecks:\n  bogus: true\n",
		"unknown_clock":  "version: 1\nchecks:\n  clock:\n    bogus: 1\n",
	} {
		p := filepath.Join(dir, name+".yaml")
		if err := os.WriteFile(p, []byte(badYAML), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadConfig(p); err == nil {
			t.Errorf("%s: expected validation error, got nil", name)
		}
	}
}

func TestReportIdempotencyPolicyAndFormat(t *testing.T) {
	invs := []*Invariant{{Name: "r1", Doc: "rule 1"}}
	sp := &SeedSpace{Root: "coupon", Tables: []*coneTable{{T: &Table{Name: "coupon"}, Vars: []*Column{{Name: "status"}}}}}
	actions := []planAction{
		{Entry: "coupons.Service.Redeem", Idempotent: true},
		{Entry: AdvanceClockEntry},
	}
	h := &harness{unwired: map[string]string{}}
	res := &results{
		nodes: map[int]*rNode{
			0: {ID: 0, Parent: -1, Action: -1, Seed: "i0", Reach: true},
			1: {ID: 1, Parent: 0, Action: 0, Args: "1", Depth: 1, Reach: true},
		},
		idems: []*rOut{
			{
				Type:    "idempotency",
				From:    1,
				Action:  0,
				Args:    "1",
				Before:  []string{"coupon(status=redeemed uses==1×1)"},
				After:   []string{"coupon(status=redeemed uses==2×1)"},
				Log:     []string{"BEGIN", "GetCoupon", "MarkRedeemed", "COMMIT"},
				Changed: true,
			},
		},
		stats: map[int]map[string]any{
			0: {"runs": float64(2)},
		},
		violCount: map[string]int{},
		reachViol: map[string]int{},
	}

	// Without "idempotency" in fail_on, report must not fail.
	rep := buildReport(invs, sp, nil, actions, h, res, time.Second, time.Second, PolicyCfg{FailOn: []string{"reachable", "race"}})
	if rep.Failed {
		t.Fatalf("expected Failed=false when fail_on excludes idempotency, got reasons=%v", rep.FailReasons)
	}
	if len(rep.Idempotency) != 1 {
		t.Fatalf("Idempotency len = %d, want 1", len(rep.Idempotency))
	}
	id := rep.Idempotency[0]
	if id.Entry != "coupons.Service.Redeem" || id.Seed != "i0" || !id.StateChanged ||
		!reflect.DeepEqual(id.Trace, []string{"coupons.Service.Redeem(1)"}) {
		t.Fatalf("unexpected ReportIdempotency: %+v", id)
	}
	// Synthetic AdvanceClock action must not inflate Summary.Actions.
	if rep.Summary.Actions != 1 {
		t.Fatalf("Summary.Actions = %d, want 1 (excluding synthetic AdvanceClock)", rep.Summary.Actions)
	}

	// With "idempotency" in fail_on, EvaluatePolicy must fail with the exact reason.
	rep.EvaluatePolicy(PolicyCfg{FailOn: []string{"idempotency"}})
	if !rep.Failed || !reflect.DeepEqual(rep.FailReasons, []string{"non-idempotent entrypoint: coupons.Service.Redeem"}) {
		t.Fatalf("EvaluatePolicy(idempotency) failed=%v reasons=%v", rep.Failed, rep.FailReasons)
	}

	// FormatText must render NON-IDEMPOTENT section cleanly.
	var txt bytes.Buffer
	if err := FormatText(&txt, rep); err != nil {
		t.Fatalf("FormatText: %v", err)
	}
	for _, want := range []string{
		"NON-IDEMPOTENT coupons.Service.Redeem",
		"reach: initial state i0 → coupons.Service.Redeem(1)",
		"call:  coupons.Service.Redeem(1)",
		"ran:   BEGIN → GetCoupon → MarkRedeemed → COMMIT",
		"*uses==2",
	} {
		if !strings.Contains(txt.String(), want) {
			t.Errorf("FormatText output missing %q:\n%s", want, txt.String())
		}
	}

	// FormatJSON round-trip must preserve Idempotency and FailReasons.
	var jbuf bytes.Buffer
	if err := FormatJSON(&jbuf, rep); err != nil {
		t.Fatalf("FormatJSON: %v", err)
	}
	var decoded Report
	if err := json.Unmarshal(jbuf.Bytes(), &decoded); err != nil {
		t.Fatalf("JSON unmarshal: %v", err)
	}
	if !decoded.Failed || len(decoded.Idempotency) != 1 || decoded.Idempotency[0].Entry != "coupons.Service.Redeem" || !decoded.Idempotency[0].StateChanged {
		t.Fatalf("unexpected JSON round-trip: %+v", decoded)
	}
}

func TestCodegenWiresClockToContext(t *testing.T) {
	p, err := LoadProject(filepath.Join("..", "..", "testdata", "clock_idem"))
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	a, err := Analyze(p)
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	work := t.TempDir()
	h, err := a.generate(work, a.Entries, "sqlite", false)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	var found bool
	for _, localPath := range h.overlay {
		if !strings.HasSuffix(localPath, ".go") || strings.HasSuffix(localPath, "registry.go") || strings.HasSuffix(localPath, "_test.go") {
			continue
		}
		b, err := os.ReadFile(localPath)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "Now: func() zztime.Time { return zzplothole.Now(ctx) }") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected generated wrapper to wire Service.Now to zzplothole.Now(ctx)")
	}
}

func TestAnalyzeEmitInterfaceQuerier(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.com/ifaceapp\n\ngo 1.27\n",
		"sqlc.yaml": `version: "2"
sql:
  - engine: sqlite
    queries: db/queries.sql
    schema: db/schema.sql
    gen:
      go:
        package: db
        out: internal/db
        emit_interface: true
`,
		"db/schema.sql": `CREATE TABLE item (
  id INTEGER PRIMARY KEY,
  status TEXT NOT NULL CHECK (status IN ('open', 'closed'))
);
`,
		"db/queries.sql": `-- name: UpdateItemStatus :exec
UPDATE item SET status = ? WHERE id = ?;
`,
		"internal/db/db.go": `package db

import "context"
import "database/sql"

type DBTX interface {
	ExecContext(context.Context, string, ...interface{}) (sql.Result, error)
}

type Querier interface {
	UpdateItemStatus(ctx context.Context, status string, id int64) error
}

type Queries struct{ db DBTX }

func New(db DBTX) *Queries { return &Queries{db: db} }

func (q *Queries) UpdateItemStatus(ctx context.Context, status string, id int64) error {
	_, err := q.db.ExecContext(ctx, "UPDATE item SET status = ? WHERE id = ?", status, id)
	return err
}

var _ Querier = (*Queries)(nil)
`,
		"svc/svc.go": `package svc

import (
	"context"
	"example.com/ifaceapp/internal/db"
)

type Service struct {
	q db.Querier
}

func NewService(q db.Querier) *Service { return &Service{q: q} }

func (s *Service) Close(ctx context.Context, id int64) error {
	return s.q.UpdateItemStatus(ctx, "closed", id)
}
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
	var found *Entry
	for _, e := range a.Entries {
		if e.Key == "svc.Service.Close" {
			found = e
			break
		}
	}
	if found == nil {
		t.Fatalf("expected svc.Service.Close to be discovered through db.Querier interface; entries=%v", entryKeys(a.Entries))
	}
	if !found.WritesTable("item") {
		t.Fatalf("expected svc.Service.Close to write table item, writes=%v", found.Writes)
	}
	h, err := a.generate(t.TempDir(), []*Entry{found}, "sqlite", false)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if len(h.entries) != 1 || len(h.unwired) != 0 {
		t.Fatalf("expected svc.Service.Close wired cleanly via db.Querier; wired=%d unwired=%v", len(h.entries), h.unwired)
	}
}

func TestAnalyzePackageLevelFunctions(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.com/pkgfn\n\ngo 1.27\n",
		"sqlc.yaml": `version: "2"
sql:
  - engine: sqlite
    queries: db/queries.sql
    schema: db/schema.sql
    gen:
      go:
        package: db
        out: internal/db
`,
		"db/schema.sql": `CREATE TABLE policy (
  id INTEGER PRIMARY KEY,
  status TEXT NOT NULL CHECK (status IN ('active', 'expired'))
);
`,
		"db/queries.sql": `-- name: MarkExpired :exec
UPDATE policy SET status = 'expired' WHERE id = ?;
`,
		"internal/db/db.go": `package db

import "context"
import "database/sql"

type Queries struct{ db *sql.DB }

func New(db *sql.DB) *Queries { return &Queries{db: db} }

func (q *Queries) MarkExpired(ctx context.Context, id int64) error {
	_, err := q.db.ExecContext(ctx, "UPDATE policy SET status = 'expired' WHERE id = ?", id)
	return err
}
`,
		"jobs/expire.go": `package jobs

import (
	"context"
	"database/sql"
	"time"
	"example.com/pkgfn/internal/db"
)

func Expire(ctx context.Context, conn *sql.DB, now time.Time) (int, error) {
	if err := db.New(conn).MarkExpired(ctx, 1); err != nil {
		return 0, err
	}
	return 1, nil
}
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
	var found *Entry
	for _, e := range a.Entries {
		if e.Key == "jobs.Expire" {
			found = e
			break
		}
	}
	if found == nil {
		t.Fatalf("expected package-level function jobs.Expire to be discovered; entries=%v", entryKeys(a.Entries))
	}
	if !found.WritesTable("policy") {
		t.Fatalf("expected jobs.Expire to write policy")
	}
	h, err := a.generate(t.TempDir(), []*Entry{found}, "sqlite", false)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if len(h.entries) != 1 || len(h.unwired) != 0 {
		t.Fatalf("expected jobs.Expire wired cleanly; wired=%d unwired=%v", len(h.entries), h.unwired)
	}
	// Verify generated wrapper passes db handle and clock/args directly.
	var genSrc string
	for _, lp := range h.overlay {
		if strings.HasSuffix(lp, "jobs.go") {
			b, _ := os.ReadFile(lp)
			genSrc = string(b)
		}
	}
	if !strings.Contains(genSrc, "Expire(") {
		t.Fatalf("expected wrapper calling Expire(...), got:\n%s", genSrc)
	}
}

// TestAnalyzeHandWrittenCodeInSqlcPackage models techschool/simplebank: a hand-written Store
// embedding *Queries lives in the sqlc output package. Its own methods are entrypoints (reached
// through an execTx-style closure); the query methods it promotes from *Queries are not, and the
// generated query text constants never become input domain values.
func TestAnalyzeHandWrittenCodeInSqlcPackage(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.com/store\n\ngo 1.27\n",
		"sqlc.yaml": `version: "2"
sql:
  - engine: sqlite
    queries: db/queries.sql
    schema: db/schema.sql
    gen:
      go:
        package: db
        out: internal/db
`,
		"db/schema.sql": `CREATE TABLE policy (
  id INTEGER PRIMARY KEY,
  status TEXT NOT NULL CHECK (status IN ('active', 'expired'))
);
`,
		"db/queries.sql": `-- name: MarkExpired :exec
UPDATE policy SET status = 'expired' WHERE id = ?;
`,
		"internal/db/db.go": `// Code generated by sqlc. DO NOT EDIT.

package db

import "context"
import "database/sql"

type DBTX interface {
	ExecContext(context.Context, string, ...interface{}) (sql.Result, error)
}

type Queries struct{ db DBTX }

func New(db DBTX) *Queries { return &Queries{db: db} }

func (q *Queries) WithTx(tx *sql.Tx) *Queries { return &Queries{db: tx} }

const markExpired = "UPDATE policy SET status = 'expired' WHERE id = ?"

func (q *Queries) MarkExpired(ctx context.Context, id int64) error {
	_, err := q.db.ExecContext(ctx, markExpired, id)
	return err
}
`,
		"internal/db/store.go": `package db

import (
	"context"
	"database/sql"
)

const reasonManual = "manual"

type Store struct {
	*Queries
	conn *sql.DB
}

func NewStore(conn *sql.DB) *Store { return &Store{Queries: New(conn), conn: conn} }

func (s *Store) execTx(ctx context.Context, fn func(*Queries) error) error {
	tx, err := s.conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(s.WithTx(tx)); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *Store) ExpireTx(ctx context.Context, id int64, reason string) error {
	return s.execTx(ctx, func(q *Queries) error {
		if reason == reasonManual {
			return nil
		}
		return q.MarkExpired(ctx, id)
	})
}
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
	keys := entryKeys(a.Entries)
	var found *Entry
	for _, e := range a.Entries {
		switch e.Key {
		case "db.Store.ExpireTx":
			found = e
		case "db.Store.MarkExpired", "db.Queries.MarkExpired", "db.Store.WithTx":
			t.Errorf("generated or promoted query method %s became an entrypoint; entries=%v", e.Key, keys)
		}
	}
	if found == nil {
		t.Fatalf("expected hand-written db.Store.ExpireTx to be discovered; entries=%v", keys)
	}
	if !found.WritesTable("policy") {
		t.Fatalf("expected db.Store.ExpireTx to write policy through its execTx closure")
	}
	var consts []string
	for _, c := range a.consts {
		consts = append(consts, c.Name())
	}
	if !slices.Contains(consts, "reasonManual") || slices.Contains(consts, "markExpired") {
		t.Fatalf("consts = %v, want the hand-written reasonManual and not the generated markExpired", consts)
	}
	h, err := a.generate(t.TempDir(), []*Entry{found}, "sqlite", false)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if len(h.entries) != 1 || len(h.unwired) != 0 {
		t.Fatalf("expected db.Store.ExpireTx wired cleanly; wired=%d unwired=%v", len(h.entries), h.unwired)
	}
}

func TestSeedGenFormatCheckAndUniqueFill(t *testing.T) {
	// Models cn-raven's CHECK constraints on cpf, email, and phone in both cone and catalog roles.
	schemaSQL := `
CREATE TABLE users (
  id TEXT PRIMARY KEY,
  cpf TEXT NOT NULL UNIQUE CHECK (length(cpf) = 11 AND cpf GLOB '[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]'),
  email TEXT NOT NULL UNIQUE CHECK (email LIKE '%@%.%'),
  phone TEXT NOT NULL DEFAULT '' CHECK (phone = '' OR phone GLOB '+[1-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]*'),
  active INTEGER NOT NULL DEFAULT 1 CHECK (active IN (0, 1))
);
CREATE TABLE service_profiles (
  user_id TEXT NOT NULL REFERENCES users(id),
  client_id TEXT NOT NULL,
  status TEXT NOT NULL CHECK (status IN ('active', 'revoked')),
  PRIMARY KEY (user_id, client_id)
);
`
	s, db, err := LoadSchema([]string{schemaSQL})
	if err != nil {
		t.Fatalf("LoadSchema: %v", err)
	}
	defer db.Close()

	// Case 1: users is a catalog table (referenced by cone table service_profiles) with 2+ unique rows.
	invsCatalog := []*Invariant{{
		Name: "no_revoked",
		SQL:  "SELECT user_id FROM service_profiles WHERE status = 'revoked'",
		Refs: Refs("SELECT user_id FROM service_profiles WHERE status = 'revoked'"),
	}}
	sg := &SeedGen{S: s, Invs: invsCatalog, Now: "2026-01-01 00:00:00", MaxChildren: 2, MaxSeeds: 100, MaxCand: 10000}
	seeds, _, err := sg.Generate(db)
	if err != nil {
		t.Fatalf("Generate (users as catalog): %v", err)
	}
	if len(seeds) == 0 {
		t.Fatalf("expected >0 seeds when users has regex/format CHECK constraints")
	}

	// Case 2: users is itself in the cone.
	s2, db2, err := LoadSchema([]string{schemaSQL})
	if err != nil {
		t.Fatalf("LoadSchema 2: %v", err)
	}
	defer db2.Close()
	invsCone := []*Invariant{{
		Name: "inactive_profile",
		SQL:  "SELECT u.id FROM users u JOIN service_profiles p ON p.user_id = u.id WHERE u.active = 0 AND p.status = 'active'",
		Refs: Refs("SELECT u.id FROM users u JOIN service_profiles p ON p.user_id = u.id WHERE u.active = 0 AND p.status = 'active'"),
	}}
	sg2 := &SeedGen{S: s2, Invs: invsCone, Now: "2026-01-01 00:00:00", MaxChildren: 2, MaxSeeds: 100, MaxCand: 10000}
	seeds2, _, err := sg2.Generate(db2)
	if err != nil {
		t.Fatalf("Generate (users in cone): %v", err)
	}
	if len(seeds2) == 0 {
		t.Fatalf("expected >0 legal seeds when users is in cone with format CHECK constraints")
	}
}

func TestInputGenColDomainScopedToEntry(t *testing.T) {
	s, db, err := LoadSchema([]string{`
		CREATE TABLE instalador (
			id INTEGER PRIMARY KEY,
			etapa TEXT NOT NULL CHECK (etapa IN ('sem_cidades', 'ativo'))
		);
		CREATE TABLE ciclo (
			id INTEGER PRIMARY KEY,
			aba TEXT NOT NULL CHECK (aba IN ('conferencia', 'pagamento'))
		);
	`})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Entry only touches ciclo, NOT instalador.
	entry := &Entry{
		Key:       "ciclos.Service.Check",
		Writes:    map[string]*Query{"q1": {DML: &DML{Kind: "UPDATE", Table: "ciclo"}}},
		Reads:     map[string]*Query{"q2": {Reads: []string{"ciclo"}}},
		StrConsts: map[string]bool{"conferencia": true, "pagamento": true},
	}
	ig := newInputGen(s, entry, nil, nil, nil, "ciclo")
	// Even for a generic string parameter (not matching column name 'etapa'), unrelated domain values must not leak.
	for _, v := range ig.strs {
		if v == "sem_cidades" || v == "ativo" {
			t.Fatalf("unrelated table domain value %q leaked into ig.strs: %v", v, ig.strs)
		}
	}
	// And for a column name only present on an unrelated table (etapa), colDomain must not leak it.
	if dom := ig.colDomain["etapa"]; len(dom) > 0 {
		t.Fatalf("unrelated table column 'etapa' leaked into colDomain: %v", dom)
	}
}

func TestHarnessCommonSQLAndOverlap(t *testing.T) {
	if !hasImplicitSideEffects([]string{"CREATE TABLE a (id INT); CREATE TRIGGER tr AFTER DELETE ON a BEGIN SELECT 1; END;"}) {
		t.Fatalf("expected CREATE TRIGGER to disable race pruning")
	}
	if !hasImplicitSideEffects([]string{"CREATE TABLE b (id INT REFERENCES a(id) ON DELETE CASCADE);"}) {
		t.Fatalf("expected ON DELETE CASCADE to disable race pruning")
	}
	if hasImplicitSideEffects([]string{"CREATE TABLE a (id INT PRIMARY KEY); CREATE TABLE b (id INT REFERENCES a(id));"}) {
		t.Fatalf("expected plain FK without cascade/trigger to allow race pruning")
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module commontest\n\ngo 1.27\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"types.go", "sqlutil.go", "content.go"} {
		src, err := renderTemplateFile("templates/runtime/"+name, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), src, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "dump.go"), []byte("package run\n\ntype plotholeDumpData = []string\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testSrc := `package run

import "testing"

func TestCommonRuntimeHelpers(t *testing.T) {
	// 1. Overlap checks
	a := plotholeAction{WriteTables: []string{"orders"}, ReadTables: []string{"orders"}}
	b := plotholeAction{WriteTables: []string{"catalog"}, ReadTables: []string{"catalog"}}
	c := plotholeAction{WriteTables: []string{"payment"}, ReadTables: []string{"orders"}}
	if plotholeActionsOverlap(a, b) {
		t.Fatalf("expected disjoint actions (orders vs catalog) not to overlap")
	}
	if !plotholeActionsOverlap(a, c) {
		t.Fatalf("expected write/read overlap on orders")
	}
	if !plotholeActionsOverlap(a, a) {
		t.Fatalf("expected self-overlap on orders")
	}

	// 2. Auto-updated columns
	if !plotholeIsAutoUpdatedCol("editado_em") || !plotholeIsAutoUpdatedCol("updated_at") {
		t.Fatalf("expected editado_em and updated_at to be recognized as auto-updated")
	}

	// 3. SQL statement classifier soundness (block comments, multi-stmt, DDL/PRAGMA/CALL, PG impure calls)
	cases := []struct {
		name     string
		sql      string
		isPG     bool
		wantKind string
		wantMayW bool
	}{
		{"plain_select_sqlite", "SELECT id FROM account WHERE id = ?", false, "read", false},
		{"plain_select_pg", "-- name: GetAccount :one\nSELECT COALESCE(SUM(amount), 0), COUNT(*) FROM ledger WHERE account_id = $1;", true, "read", false},
		{"select_with_lower_any_pg", "SELECT id FROM users WHERE lower(email) = lower($1) AND id = ANY($2::uuid[]) FOR UPDATE", true, "read", false},
		{"select_pure_cte_pg", "WITH x AS (SELECT id FROM account WHERE status = 'open') SELECT COUNT(*) FROM x", true, "read", false},
		{"block_comment_update_sqlite", "/* leading comment */ UPDATE account SET balance = 0 WHERE id = 1", false, "write", true},
		{"nested_block_comment_update_pg", "/* outer /* inner */ still */ UPDATE account SET balance = 0", true, "write", true},
		{"multi_stmt_write_sqlite", "SELECT 1; UPDATE account SET balance = 0", false, "write", true},
		{"multi_stmt_write_pg", "SELECT 1; DELETE FROM account", true, "write", true},
		{"semicolon_in_string_lit_pg", "SELECT 'a; UPDATE x SET y=1' FROM account WHERE id = $1", true, "read", false},
		{"pragma_sqlite", "PRAGMA foreign_keys = OFF", false, "other", true},
		{"ddl_create_pg", "CREATE TEMP TABLE t (id int)", true, "write", true},
		{"call_proc_pg", "CALL debit_account($1, $2)", true, "write", true},
		{"do_block_pg", "DO $$ BEGIN PERFORM 1; END $$;", true, "write", true},
		{"set_session_pg", "SET LOCAL lock_timeout = '1s'", true, "other", true},
		{"pg_writing_func", "SELECT my_mutating_func($1)", true, "read", true},
		{"pg_nextval", "SELECT nextval('account_id_seq')", true, "read", true},
		{"pg_schema_qualified_func", "SELECT public.count(id) FROM account", true, "read", true},
		{"pg_catalog_pure_func", "SELECT pg_catalog.lower(email) FROM users", true, "read", false},
		{"with_insert_pg", "WITH ins AS (INSERT INTO ledger (amount) VALUES ($1) RETURNING id) SELECT id FROM ins", true, "write", true},
		{"begin_tx", "BEGIN ISOLATION LEVEL SERIALIZABLE", true, "begin", false},
		{"commit_tx", "COMMIT", true, "commit", false},
		{"rollback_tx", "ROLLBACK", true, "rollback", false},
		{"savepoint_tx", "ROLLBACK TO SAVEPOINT sp1", true, "savepoint", false},
	}
	for _, tc := range cases {
		kind, _, mayW := plotholeStmtKind(tc.sql, tc.isPG)
		if kind != tc.wantKind || mayW != tc.wantMayW {
			t.Errorf("%s: plotholeStmtKind(%q, pg=%v) = (%q, mayWrite=%v), want (%q, mayWrite=%v)",
				tc.name, tc.sql, tc.isPG, kind, mayW, tc.wantKind, tc.wantMayW)
		}
	}
}
`
	if err := os.WriteFile(filepath.Join(dir, "common_test.go"), []byte(testSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	cmp := `package run

import "testing"

func TestCompare(t *testing.T) {
	c := plotholeCompare{
		pks: map[string][]string{"task": {"id"}, "event": {"id"}, "outbox": {"id"}, "worker": {"id"}},
		fks: map[string]map[string]string{"event": {"task_id": "task", "worker": "worker", "worker_id": "worker"}},
	}
	row := func(table string, kv ...string) plotholeRowData {
		r := plotholeRowData{table: table}
		for i := 0; i < len(kv); i += 2 {
			r.cols, r.vals = append(r.cols, kv[i]), append(r.vals, kv[i+1])
		}
		return r
	}
	made := func(id, worker, payload, qty string) plotholeDelta {
		return plotholeDelta{add: []plotholeRowData{
			row("task", "id", id, "qty", qty),
			row("event", "id", id, "task_id", id, "worker_id", worker),
			row("outbox", "id", id, "payload", payload),
		}}
	}
	usual := made("2", "1", "{\"task\":2,\"n\":5}", "2")
	for _, tc := range []struct {
		name string
		d    plotholeDelta
		want bool
	}{
		{"identical", made("2", "1", "{\"task\":2,\"n\":5}", "2"), true},
		{"the sequence moved on", made("3", "1", "{\"task\":3,\"n\":5}", "2"), true},
		{"another worker", made("2", "2", "{\"task\":2,\"n\":5}", "2"), false},
		{"another number in the text", made("3", "1", "{\"task\":3,\"n\":6}", "2"), false},
		{"another quantity, equal to the new id", made("3", "1", "{\"task\":3,\"n\":5}", "3"), false},
	} {
		if got := c.same(usual, tc.d); got != tc.want {
			t.Errorf("%s: same = %v", tc.name, got)
		}
	}
	half := plotholeDelta{add: []plotholeRowData{row("task", "id", "2", "qty", "2"), row("log", "text", "failed")}}
	if !c.shares(half, usual) {
		t.Error("the task that stayed is part of the usual work")
	}
	if c.shares(plotholeDelta{add: []plotholeRowData{row("log", "text", "failed")}}, usual) {
		t.Error("a log line is not part of the usual work")
	}
	gone := plotholeDelta{del: []plotholeRowData{row("task", "id", "1", "qty", "2")}}
	if l := c.lacks(gone, plotholeDelta{}, &plotholePlan{}); len(l) != 1 || l[0] != "the removal of task(id=1 qty=2)" {
		t.Errorf("lacks = %q", l)
	}
}
`
	if err := os.WriteFile(filepath.Join(dir, "compare_test.go"), []byte(cmp), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "test", "-v", ".")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("common runtime template test failed: %v\n%s", err, out)
	}
}

func TestSQLParseCTEUpdateSkipLocked(t *testing.T) {
	q := `
WITH next_job AS (
	SELECT id FROM job WHERE status = 'queued' ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED
)
UPDATE job SET status = 'running', attempts = attempts + 1
FROM next_job
WHERE job.id = next_job.id
RETURNING job.id;`
	d, reads := ParseStatement(q)
	if d == nil || d.Kind != "UPDATE" || d.Table != "job" {
		t.Fatalf("expected UPDATE on job, got d=%+v reads=%v", d, reads)
	}
	cols := d.Columns()
	if len(cols) != 2 || cols[0] != "status" || cols[1] != "attempts" {
		t.Fatalf("unexpected updated columns: %v", cols)
	}

	// SELECT ... FOR UPDATE OF u, p must be parsed as a read, not an UPDATE on table "of".
	selForUpd := `SELECT u.id FROM service_profiles p JOIN users u ON u.id = p.user_id WHERE p.client_id = $1 FOR UPDATE OF u, p;`
	d2, reads2 := ParseStatement(selForUpd)
	if d2 != nil {
		t.Fatalf("expected nil DML for SELECT ... FOR UPDATE OF, got %+v", d2)
	}
	if len(reads2) != 2 {
		t.Fatalf("expected 2 read tables, got %v", reads2)
	}
}

func entryKeys(es []*Entry) []string {
	out := make([]string, len(es))
	for i, e := range es {
		out[i] = e.Key
	}
	return out
}

func TestAnalyzeAndCodegenHTTPHandlers(t *testing.T) {
	p, err := LoadProject(filepath.Join("..", "..", "testdata", "http_api"))
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	a, err := Analyze(p)
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	byKey := map[string]*Entry{}
	for _, e := range a.Entries {
		byKey[e.Key] = e
	}
	for _, want := range []string{
		"api.Server.createProfile",
		"api.Server.updateContacts",
		"api.Server.verifyEmail",
		"api.Server.revokeProfile",
		"api.Server.touchProfile",
	} {
		e := byKey[want]
		if e == nil {
			t.Fatalf("missing HTTP handler entry %q; got %v", want, entryKeys(a.Entries))
		}
		if e.HTTP == nil {
			t.Fatalf("expected HTTP metadata on %q", want)
		}
	}
	upd := byKey["api.Server.updateContacts"]
	if upd.HTTP.Method != "PUT" || !strings.Contains(upd.HTTP.Pattern, "{local_subject}") {
		t.Fatalf("unexpected HTTP route for updateContacts: %+v", upd.HTTP)
	}
	if len(upd.HTTP.PathParams) != 1 || upd.HTTP.PathParams[0] != "local_subject" {
		t.Fatalf("unexpected PathParams for updateContacts: %v", upd.HTTP.PathParams)
	}
	if upd.HTTP.BodyType == nil {
		t.Fatalf("expected anonymous JSON body struct to be inferred for updateContacts through decode()")
	}
	h, err := a.generate(t.TempDir(), a.Entries, "sqlite", false)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if len(h.entries) != 5 || len(h.unwired) != 0 {
		t.Fatalf("expected all 5 HTTP handlers wired cleanly; wired=%d unwired=%v", len(h.entries), h.unwired)
	}
}

// Go-side domains: string constants compared with a struct field (==, !=, switch) become that
// exact field's (*types.Var) domain with a non-constant fallback; unrelated structs (and stdlib
// types like http.Request.Method) never collide on bare field names, and ""-only checks get none.
func TestAnalyzeFieldConsts(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.com/fieldconsts\n\ngo 1.27\n",
		"sqlc.yaml": `version: "2"
sql:
  - engine: sqlite
    queries: db/queries.sql
    schema: db/schema.sql
    gen:
      go:
        package: db
        out: internal/db
`,
		"db/schema.sql":  "CREATE TABLE policy (id INTEGER PRIMARY KEY, data TEXT NOT NULL);\n",
		"db/queries.sql": "-- name: SetData :exec\nUPDATE policy SET data = ? WHERE id = 1;\n",
		"internal/db/db.go": `package db

import "context"
import "database/sql"

type Queries struct{ db *sql.DB }

func New(db *sql.DB) *Queries { return &Queries{db: db} }

func (q *Queries) SetData(ctx context.Context, data string) error {
	_, err := q.db.ExecContext(ctx, "UPDATE policy SET data = ? WHERE id = 1", data)
	return err
}
`,
		"svc/svc.go": `package svc

import "net/http"

type Payload struct {
	Version string
	Channel *string
	Name    string
	Role    string
	Method  string
}

type Config struct {
	Name    string
	Version string
}

func (p Payload) valid() bool {
	return (p.Version == "" || p.Version == "B" || p.Version == "A") && p.Name != "" && p.Role != "superadmin"
}

func (c Config) isProd() bool {
	return c.Name == "prod"
}

func kindOK(r *http.Request) bool {
	return r.Method == "POST" && r.PathValue("kind") != "billing" && r.PathValue("kind") != ""
}

func channelOK(p *Payload) bool {
	switch *p.Channel {
	case "sms", "email":
		return true
	}
	return false
}

type Envelope[T any] struct {
	Kind string
	Body T
}

func genericKind[T any](e Envelope[T]) bool { return e.Kind == "pong" }

func HandleEnvelope(e Envelope[int]) bool { return e.Kind == "ping" || genericKind(e) }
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
	var payloadSt, cfgSt *types.Struct
	for _, n := range a.modNamed {
		switch n.Obj().Name() {
		case "Payload":
			payloadSt = n.Underlying().(*types.Struct)
		case "Config":
			cfgSt = n.Underlying().(*types.Struct)
		}
	}
	if payloadSt == nil || cfgSt == nil {
		t.Fatalf("missing Payload or Config struct in modNamed")
	}
	fieldByName := func(st *types.Struct, name string) *types.Var {
		for i := 0; i < st.NumFields(); i++ {
			if st.Field(i).Name() == name {
				return st.Field(i)
			}
		}
		t.Fatalf("field %s not found", name)
		return nil
	}
	pVersion := fieldByName(payloadSt, "Version")
	pChannel := fieldByName(payloadSt, "Channel")
	pName := fieldByName(payloadSt, "Name")
	pRole := fieldByName(payloadSt, "Role")
	pMethod := fieldByName(payloadSt, "Method")
	cName := fieldByName(cfgSt, "Name")
	cVersion := fieldByName(cfgSt, "Version")

	if got := strings.Join(a.fieldConsts[pVersion], ","); got != "A,B," {
		t.Fatalf("Payload.Version domain = %q, want A,B,", got)
	}
	if got := strings.Join(a.fieldConsts[pChannel], ","); got != "email,sms" {
		t.Fatalf("Payload.Channel domain (switch on *ptr field) = %q, want email,sms", got)
	}
	if got := strings.Join(a.fieldConsts[cName], ","); got != "prod" {
		t.Fatalf("Config.Name domain = %q, want prod", got)
	}
	// Isolation: unrelated structs and stdlib fields must not leak across *types.Var
	if d, ok := a.fieldConsts[pName]; ok {
		t.Fatalf("Payload.Name only compared with \"\" must have no domain (Config.Name leaked?), got %v", d)
	}
	if d, ok := a.fieldConsts[pMethod]; ok {
		t.Fatalf("Payload.Method must not inherit http.Request.Method domain, got %v", d)
	}
	if d, ok := a.fieldConsts[cVersion]; ok {
		t.Fatalf("Config.Version must not inherit Payload.Version domain, got %v", d)
	}

	ig := newInputGen(nil, nil, nil, nil, nil, "")
	ig.fieldConsts = a.fieldConsts
	// Payload.Version includes fallback "x" after constants
	if got := ig.altsForWithField(pVersion, "Version", types.Typ[types.String], 1); len(got) != 4 || got[0] != "A" || got[3] != "x" {
		t.Fatalf("altsForWithField(Payload.Version) = %v, want [A B \"\" x]", got)
	}
	// Denylist field Payload.Role keeps fallback "x" so accepted values are still tried
	if got := ig.altsForWithField(pRole, "Role", types.Typ[types.String], 1); len(got) != 2 || got[0] != "superadmin" || got[1] != "x" {
		t.Fatalf("altsForWithField(Payload.Role) = %v, want [superadmin x]", got)
	}
	// Payload.Name keeps formatValue instead of being shadowed by Config.Name == "prod"
	if got := ig.altsForWithField(pName, "Name", types.Typ[types.String], 1); len(got) == 0 || got[0] != "Fulano de Tal" {
		t.Fatalf("altsForWithField(Payload.Name) = %v, want Fulano de Tal first", got)
	}
	// Pointer field Payload.Channel works for non-HTTP structs too
	if got := ig.altsForWithField(pChannel, "Channel", pChannel.Type(), 1); len(got) != 4 || got[0] != nil || got[1] != "email" || got[3] != "x" {
		t.Fatalf("altsForWithField(Payload.Channel) = %v, want [<nil> email sms x]", got)
	}

	// Generic structs: comparisons in the generic body (Envelope[T]) and on an instance
	// (Envelope[int]) reach the field of the instance an entry would take as a parameter.
	// Holds because Analyze builds SSA with ssa.InstantiateGenerics and go/types canonicalizes
	// instances (same *types.Var for Envelope[int].Kind everywhere).
	var envKind *types.Var
	for fn := range ssautil.AllFunctions(a.Prog) {
		if fn.Name() == "HandleEnvelope" && fn.Signature.Params().Len() == 1 {
			envKind = fieldByName(fn.Signature.Params().At(0).Type().Underlying().(*types.Struct), "Kind")
		}
	}
	if envKind == nil {
		t.Fatal("HandleEnvelope not found")
	}
	if got := ig.altsForWithField(envKind, "Kind", types.Typ[types.String], 1); fmt.Sprint(got) != "[ping pong x]" {
		t.Fatalf("altsForWithField(Envelope[int].Kind) = %v, want [ping pong x]", got)
	}

	// r.PathValue("kind") != "billing": the compared constant (not "") is the path domain
	var pathConsts []string
	for fn := range ssautil.AllFunctions(a.Prog) {
		if fn.Name() != "kindOK" {
			continue
		}
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				if call, ok := ins.(*ssa.Call); ok && call.Call.StaticCallee() != nil && call.Call.StaticCallee().Name() == "PathValue" {
					pathConsts = append(pathConsts, comparedStringConsts(call)...)
				}
			}
		}
	}
	if got := strings.Join(pathConsts, ","); got != "billing" {
		t.Fatalf("PathValue compared constants = %q, want billing", got)
	}
}

// Body and struct variants change one field at a time, round-robin over fields, so a variant
// limit does not starve the last fields of the struct.
func TestJSONBodyAltsRoundRobin(t *testing.T) {
	str := types.Typ[types.String]
	st := types.NewStruct([]*types.Var{
		types.NewField(0, nil, "Email", str, false),
		types.NewField(0, nil, "Phone", str, false),
		types.NewField(0, nil, "Version", str, false),
	}, nil)
	ig := newInputGen(nil, nil, nil, nil, nil, "")
	ig.fieldConsts = map[*types.Var][]string{st.Field(2): {"A", ""}}
	extractChanged := func(alts []any) string {
		var changed []string
		def := alts[0].(map[string]any)
		for _, a := range alts[1:] {
			m := a.(map[string]any)
			for k, v := range m {
				if v != def[k] {
					changed = append(changed, fmt.Sprintf("%s=%v", k, v))
				}
			}
		}
		return strings.Join(changed, ",")
	}
	// defaults: Email=cliente@example.com, Phone=+5511987654321, Version=A
	want := "Email=x,Phone=11987654321,Version=,Phone=x,Version=x"
	if got := extractChanged(ig.jsonBodyAlts(st, 1)); got != want {
		t.Fatalf("jsonBodyAlts variant order = %s, want %s", got, want)
	}
	// Non-HTTP Go struct alts follow the same round-robin order
	if got := extractChanged(ig.alts(st, 1)); got != want {
		t.Fatalf("alts(Struct) variant order = %s, want %s", got, want)
	}
	// Tuple round-robin interleaves across positions rather than exhausting position 0 first
	tuples := roundRobinTupleAlts([][]any{{"a0", "a1", "a2"}, {"b0", "b1"}}, 4)
	if len(tuples) != 4 || tuples[1][0] != "a1" || tuples[2][1] != "b1" || tuples[3][0] != "a2" {
		t.Fatalf("roundRobinTupleAlts = %v, want [a0 b0], [a1 b0], [a0 b1], [a2 b0]", tuples)
	}
}

// HTTP inputs: path params come from the entity table other tables reference (not the
// alphabetically first table with that column), PathConsts deduplicates, and phones default to E.164.
func TestInputGenHTTPPathParamAndPhone(t *testing.T) {
	s, db, err := LoadSchema([]string{`
		CREATE TABLE users (id TEXT PRIMARY KEY);
		CREATE TABLE profiles (
			user_id TEXT NOT NULL REFERENCES users(id),
			tenant_id TEXT NOT NULL,
			handle TEXT NOT NULL,
			PRIMARY KEY (user_id, tenant_id),
			UNIQUE (tenant_id, handle)
		);
		CREATE TABLE profile_changes (
			id TEXT PRIMARY KEY,
			user_id TEXT NOT NULL,
			tenant_id TEXT NOT NULL,
			handle TEXT NOT NULL,
			FOREIGN KEY (user_id, tenant_id) REFERENCES profiles(user_id, tenant_id)
		);
		CREATE TABLE profile_settings (
			user_id TEXT NOT NULL,
			tenant_id TEXT NOT NULL,
			PRIMARY KEY (user_id, tenant_id),
			FOREIGN KEY (user_id, tenant_id) REFERENCES profiles(user_id, tenant_id)
		);
	`})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	entry := &Entry{
		Key:    "api.Handler.QueueEdit",
		Writes: map[string]*Query{"q1": {DML: &DML{Kind: "INSERT", Table: "profile_changes"}}},
		Reads:  map[string]*Query{"q2": {Reads: []string{"profiles", "profile_changes"}}},
	}
	ig := newInputGen(s, entry, nil, nil, nil, "profiles")
	vs := ig.inferHTTPPathParam("handle")
	tabs := make([]string, 0, len(vs))
	for _, v := range vs {
		m, _ := v.(map[string]any)
		tabs = append(tabs, fmt.Sprint(m["$id"], ":", m["i"]))
	}
	if got := strings.Join(tabs, ","); got != "profiles:0,profile_changes:0,profiles:1" {
		t.Fatalf("handle sources = %s, want profiles:0,profile_changes:0,profiles:1", got)
	}
	if got := ig.altsFor("Phone", types.Typ[types.String], 1); len(got) != 3 || got[0] != "+5511987654321" || got[1] != "11987654321" {
		t.Fatalf("altsFor(Phone) = %v, want E.164 first, national form second", got)
	}
	// PathConsts deduplicates against inferred string values (e.g. colDomain/default "x")
	entry.HTTP = &HTTPMeta{
		Method:     "POST",
		Pattern:    "/v1/{kind}",
		PathParams: []string{"kind"},
		PathConsts: map[string][]string{"kind": {"billing", "x"}},
	}
	acts := ig.httpActions(entry, 16)
	seenKinds := map[string]int{}
	for _, a := range acts {
		var pm map[string]string
		if err := json.Unmarshal(a[0], &pm); err != nil {
			t.Fatal(err)
		}
		seenKinds[pm["kind"]]++
	}
	if seenKinds["billing"] != 1 || seenKinds["x"] != 1 {
		t.Fatalf("expected deduplicated PathConsts in httpActions, got counts %v", seenKinds)
	}
}

// A declared domain (CHECK IN / configured column values) outranks Go-compared constants for
// both a string field and a *string field; the pointer form only adds nil in front.
func TestFieldConstsYieldToDeclaredDomain(t *testing.T) {
	str := types.Typ[types.String]
	plain := types.NewField(0, nil, "Channel", str, false)
	ptr := types.NewField(0, nil, "Channel", types.NewPointer(str), false)
	ig := newInputGen(nil, nil, nil, nil, nil, "")
	ig.fieldConsts = map[*types.Var][]string{plain: {"email", "sms"}, ptr: {"email", "sms"}}
	ig.colDomain["channel"] = []string{"push", "sms"}
	if got := fmt.Sprint(ig.altsForWithField(plain, "Channel", plain.Type(), 1)); got != "[push sms]" {
		t.Fatalf("string field = %s, want [push sms]", got)
	}
	if got := fmt.Sprint(ig.altsForWithField(ptr, "Channel", ptr.Type(), 1)); got != "[<nil> push sms]" {
		t.Fatalf("*string field = %s, want [<nil> push sms]", got)
	}
	// without a declared domain both fall back to the Go-compared constants
	delete(ig.colDomain, "channel")
	if got := fmt.Sprint(ig.altsForWithField(ptr, "Channel", ptr.Type(), 1)); got != "[<nil> email sms x]" {
		t.Fatalf("*string field without domain = %s, want [<nil> email sms x]", got)
	}
}
