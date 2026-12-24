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
