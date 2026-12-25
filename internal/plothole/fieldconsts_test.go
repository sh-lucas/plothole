package plothole

import (
	"go/token"
	"go/types"
	"os"
	"path/filepath"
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
		p.Queries[string(rune('a'+i))] = &Query{DML: d}
	}
	for table, want := range map[string]bool{"log": true, "job": false, "stock": false, "nobody": false} {
		if p.onlyInserts(table) != want {
			t.Errorf("onlyInserts(%s) = %v", table, !want)
		}
	}
}
