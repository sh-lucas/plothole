package plothole

import (
	"fmt"
	"slices"
	"strings"
)

// The tables the invariants judge start empty: their rows must come from the code. When the only
// call that inserts into one always fails here (it needs a photo, it sends a message first), all
// that lies behind that table stays out of reach. refill goes by what learning saw: it makes up
// rows for the tables that never got one, in an initial state next to the usual ones.
type refill struct {
	st     *states
	seed   *Seed    // the additional initial state; nil while there is nothing to add
	filled []string // every table with made-up rows in seed (including required parents)
	empty  []string // tables from top that no call created rows in
	failed []string // and those that take none
}

const refillRounds = 3 // how many levels of tables learning may open one after the other

// judged lists the tables the invariants look at and a checked entrypoint inserts into.
func (st *states) judged() (out []string) {
	for _, ct := range st.space.Tables {
		if st.inserted[ct.T.Name] {
			out = append(out, ct.T.Name)
		}
	}
	return out
}

// inserters names the checked entrypoints that insert into table.
func (st *states) inserters(table string) string {
	var out []string
	for _, e := range st.entries {
		for _, q := range e.Writes {
			if slices.ContainsFunc(q.DML, func(d *DML) bool { return d.Kind == "INSERT" && d.Table == table }) && !slices.Contains(out, e.Key) {
				out = append(out, e.Key)
			}
		}
	}
	if len(out) > 3 {
		out = append(out[:3], fmt.Sprintf("%d more", len(out)-3))
	}
	return strings.Join(out, ", ")
}

// requiredParents lists the other tables a row of t cannot do without.
func (t *Table) requiredParents() (out []string) {
	add := func(ref, col string) {
		if c := t.ByName[col]; c != nil && (c.NotNull || c.PK) && ref != "" && ref != t.Name && !slices.Contains(out, ref) {
			out = append(out, ref)
		}
	}
	for _, c := range t.Columns {
		add(c.FKTable, c.Name)
	}
	for _, fk := range t.FKs {
		for _, col := range fk.Cols {
			add(fk.RefTable, col)
		}
	}
	return out
}

// next makes up rows for the judged tables that are not in had, the ones that had a row in some
// reached state. A table whose parent is empty too waits: with the parent there, the code may fill
// it. It reports whether seed changed.
func (r *refill) next(had map[string]bool) (bool, error) {
	var empty, top []string
	for _, t := range r.st.judged() {
		if !had[t] && !slices.Contains(r.filled, t) {
			empty = append(empty, t)
		}
	}
	for _, t := range empty {
		waits := slices.ContainsFunc(r.st.schema.Tables[t].requiredParents(), func(p string) bool { return slices.Contains(empty, p) })
		if !waits && !slices.Contains(r.filled, t) && !slices.Contains(r.failed, t) {
			top = append(top, t)
		}
	}
	if len(top) == 0 {
		return false, nil
	}
	base := r.seed
	for i := range r.st.seeds {
		if s := &r.st.seeds[i]; base == nil && s.Initial && i >= r.st.fileSeeds {
			base = s
		}
	}
	if base == nil {
		return false, nil
	}
	db, done, err := r.st.openDB()
	if err != nil {
		return false, err
	}
	defer done()
	seed, filled, err := r.st.gen.fill(db, *base, top)
	if err != nil {
		return false, err
	}
	for _, t := range top {
		if !slices.Contains(filled, t) {
			r.failed = append(r.failed, t)
		}
	}
	if len(filled) == 0 {
		return false, nil
	}
	for _, t := range filled {
		if slices.Contains(top, t) && !slices.Contains(r.empty, t) {
			r.empty = append(r.empty, t)
		}
		if !slices.Contains(r.filled, t) {
			r.filled = append(r.filled, t)
		}
	}
	seed.Name = "filled: " + strings.Join(r.filled, ", ")
	r.seed = &seed
	return true, nil
}

// notes tells the reader what was made up and why. had is what had rows in the end: with its parents
// made up, a table that took no made-up row may have got one from the code after all.
func (r *refill) notes(had map[string]bool) (out []string) {
	for _, t := range r.empty {
		if by := r.st.inserters(t); by != "" {
			out = append(out, fmt.Sprintf("no call created a row in %s (%s never got that far), so the search also starts from initial state %q, with made-up rows there: a finding from it is as real as they are", t, by, r.seed.Name))
		}
	}
	for _, t := range r.failed {
		if had[t] {
			continue
		}
		out = append(out, fmt.Sprintf("no call created a row in %s (%s never got that far), and no made-up row satisfies the schema and the invariants: what lies behind it was not checked (add a seed)", t, r.st.inserters(t)))
	}
	return out
}

// emptyWarnings is for a run that did not learn arguments, and so could not refill.
func (st *states) emptyWarnings(had map[string]bool) (out []string) {
	for _, t := range st.judged() {
		if !had[t] {
			out = append(out, fmt.Sprintf("no call created a row in %s (%s never got that far): what lies behind it was not checked; with search.synthesize: true the search also starts from made-up rows there", t, st.inserters(t)))
		}
	}
	return out
}
