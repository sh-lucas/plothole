package plothole

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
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
	if err := report(&buf, nil, invs, sp, nil, actions, nil, h, res, time.Second, time.Second); err != nil {
		t.Fatalf("report: %v", err)
	}
	if !strings.Contains(buf.String(), "legal pre-state ?") {
		t.Fatalf("expected fallback seed name '?', got:\n%s", buf.String())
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
	err = RunCheck(a, CheckOpts{
		InvFile: filepath.Join(toyDir, "invariants.sql"),
		Only:    "does_not_exist",
	})
	if err == nil || !strings.Contains(err.Error(), "no invariants matched") {
		t.Fatalf("expected no invariants matched error, got %v", err)
	}
}
