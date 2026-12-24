package plothole

import (
	"regexp"
	"strings"
)

// triggerDef is a schema trigger: the table it watches and the SQL that runs.
type triggerDef struct {
	Table string
	Body  string
}

var reTriggerWrite = regexp.MustCompile(`(?i)\b(?:INSERT\s+INTO|UPDATE|DELETE\s+FROM)\s+(?:ONLY\s+)?(?:"?\w+"?\s*\.\s*)?"?(\w+)"?`)

// sideWrites returns the tables the database itself may write when table is written: by a trigger
// or, for a DELETE, by a foreign key that cascades. Statically read from the trigger's own text:
// a function it calls is not followed.
func (s *Schema) sideWrites(kind, table string) map[string]bool {
	out := map[string]bool{}
	type step struct{ kind, table string }
	queue := []step{{kind, table}}
	add := func(k, t string) {
		if s.Tables[t] != nil && !s.Tables[t].View && !out[t] {
			out[t] = true
			queue = append(queue, step{k, t})
		}
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, tr := range s.Triggers {
			if tr.Table != cur.table {
				continue
			}
			for _, m := range reTriggerWrite.FindAllStringSubmatch(tr.Body, -1) {
				k, _, _ := strings.Cut(strings.ToUpper(m[0]), " ")
				add(k, strings.ToLower(m[1]))
			}
		}
		if cur.kind != "DELETE" {
			continue
		}
		for _, name := range s.Order {
			for _, fk := range s.Tables[name].FKs {
				switch {
				case fk.RefTable != cur.table:
				case fk.OnDelete == "CASCADE":
					add("DELETE", name)
				case strings.HasPrefix(fk.OnDelete, "SET"):
					add("UPDATE", name)
				}
			}
		}
	}
	return out
}

// addSideWrites tells each entrypoint which tables its writes reach through the schema.
func addSideWrites(s *Schema, entries []*Entry) {
	for _, e := range entries {
		e.side = map[string]bool{}
		for _, q := range e.Writes {
			for t := range s.sideWrites(q.DML.Kind, q.DML.Table) {
				e.side[t] = true
			}
		}
	}
}
