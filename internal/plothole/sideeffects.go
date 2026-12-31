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

var reTriggerWrite = regexp.MustCompile(`(?i)\b(?:(?:INSERT|REPLACE)(?:\s+OR\s+\w+)?\s+INTO|UPDATE(?:\s+OR\s+\w+)?|DELETE\s+FROM)\s+(?:ONLY\s+)?(?:"?\w+"?\s*\.\s*)?"?(\w+)"?`)

// sideWrites returns the tables the database itself may write when table is written: by a trigger
// or by a foreign key that follows the change. Statically read from the trigger's own text:
// a function it calls is not followed.
func (s *Schema) sideWrites(kind, table string) map[string]bool {
	out := map[string]bool{}
	type step struct{ kind, table string }
	queue := []step{{kind, table}}
	done := map[step]bool{}
	add := func(k, t string) {
		if st := (step{k, t}); s.Tables[t] != nil && !s.Tables[t].View && !done[st] {
			out[t], done[st] = true, true
			queue = append(queue, st)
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
		for _, name := range s.Order {
			for _, fk := range s.Tables[name].FKs {
				switch {
				case fk.RefTable != cur.table:
				case cur.kind == "UPDATE":
					if fk.OnUpdate == "CASCADE" || strings.HasPrefix(fk.OnUpdate, "SET") {
						add("UPDATE", name)
					}
				case cur.kind != "DELETE":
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
			for _, d := range q.DML {
				for t := range s.sideWrites(d.Kind, d.Table) {
					e.side[t] = true
				}
			}
		}
	}
}
