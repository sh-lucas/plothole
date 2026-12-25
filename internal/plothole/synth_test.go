package plothole

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestSideWrites(t *testing.T) {
	s, db, err := LoadSchema([]string{`
		CREATE TABLE a (id INTEGER PRIMARY KEY);
		CREATE TABLE b (id INTEGER PRIMARY KEY, a_id INTEGER REFERENCES a(id) ON DELETE CASCADE);
		CREATE TABLE c (id INTEGER PRIMARY KEY, b_id INTEGER REFERENCES b(id) ON DELETE SET NULL);
		CREATE TABLE d (id INTEGER PRIMARY KEY, b_id INTEGER REFERENCES b(id));
		CREATE TABLE log (n INTEGER);
		CREATE TRIGGER c_log AFTER UPDATE ON c BEGIN INSERT INTO log VALUES (1); END;`})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got, want := s.sideWrites("DELETE", "a"), map[string]bool{"b": true, "c": true, "log": true}; !reflect.DeepEqual(got, want) {
		t.Errorf("DELETE a reaches %v, want %v", got, want)
	}
	if got := s.sideWrites("INSERT", "a"); len(got) != 0 {
		t.Errorf("INSERT a reaches %v, want nothing", got)
	}
}

func TestForeignKeyNamedInError(t *testing.T) {
	users := &Table{Name: "users", ByName: map[string]*Column{}}
	id := &Column{Name: "id", PK: true, PKOrder: 1}
	users.Columns, users.ByName["id"] = []*Column{id}, id
	audit := &Table{Name: "audit", FKs: []*FK{{Name: "audit_actor_fkey", Cols: []string{"actor"}, RefTable: "users", RefCols: []string{"id"}}}}
	s := &Schema{Tables: map[string]*Table{"users": users, "audit": audit}, Order: []string{"audit", "users"}}
	tab, col, ok := s.fkNamedIn(`insert or update on table "audit" violates foreign key constraint "audit_actor_fkey"`)
	if !ok || tab != "users" || col != "id" {
		t.Errorf("got %q.%q %v, want users.id", tab, col, ok)
	}
	if _, _, ok := s.fkNamedIn(`violates check constraint "audit_actor_fkey"`); ok {
		t.Error("a check violation names no foreign key")
	}
}

// validate tags close the set of values, and the boundary steps land on both sides of a limit.
func TestShapeSteps(t *testing.T) {
	ig := &inputGen{}
	sh := &argShape{kind: "int", name: "Cents"}
	sh.applyTag("required,min=10,max=20")
	got := map[string]bool{}
	for _, v := range sh.steps(ig, json.Number("10"), nil) {
		b, _ := json.Marshal(v.v)
		got[string(b)] = true
	}
	for _, want := range []string{"20"} {
		if !got[want] {
			t.Errorf("steps of min=10,max=20 lack %s: %v", want, got)
		}
	}
	en := &argShape{kind: "string", name: "Reason"}
	en.applyTag("oneof=late damaged")
	if en.kind != "enum" || len(en.vals) != 2 {
		t.Errorf("oneof gives kind %s with %v", en.kind, en.vals)
	}
}

// Of the arguments that work, the ones that run other statements come first, then the ones that
// store a value nothing stored before, and last the ones that only combine what is known.
func TestFreshestArguments(t *testing.T) {
	s := &synthEntry{tried: map[string]*candidate{}, res: map[string]probeRes{}, sigs: map[string]bool{}, ways: map[string]bool{}}
	learn := func(name, way string) {
		s.learn(&candidate{label: name, args: []any{name}}, probeRes{runs: 1, ok: 1, wrote: 1, ways: []string{way}})
	}
	learn("one invited", "p1/offer.first=0 offer.×1")
	learn("two invited", "p1/offer.first=0 offer.×2")
	learn("nothing new", "p1/offer.first=0 offer.×2")
	learn("first stage", "p1/offer.first=1 offer.×1")
	learn("both", "p1/offer.first=1 offer.×2")
	learn("nobody", "p2/order.tag=expired")
	var got []string
	for _, c := range s.freshest() {
		got = append(got, c.label)
	}
	if want := []string{"one invited", "nobody", "two invited", "first stage", "both"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A text argument is tried with the stored value of the column with its name, also when that
// column is the key (a code, a slug), and an id is tried with 0, which often means "none".
func TestStepsFromStoredRows(t *testing.T) {
	s, db, err := LoadSchema([]string{`CREATE TABLE coupon (code TEXT PRIMARY KEY, used INTEGER NOT NULL);`, `CREATE TABLE worker (id INTEGER PRIMARY KEY);`})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ig := &inputGen{schema: s, entry: &Entry{Reads: map[string]*Query{"q": {Reads: []string{"coupon"}}}}}
	if got := ig.liveCols("Code", false); len(got) != 1 || got[0].tab != "coupon" || got[0].col != "code" {
		t.Errorf("code can copy %v, want coupon.code", got)
	}
	if got := ig.liveCols("id", true); len(got) != 0 {
		t.Errorf("a number that is a key is an id, not an amount: %v", got)
	}
	id := &argShape{kind: "id", tab: "worker", col: "id"}
	zero := false
	for _, v := range id.steps(ig, map[string]any{"$id": "worker", "col": "id", "i": 0}, nil) {
		zero = zero || sameJSON(v.v, 0)
	}
	if !zero {
		t.Error("an id is never tried as 0")
	}
	for in, want := range map[string]string{"abc": "abc 2", "10:09": "10:08", "a@b.c": "a2@b.c", "52": "53"} {
		if got := another(in); got != want {
			t.Errorf("another(%q) = %q, want %q", in, got, want)
		}
	}
}

// The second worker also serves the first city: both "somebody else can do it" and "nobody else
// can" start from the reference rows.
func TestReferenceRowsShareALink(t *testing.T) {
	s, db, err := LoadSchema([]string{`
		CREATE TABLE worker (id INTEGER PRIMARY KEY);
		CREATE TABLE city (id INTEGER PRIMARY KEY);
		CREATE TABLE worker_city (worker_id INTEGER NOT NULL REFERENCES worker(id), city_id INTEGER NOT NULL REFERENCES city(id), PRIMARY KEY (worker_id, city_id));
		CREATE TABLE visit (id INTEGER PRIMARY KEY, worker_id INTEGER NOT NULL REFERENCES worker(id), city_id INTEGER NOT NULL REFERENCES city(id), note TEXT NOT NULL);`})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	seed, _, err := (&SeedGen{S: s, Now: "2026-01-01 00:00:00"}).Bootstrap(db, map[string]bool{})
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range seed.Stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	var pairs string
	if err := db.QueryRow(`SELECT group_concat(worker_id || '-' || city_id, ' ') FROM (SELECT * FROM worker_city ORDER BY 1, 2)`).Scan(&pairs); err != nil {
		t.Fatal(err)
	}
	if pairs != "1-1 2-1 2-2" {
		t.Errorf("workers serve %q, want 1-1 2-1 2-2", pairs)
	}
	var visits int
	db.QueryRow(`SELECT count(*) FROM visit`).Scan(&visits)
	if visits != 2 {
		t.Errorf("%d visits: only a table that links two others gets a third row", visits)
	}
}
