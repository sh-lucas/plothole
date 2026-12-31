package plothole

import (
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The texts a field accepts are found wherever the code keeps them: a map, a list put together
// from another list, a comparison in a function the field is handed to.
func TestFieldConstsFollowTheValue(t *testing.T) {
	dir := t.TempDir()
	for name, src := range map[string]string{
		"sqlc.yaml":   "version: '2'\nsql:\n  - engine: sqlite\n    queries: queries.sql\n    schema: schema.sql\n    gen:\n      go:\n        package: db\n        out: db\n",
		"schema.sql":  "CREATE TABLE a (id INTEGER PRIMARY KEY);",
		"queries.sql": "-- name: GetA :one\nSELECT id FROM a WHERE id = ?;",
		"db/db.go":    "package db\n",
		"go.mod":      "module consts\n\ngo 1.21\n",
		"a.go": `package consts

import (
	"slices"
	"strings"
)

type In struct {
	Place, Photo, State, Role, Note, Free string
}

var places = map[string]struct{ log string }{"checked": {"a"}, "unknown": {"b"}}

var (
	basic = []string{"front", "back"}
	every = append(slices.Clone(basic), "side")
)

func Do(in In) bool {
	if in.Note != "" {
		in.Free += in.Note
	}
	if _, ok := places[in.Place]; !ok {
		return false
	}
	state := "open"
	if in.State != "" {
		state = in.State
	}
	p := &state
	return slices.Contains(every, in.Photo) && slices.Contains([]string{"open", "shut"}, *p) && known(strings.TrimSpace(in.Role))
}

func known(role string) bool { return role == "admin" || role == "clerk" }
`,
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	p, err := LoadProject(dir)
	if err != nil {
		t.Fatal(err)
	}
	a, err := Analyze(p)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for f, vals := range a.fieldConsts {
		got[f.Name()] = strings.Join(vals, ",")
	}
	for f, want := range map[string]string{
		"Place": "checked,unknown", "Photo": "back,front,side", "State": "open,shut,", "Role": "admin,clerk", "Note": "", "Free": "",
	} {
		if got[f] != want {
			t.Errorf("%s: %q, want %q", f, got[f], want)
		}
	}
	for f, blank := range a.fieldBlank {
		if want := f.Name() == "Note" || f.Name() == "State"; blank != want {
			t.Errorf("%s: compared with \"\" = %v", f.Name(), blank)
		}
	}
}

func TestOneOfEach(t *testing.T) {
	photo := &argShape{kind: "struct", fields: []*argShape{
		{kind: "id", name: "Item", tab: "item", col: "id"},
		{kind: "string", name: "Kind", like: []any{"front", "back"}},
	}}
	list := &argShape{kind: "slice", elem: photo}
	item := map[string]any{"Item": map[string]any{"$id": "item", "col": "id", "i": 0}, "Kind": "x"}
	want := []any{
		map[string]any{"Item": item["Item"], "Kind": "front"},
		map[string]any{"Item": item["Item"], "Kind": "back"},
	}
	for _, v := range list.steps(newInputGen(nil, nil, nil, nil, nil, ""), []any{item}, nil) {
		if sameJSON(v.v, want) {
			return
		}
	}
	t.Error("no step offers a photo of each kind")
}

// The code may ask for some of the kinds only, those of a list it keeps.
func TestOneOfEachOfAListInTheCode(t *testing.T) {
	photo := &argShape{kind: "struct", fields: []*argShape{{kind: "string", name: "Kind", like: []any{"side", "front", "back"}}}}
	list := &argShape{kind: "slice", elem: photo}
	ig := newInputGen(nil, nil, nil, nil, nil, "")
	ig.textSets = [][]string{{"front", "back"}}
	want := []any{map[string]any{"Kind": "front"}, map[string]any{"Kind": "back"}}
	for _, v := range list.steps(ig, []any{map[string]any{"Kind": "x"}}, nil) {
		if sameJSON(v.v, want) {
			return
		}
	}
	t.Error("no step offers a photo of each kind in the list")
}

// The rows a promise is about are legal, but no search starts with them.
func TestPromiseRowsAreLegal(t *testing.T) {
	s, db, err := LoadSchema([]string{`CREATE TABLE job (id INTEGER PRIMARY KEY, status TEXT NOT NULL CHECK (status IN ('open','paid')));`})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	q := `SELECT id FROM job WHERE status = 'paid'`
	refs := Refs(q)
	s.resolveBare(refs)
	g := &SeedGen{S: s, Invs: []*Invariant{{Name: "paid_moves_on", SQL: q, Refs: refs, Promise: true}}, Dialect: "sqlite", Now: "2026-01-01 00:00:00", MaxChildren: 2, MaxSeeds: 100, MaxCand: 1000}
	seeds, sp, err := g.Generate(db)
	if err != nil {
		t.Fatal(err)
	}
	if sp.Legal != 2 {
		t.Errorf("%d legal states, want the open job and the paid one", sp.Legal)
	}
	for _, sd := range seeds {
		if paid := strings.Contains(strings.Join(sd.Stmts, " "), "'paid'"); paid && sd.Initial {
			t.Errorf("%s starts with a paid job", sd.Name)
		}
	}
}

// A column that shares the argument's name lends its values only when the code does not say
// otherwise about that very field.
func TestCodeBeatsSameNamedColumn(t *testing.T) {
	f := types.NewField(token.NoPos, nil, "Kind", types.Typ[types.String], false)
	for _, tc := range []struct {
		consts []string
		kind   string
	}{{nil, "enum"}, {[]string{"a"}, "enum"}, {[]string{"front", "back"}, "string"}} {
		ig := newInputGen(nil, nil, nil, map[string][]string{"note.kind": {"a", "b"}}, nil, "")
		ig.fieldConsts = map[*types.Var][]string{f: tc.consts}
		sh := &argShape{kind: "string", name: "Kind"}
		ig.describeScalar(sh, f, "Kind")
		if sh.kind != tc.kind || tc.kind == "string" && sh.like[0] != "front" {
			t.Errorf("code compares with %q: %s %v %v", tc.consts, sh.kind, sh.vals, sh.like)
		}
	}
}

// Only a table that every query just adds to is a history.
func TestOnlyInserts(t *testing.T) {
	p := &Project{Queries: map[string]*Query{}}
	for i, d := range []*DML{{Kind: "INSERT", Table: "log"}, {Kind: "INSERT", Table: "job"},
		{Kind: "UPDATE", Table: "job"}, {Kind: "INSERT", Table: "stock", Upsert: true}} {
		p.Queries[string(rune('a'+i))] = &Query{DML: []*DML{d}}
	}
	for table, want := range map[string]bool{"log": true, "job": false, "stock": false, "nobody": false} {
		if p.onlyInserts(table) != want {
			t.Errorf("onlyInserts(%s) = %v", table, !want)
		}
	}
}

// Bare columns inside a CREATE VIEW definition must be attributed to their underlying table.
func TestExpandViewsResolvesBareColumns(t *testing.T) {
	s, db, err := LoadSchema([]string{
		`CREATE TABLE job (id INTEGER PRIMARY KEY, tries INTEGER NOT NULL DEFAULT 0);`,
		`CREATE VIEW stuck_job AS SELECT id FROM job WHERE tries > 3;`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	refs := Refs(`SELECT id FROM stuck_job`)
	s.expandViews(refs)
	if !slices.Contains(refs.Columns["job"], "tries") {
		t.Fatalf("expected job.tries in expanded view refs, got %v", refs.Columns["job"])
	}
}

// Flow propagation through more than 4 helper hops must converge deterministically.
func TestFieldConstsDeepFlowChain(t *testing.T) {
	dir := t.TempDir()
	for name, src := range map[string]string{
		"sqlc.yaml":   "version: '2'\nsql:\n  - engine: sqlite\n    queries: queries.sql\n    schema: schema.sql\n    gen:\n      go:\n        package: db\n        out: db\n",
		"schema.sql":  "CREATE TABLE a (id INTEGER PRIMARY KEY);",
		"queries.sql": "-- name: GetA :one\nSELECT id FROM a WHERE id = ?;",
		"db/db.go":    "package db\n",
		"go.mod":      "module deepflow\n\ngo 1.21\n",
		"a.go": `package deepflow

type In struct { Deep string }

func Entry(in In) bool { return hop1(in.Deep) }
func hop1(s string) bool { return hop2(s) }
func hop2(s string) bool { return hop3(s) }
func hop3(s string) bool { return hop4(s) }
func hop4(s string) bool { return hop5(s) }
func hop5(s string) bool { return hop6(s) }
func hop6(s string) bool { return s == "alpha" || s == "beta" }
`,
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	p, err := LoadProject(dir)
	if err != nil {
		t.Fatal(err)
	}
	a, err := Analyze(p)
	if err != nil {
		t.Fatal(err)
	}
	for f, vals := range a.fieldConsts {
		if f.Name() == "Deep" && strings.Join(vals, ",") == "alpha,beta" {
			return
		}
	}
	t.Fatalf("expected Deep to collect alpha,beta across 6 hops; got %v", a.fieldConsts)
}

// When a guard condition starts directly with a slowHashes call, Guard must wrap Remember cleanly.
func TestInstrumentGuardAndSlowHashSameStart(t *testing.T) {
	dir := t.TempDir()
	for name, src := range map[string]string{
		"sqlc.yaml":              "version: '2'\nsql:\n  - engine: sqlite\n    queries: queries.sql\n    schema: schema.sql\n    gen:\n      go:\n        package: db\n        out: db\n",
		"schema.sql":             "CREATE TABLE a (id INTEGER PRIMARY KEY);",
		"queries.sql":            "-- name: AddA :exec\nINSERT INTO a (id) VALUES (?);",
		"db/db.go":               "package db\nimport (\"context\"; \"database/sql\")\ntype Queries struct{ db *sql.DB }\nfunc New(db *sql.DB) *Queries { return &Queries{db: db} }\nfunc (q *Queries) AddA(ctx context.Context, id int64) error { _, err := q.db.ExecContext(ctx, \"INSERT INTO a (id) VALUES (?)\", id); return err }\n",
		"fakecrypto/go.mod":      "module golang.org/x/crypto\n\ngo 1.21\n",
		"fakecrypto/argon2/a.go": "package argon2\nfunc IDKey(p, s []byte, t, m uint32, th uint8, k uint32) []byte { return p }\n",
		"go.mod":                 "module guardhash\n\ngo 1.21\n\nrequire golang.org/x/crypto v0.0.0\n\nreplace golang.org/x/crypto => ./fakecrypto\n",
		"a.go": `package guardhash

import (
	"context"
	"errors"
	"guardhash/db"

	"golang.org/x/crypto/argon2"
)

type Svc struct{ q *db.Queries }

func NewSvc(q *db.Queries) *Svc { return &Svc{q: q} }

func (s *Svc) Check(ctx context.Context, pw []byte) error {
	if argon2.IDKey(pw, []byte("salt"), 1, 64, 1, 32)[0] == 0 {
		return errors.New("bad")
	}
	return s.q.AddA(ctx, 1)
}
`,
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	p, err := LoadProject(dir)
	if err != nil {
		t.Fatal(err)
	}
	a, err := Analyze(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Entries) == 0 {
		t.Fatal("expected at least one entrypoint")
	}
	overlay := map[string]string{}
	sites, err := a.instrument(a.Entries, true, t.TempDir(), "guardhash/zzplothole", overlay)
	if err != nil {
		t.Fatalf("instrument: %v", err)
	}
	if len(sites) == 0 {
		t.Fatal("expected guard site on argon2.IDKey condition")
	}
	rewrittenPath := overlay[filepath.Join(dir, "a.go")]
	if rewrittenPath == "" {
		t.Fatalf("a.go not in overlay: %v", overlay)
	}
	raw, err := os.ReadFile(rewrittenPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parser.ParseFile(token.NewFileSet(), "a.go", raw, parser.AllErrors); err != nil {
		t.Fatalf("instrumented a.go does not parse: %v\n%s", err, raw)
	}
	src := string(raw)
	if !strings.Contains(src, "zzguard.Guard(") || !strings.Contains(src, "zzguard.Remember(argon2.IDKey)") {
		t.Fatalf("expected Guard wrapping Remember(argon2.IDKey), got:\n%s", src)
	}
	if strings.Contains(src, "zzguard.Remember(zzguard.Guard(") {
		t.Fatalf("wrong edit order: Remember wrapped Guard:\n%s", src)
	}
}
