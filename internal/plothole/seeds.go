package plothole

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Seed is a pre-state: SQL statements that build it on an empty schema.
type Seed struct {
	Name    string   `json:"name"`
	Stmts   []string `json:"stmts"`
	Initial bool     `json:"initial,omitempty"` // root row(s) with no dependent rows: start of reachability search
}

// coneTable is a table referenced by the invariants, placed in the row tree.
type coneTable struct {
	T      *Table
	Parent string  // structural parent table ("" for the root and singletons)
	FKCol  *Column // column pointing to Parent
	Depth  int     // 0 root/singleton, 1 child of root, 2 grandchild...
	Vars   []*Column
	Tuples [][]string // SQL literals, one per var
}

// SeedSpace describes the enumeration, for the report.
type SeedSpace struct {
	Root       string
	Tables     []*coneTable
	Catalog    []string
	Completion []string
	Candidates int
	Legal      int
	Kept       int
	Initial    int
	Truncated  bool
	Sampled    bool
}

type SeedGen struct {
	S            *Schema
	Invs         []*Invariant
	Now          string // SQL timestamp text
	MaxChildren  int
	MaxSeeds     int
	MaxCand      int
	Pref         map[string]map[string]int // column name -> literal compared with '=' in the code's queries -> count
	Inserts      []*DML                    // INSERT statements of the project: initial values of the root
	ColumnValues map[string][]string       // "table.col" (lowercase) -> override domain/default values
}

// domainOf returns configured ColumnValues for table.col if present, otherwise the SQL CHECK IN domain.
func (g *SeedGen) domainOf(table string, c *Column) []string {
	if c == nil {
		return nil
	}
	if len(g.ColumnValues) > 0 {
		if vs := g.ColumnValues[strings.ToLower(table)+"."+c.Name]; len(vs) > 0 {
			return vs
		}
	}
	return c.Domain
}

// pkValue formats a deterministic SQL literal for primary key column c with 1-based sequence id.
func pkValue(c *Column, id int) string {
	if c == nil {
		return strconv.Itoa(id)
	}
	if c.IsUUID() {
		return fmt.Sprintf("'00000000-0000-4000-8000-%012d'", id)
	}
	if strings.Contains(c.Type, "INT") {
		return strconv.Itoa(id)
	}
	return sqlLit(c, fmt.Sprintf("%s_%d", c.Name, id))
}

func (g *SeedGen) colPKValue(t *Table, c *Column, id int) string {
	if t != nil && c != nil {
		if dom := g.domainOf(t.Name, c); len(dom) > 0 {
			idx := (id - 1) % len(dom)
			if idx < 0 {
				idx = 0
			}
			return sqlLit(c, dom[idx])
		}
	}
	return pkValue(c, id)
}

func (g *SeedGen) refPKValue(refTable, refCol string, id int) string {
	rt := g.S.Tables[refTable]
	if rt == nil {
		return strconv.Itoa(id)
	}
	rc := rt.ByName[refCol]
	if rc == nil {
		if pks := rt.PKCols(); len(pks) == 1 {
			rc = pks[0]
		}
	}
	if rc != nil && !rc.PK {
		return g.fillValue(rt.Name, rc, id)
	}
	return g.colPKValue(rt, rc, id)
}

// rootInit returns, per root column, the SQL literals the project's INSERTs can give it
// (nil entry = unconstrained: some INSERT passes a parameter).
func (g *SeedGen) rootInit(root *Table) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	any := map[string]bool{}
	n := 0
	for _, d := range g.Inserts {
		if d.Kind != "INSERT" || d.Table != root.Name {
			continue
		}
		n++
		set := map[string]ValExpr{}
		for _, a := range d.Set {
			if !strings.HasPrefix(a.Col, "upsert:") {
				set[strings.ToLower(a.Col)] = a.Val
			}
		}
		for _, c := range root.Columns {
			if out[c.Name] == nil {
				out[c.Name] = map[string]bool{}
			}
			v, ok := set[c.Name]
			switch {
			case !ok && c.Default.Valid:
				out[c.Name][sqlLit(c, strings.Trim(c.Default.String, "'\""))] = true
			case !ok, v.Kind == "null":
				out[c.Name]["NULL"] = true
			case v.Kind == "const":
				out[c.Name][sqlLit(c, v.Text)] = true
			default:
				any[c.Name] = true
			}
		}
	}
	if n == 0 {
		return nil
	}
	for c := range any {
		out[c] = nil
	}
	return out
}

// CodePrefs counts `col = literal` comparisons in every query of the project.
func CodePrefs(p *Project) map[string]map[string]int {
	out := map[string]map[string]int{}
	for _, q := range p.Queries {
		ts := tokenize(q.SQL)
		for i := 0; i+2 < len(ts); i++ {
			j := i
			if i+4 < len(ts) && ts[i].k == "i" && ts[i+1].v == "." {
				j = i + 2
			}
			if ts[j].k != "i" || ts[j+1].k != "o" || ts[j+1].v != "=" || j+2 >= len(ts) {
				continue
			}
			v := ts[j+2]
			if v.k != "s" && v.k != "n" {
				continue
			}
			c := strings.ToLower(ts[j].v)
			if out[c] == nil {
				out[c] = map[string]int{}
			}
			out[c][v.v]++
		}
	}
	return out
}

var reTimeCol = regexp.MustCompile(`(?i)(_em$|_at$|^data|_data$|date|^prazo|horario|^inicio|^fim|_ate$|validade|expira)`)

func sqlLit(c *Column, v string) string {
	if strings.EqualFold(v, "NULL") {
		return "NULL"
	}
	if _, err := strconv.ParseFloat(v, 64); err == nil && !strings.Contains(c.Type, "TEXT") && !strings.Contains(c.Type, "CHAR") {
		return v
	}
	return "'" + strings.ReplaceAll(v, "'", "''") + "'"
}

// fillValue is the value of a non-enumerated NOT NULL column without default.
func (g *SeedGen) fillValue(table string, c *Column, id int) string {
	if dom := g.domainOf(table, c); len(dom) > 0 {
		best, bn := dom[0], 0
		for _, d := range dom {
			if n := g.Pref[c.Name][d]; n > bn {
				best, bn = d, n
			}
		}
		return sqlLit(c, best)
	}
	if c.IsUUID() {
		return pkValue(c, id)
	}
	t := c.Type
	switch {
	case strings.Contains(t, "INT"), strings.Contains(t, "REAL"), strings.Contains(t, "NUM"), strings.Contains(t, "DEC"),
		strings.Contains(t, "FLOA"), strings.Contains(t, "DOUB"), strings.Contains(t, "BOOL"):
		return "0"
	case strings.Contains(t, "BLOB"):
		return "X''"
	}
	if reTimeCol.MatchString(c.Name) {
		return "'" + g.Now + "'"
	}
	return fmt.Sprintf("'%s%d'", c.Name, id)
}

func (g *SeedGen) cone() (root string, cts []*coneTable, err error) {
	refCols := map[string]map[string]bool{}
	var order []string
	for _, inv := range g.Invs {
		for _, t := range inv.Refs.Tables {
			tb := g.S.Tables[t]
			if tb == nil || tb.View {
				continue
			}
			if refCols[t] == nil {
				refCols[t] = map[string]bool{}
				order = append(order, t)
			}
			for _, c := range inv.Refs.Columns[t] {
				refCols[t][c] = true
			}
		}
	}
	if len(order) == 0 {
		return "", nil, fmt.Errorf("invariants reference no known table")
	}
	inCone := map[string]bool{}
	for _, t := range order {
		inCone[t] = true
	}
	// root: the cone table most other cone tables hang from (FK paths inside the cone)
	reaches := func(from, to string) bool {
		seen := map[string]bool{}
		var walk func(string) bool
		walk = func(t string) bool {
			if t == to {
				return true
			}
			if seen[t] {
				return false
			}
			seen[t] = true
			for _, c := range g.S.Tables[t].Columns {
				// the row tree follows NOT NULL references only: a nullable reference
				// (order.cycle_id) is state of the row, not its owner
				if c.FKTable != "" && c.NotNull && inCone[c.FKTable] && c.FKTable != t && walk(c.FKTable) {
					return true
				}
			}
			return false
		}
		return from != to && walk(from)
	}
	best := -1
	for _, t := range order {
		n := 0
		for _, u := range order {
			if reaches(u, t) {
				n++
			}
		}
		if n > best {
			best, root = n, t
		}
	}
	placed := map[string]*coneTable{root: {T: g.S.Tables[root]}}
	cts = append(cts, placed[root])
	for changed := true; changed; {
		changed = false
		for _, t := range order {
			if placed[t] != nil {
				continue
			}
			for _, c := range g.S.Tables[t].Columns {
				if p := placed[c.FKTable]; p != nil && c.FKTable != t && c.NotNull {
					ct := &coneTable{T: g.S.Tables[t], Parent: c.FKTable, FKCol: c, Depth: p.Depth + 1}
					placed[t] = ct
					cts = append(cts, ct)
					changed = true
					break
				}
			}
		}
	}
	for _, t := range order {
		if placed[t] == nil {
			ct := &coneTable{T: g.S.Tables[t]}
			placed[t] = ct
			cts = append(cts, ct)
		}
	}
	// the root's lifecycle columns (text CHECK/override domains with 3+ values) are always enumerated:
	// rules rarely mention them, but they gate almost every entrypoint
	for _, c := range g.S.Tables[root].Columns {
		if len(g.domainOf(root, c)) >= 3 && strings.Contains(c.Type, "TEXT") {
			if refCols[root] == nil {
				refCols[root] = map[string]bool{}
			}
			refCols[root][c.Name] = true
		}
	}
	for _, ct := range cts {
		names := make([]string, 0, len(refCols[ct.T.Name]))
		for c := range refCols[ct.T.Name] {
			names = append(names, c)
		}
		sort.Strings(names)
		for _, n := range names {
			c := ct.T.ByName[n]
			if c == nil || c.PK || c == ct.FKCol {
				continue
			}
			if len(g.domainOf(ct.T.Name, c)) == 0 && c.FKTable == "" {
				continue
			}
			ct.Vars = append(ct.Vars, c)
		}
		ct.Tuples = [][]string{nil}
		for _, c := range ct.Vars {
			var vals []string
			dom := g.domainOf(ct.T.Name, c)
			if c.FKTable != "" && len(dom) == 0 {
				vals = []string{g.refPKValue(c.FKTable, c.FKColumn, 1)}
			} else {
				for _, d := range dom {
					vals = append(vals, sqlLit(c, d))
				}
			}
			if !c.NotNull {
				vals = append(vals, "NULL")
			}
			var next [][]string
			for _, tu := range ct.Tuples {
				for _, v := range vals {
					next = append(next, append(append([]string(nil), tu...), v))
				}
			}
			ct.Tuples = next
		}
	}
	return root, cts, nil
}

type rowBuilder struct {
	g       *SeedGen
	cone    map[string]bool
	catalog map[string]bool
	order   []string
}

func (rb *rowBuilder) refValue(refTable, refCol string, k, depth int) string {
	if depth > 8 {
		return rb.g.refPKValue(refTable, refCol, k)
	}
	rt := rb.g.S.Tables[refTable]
	if rt == nil {
		return strconv.Itoa(k)
	}
	rc := rt.ByName[refCol]
	if rc == nil {
		if pks := rt.PKCols(); len(pks) == 1 {
			rc = pks[0]
		}
	}
	if rc == nil {
		return strconv.Itoa(k)
	}
	if rc.FKTable != "" && rc.FKTable != refTable {
		if rb.cone[rc.FKTable] {
			return rb.refValue(rc.FKTable, rc.FKColumn, 1, depth+1)
		}
		return rb.refValue(rc.FKTable, rc.FKColumn, k, depth+1)
	}
	if !rc.PK {
		return rb.g.fillValue(rt.Name, rc, k)
	}
	return rb.g.colPKValue(rt, rc, k)
}

// insert builds one row of t with id, overriding vals; FKs point to row k of their table.
func (rb *rowBuilder) insert(t *Table, id, k int, vals map[string]string) string {
	var compFKVals map[string]string
	for _, fk := range t.FKs {
		if len(fk.Cols) <= 1 {
			continue
		}
		if rb.cone[fk.RefTable] && fk.RefTable != t.Name {
			req := false
			for _, cn := range fk.Cols {
				if c := t.ByName[cn]; c != nil && (c.NotNull || c.PK) {
					req = true
					break
				}
			}
			if !req {
				continue
			}
			if compFKVals == nil {
				compFKVals = map[string]string{}
			}
			for j, cn := range fk.Cols {
				compFKVals[cn] = rb.refValue(fk.RefTable, fk.RefCols[j], 1, 0)
			}
		} else if fk.RefTable == t.Name {
			req := false
			for _, cn := range fk.Cols {
				if c := t.ByName[cn]; c != nil && (c.NotNull || c.PK) {
					req = true
					break
				}
			}
			if !req {
				continue
			}
			if compFKVals == nil {
				compFKVals = map[string]string{}
			}
			for j, cn := range fk.Cols {
				compFKVals[cn] = rb.refValue(t.Name, fk.RefCols[j], id, 0)
			}
		} else {
			rb.needCatalog(fk.RefTable)
			if compFKVals == nil {
				compFKVals = map[string]string{}
			}
			for j, cn := range fk.Cols {
				compFKVals[cn] = rb.refValue(fk.RefTable, fk.RefCols[j], k, 0)
			}
		}
	}
	var cols, lits []string
	for _, c := range t.Columns {
		v, ok := vals[c.Name]
		hasOverride := len(rb.g.ColumnValues) > 0 && len(rb.g.ColumnValues[t.Name+"."+c.Name]) > 0
		switch {
		case ok:
		case compFKVals[c.Name] != "":
			v = compFKVals[c.Name]
		case c.FKTable != "":
			if rb.cone[c.FKTable] && c.FKTable != t.Name {
				if !c.NotNull && !c.PK {
					continue
				}
				v = rb.refValue(c.FKTable, c.FKColumn, 1, 0)
			} else if c.FKTable == t.Name {
				if !c.NotNull && !c.PK {
					continue
				}
				v = rb.refValue(t.Name, c.FKColumn, id, 0)
			} else {
				rb.needCatalog(c.FKTable)
				v = rb.refValue(c.FKTable, c.FKColumn, k, 0)
			}
		case c.PK:
			v = rb.g.colPKValue(t, c, id)
		case c.Default.Valid && !hasOverride:
			continue
		case c.NotNull || hasOverride:
			v = rb.g.fillValue(t.Name, c, id)
		default:
			continue
		}
		cols = append(cols, fmt.Sprintf("%q", c.Name))
		lits = append(lits, v)
	}
	return fmt.Sprintf("INSERT INTO %q (%s) VALUES (%s)", t.Name, strings.Join(cols, ","), strings.Join(lits, ","))
}

func (rb *rowBuilder) needCatalog(t string) {
	if rb.catalog[t] || rb.cone[t] {
		return
	}
	rb.catalog[t] = true
	tb := rb.g.S.Tables[t]
	if tb == nil {
		return
	}
	for _, c := range tb.Columns {
		if c.FKTable != "" && c.FKTable != t && !rb.cone[c.FKTable] {
			rb.needCatalog(c.FKTable)
		}
	}
	for _, fk := range tb.FKs {
		if fk.RefTable != "" && fk.RefTable != t && !rb.cone[fk.RefTable] {
			rb.needCatalog(fk.RefTable)
		}
	}
	rb.order = append(rb.order, t)
}

// Generate enumerates small pre-states (root row, 0..MaxChildren rows per child table, 0..1 below)
// and keeps those where every invariant holds.
func (g *SeedGen) Generate(db *sql.DB) ([]Seed, *SeedSpace, error) {
	root, cts, err := g.cone()
	if err != nil {
		return nil, nil, err
	}
	sp := &SeedSpace{Root: root, Tables: cts}
	rb := &rowBuilder{g: g, cone: map[string]bool{}, catalog: map[string]bool{}}
	for _, ct := range cts {
		rb.cone[ct.T.Name] = true
	}
	// make sure every FK target used by cone rows exists
	for _, ct := range cts {
		rb.insert(ct.T, 1, 1, nil)
	}
	catRows := max(2, g.MaxChildren)
	var catalog []string
	for i := 0; i < len(rb.order); i++ { // rb.order grows while building
		for k := 1; k <= catRows; k++ {
			catalog = append(catalog, rb.insert(g.S.Tables[rb.order[i]], k, k, nil))
		}
	}
	prevCatalog := len(rb.order)
	// aggregate completion: one row in each other table hanging from the root by a NOT NULL FK
	var completion []string
	for _, name := range g.S.Order {
		t := g.S.Tables[name]
		if t.View || rb.cone[name] || rb.catalog[name] {
			continue
		}
		for _, c := range t.Columns {
			if c.FKTable == root && c.NotNull {
				completion = append(completion, rb.insert(t, 1, 1, nil))
				sp.Completion = append(sp.Completion, name)
				break
			}
		}
	}
	for i := prevCatalog; i < len(rb.order); i++ {
		for k := 1; k <= catRows; k++ {
			catalog = append(catalog, rb.insert(g.S.Tables[rb.order[i]], k, k, nil))
		}
	}
	sp.Catalog = append(sp.Catalog, rb.order...)

	// dimensions: per cone table, the choices of row multisets
	dims := make([][]choice, len(cts))
	for i, ct := range cts {
		lo, hi := 1, 1
		switch {
		case ct.Parent == "" && ct.T.Name != root: // singleton
		case ct.Depth == 1:
			lo, hi = 0, g.MaxChildren
		case ct.Depth >= 2:
			lo, hi = 0, 1
		}
		var cs []choice
		var rec func(start int, cur [][]string)
		rec = func(start int, cur [][]string) {
			if len(cur) >= lo {
				cs = append(cs, choice{rows: append([][]string(nil), cur...)})
			}
			if len(cur) == hi {
				return
			}
			for j := start; j < len(ct.Tuples); j++ {
				rec(j, append(cur, ct.Tuples[j]))
			}
		}
		rec(0, nil)
		dims[i] = cs
	}
	rowsFor := func(i, choice int) []string {
		ct := cts[i]
		var stmts []string
		for r, tu := range dims[i][choice].rows {
			vals := map[string]string{}
			for j, c := range ct.Vars {
				vals[c.Name] = tu[j]
			}
			if ct.FKCol != nil {
				vals[ct.FKCol.Name] = rb.refValue(ct.FKCol.FKTable, ct.FKCol.FKColumn, 1, 0)
			}
			stmts = append(stmts, rb.insert(ct.T, r+1, r+1, vals))
		}
		return stmts
	}
	if _, err := db.Exec("PRAGMA foreign_keys=OFF"); err != nil {
		return nil, nil, err
	}
	base := append(append([]string(nil), catalog...), completion...)
	for _, s := range base {
		if _, err := db.Exec(s); err != nil {
			return nil, nil, fmt.Errorf("base row: %s: %w", s, err)
		}
	}
	// invariants become checkable at the first level where all their tables are assigned
	level := map[string]int{}
	for i, ct := range cts {
		level[ct.T.Name] = i
	}
	checkAt := make([][]*Invariant, len(cts))
	for _, inv := range g.Invs {
		lv := 0
		for _, t := range inv.Refs.Tables {
			if l, ok := level[t]; ok && l > lv {
				lv = l
			}
		}
		checkAt[lv] = append(checkAt[lv], inv)
	}
	conn, err := db.Conn(context.Background())
	if err != nil {
		return nil, nil, err
	}
	defer conn.Close()
	ctx := context.Background()
	if err := attachPre(ctx, conn, g.S, ":memory:"); err != nil {
		return nil, nil, err
	}
	type legalState struct {
		idx   []int
		stmts []string
	}
	var legal []legalState
	idx := make([]int, len(cts))
	parentRows := map[string]int{}
	var dfs func(i int, stmts []string) error
	dfs = func(i int, stmts []string) error {
		if i == len(cts) {
			legal = append(legal, legalState{idx: append([]int(nil), idx...), stmts: append([]string(nil), stmts...)})
			return nil
		}
		ct := cts[i]
		for c := range dims[i] {
			if sp.Candidates >= g.MaxCand {
				sp.Truncated = true
				return nil
			}
			n := len(dims[i][c].rows)
			if ct.FKCol != nil && n > 0 && parentRows[ct.Parent] == 0 {
				continue
			}
			sp.Candidates++
			idx[i] = c
			rows := rowsFor(i, c)
			sv := fmt.Sprintf("l%d", i)
			if _, err := conn.ExecContext(ctx, "SAVEPOINT "+sv); err != nil {
				return err
			}
			ok := true
			for _, st := range rows {
				if _, err := conn.ExecContext(ctx, st); err != nil {
					if isConstraintErr(err) {
						ok = false
						break
					}
					return fmt.Errorf("%s: %w", st, err)
				}
			}
			if ok {
				for _, inv := range checkAt[i] {
					r, err := conn.QueryContext(ctx, inv.SQL)
					if err != nil {
						return fmt.Errorf("invariant %s: %w", inv.Name, err)
					}
					bad := r.Next()
					r.Close()
					if bad {
						ok = false
						break
					}
				}
			}
			if ok {
				parentRows[ct.T.Name] = n
				if err := dfs(i+1, append(stmts, rows...)); err != nil {
					return err
				}
			}
			if _, err := conn.ExecContext(ctx, "ROLLBACK TO "+sv+"; RELEASE "+sv); err != nil {
				return err
			}
		}
		return nil
	}
	product := 1.0
	for i := range dims {
		product *= float64(len(dims[i]))
	}
	if product <= 300000 {
		if err := dfs(0, nil); err != nil {
			return nil, nil, err
		}
	} else {
		// too large to enumerate: biased random sampling (empty child sets are likely), stopping
		// when new samples stop adding column-value pairs
		sp.Sampled = true
		rng := rand.New(rand.NewSource(1))
		seenPair := map[[2]string]bool{}
		stale := 0
		cur := make([]int, len(cts))
		// randomized depth-first descent: random choice per table, invariants checked as soon as
		// they are checkable, a few retries per level before backing off
		var rdfs func(i int, stmts []string, force func(int) (int, bool)) (bool, error)
		rdfs = func(i int, stmts []string, force func(int) (int, bool)) (bool, error) {
			if i == len(cts) {
				fresh := false
				for _, pr := range featurePairs(features(cts, dims, cur)) {
					if !seenPair[pr] {
						seenPair[pr] = true
						fresh = true
					}
				}
				if fresh {
					stale = 0
					legal = append(legal, legalState{idx: append([]int(nil), cur...), stmts: append([]string(nil), stmts...)})
				} else {
					stale++
				}
				return true, nil
			}
			ct := cts[i]
			var order []int
			if c, ok := force(i); ok {
				order = []int{c}
			} else {
				order = rng.Perm(len(dims[i]))
				if ct.Depth >= 1 && rng.Intn(3) == 0 {
					order = append([]int{0}, order...)
				}
			}
			tries := 0
			for _, c := range order {
				if tries == 6 {
					break
				}
				n := len(dims[i][c].rows)
				if ct.FKCol != nil && n > 0 && parentRows[ct.Parent] == 0 {
					continue
				}
				tries++
				sp.Candidates++
				cur[i] = c
				rows := rowsFor(i, c)
				sv := fmt.Sprintf("q%d", i)
				if _, err := conn.ExecContext(ctx, "SAVEPOINT "+sv); err != nil {
					return false, err
				}
				ok := true
				for _, st := range rows {
					if _, err := conn.ExecContext(ctx, st); err != nil {
						if isConstraintErr(err) {
							ok = false
							break
						}
						return false, fmt.Errorf("%s: %w", st, err)
					}
				}
				if ok {
					for _, inv := range checkAt[i] {
						r, err := conn.QueryContext(ctx, inv.SQL)
						if err != nil {
							return false, fmt.Errorf("invariant %s: %w", inv.Name, err)
						}
						bad := r.Next()
						r.Close()
						if bad {
							ok = false
							break
						}
					}
				}
				done := false
				if ok {
					parentRows[ct.T.Name] = n
					var err error
					if done, err = rdfs(i+1, append(stmts, rows...), force); err != nil {
						return false, err
					}
				}
				if _, err := conn.ExecContext(ctx, "ROLLBACK TO "+sv+"; RELEASE "+sv); err != nil {
					return false, err
				}
				if done {
					return true, nil
				}
			}
			return false, nil
		}
		free := func(int) (int, bool) { return 0, false }
		// initial states first: every root choice with no dependent rows
		for c := range dims[0] {
			if _, err := rdfs(0, nil, func(i int) (int, bool) {
				if i == 0 {
					return c, true
				}
				if cts[i].Depth >= 1 {
					return 0, true
				}
				return 0, false
			}); err != nil {
				return nil, nil, err
			}
		}
		for sp.Candidates < g.MaxCand/10 && stale < 3000 && len(legal) < 4*g.MaxSeeds {
			if _, err := rdfs(0, nil, free); err != nil {
				return nil, nil, err
			}
		}
	}
	sp.Legal = len(legal)
	// keep a pairwise cover: every pair of (table choice, table choice) seen in some legal state
	// interleave by root choice so any prefix covers every root state
	byRoot := map[int][]legalState{}
	var roots []int
	for _, ls := range legal {
		if _, ok := byRoot[ls.idx[0]]; !ok {
			roots = append(roots, ls.idx[0])
		}
		byRoot[ls.idx[0]] = append(byRoot[ls.idx[0]], ls)
	}
	var mixed []legalState
	for i := 0; len(mixed) < len(legal); i++ {
		for _, r := range roots {
			if i < len(byRoot[r]) {
				mixed = append(mixed, byRoot[r][i])
			}
		}
	}
	init := g.rootInit(g.S.Tables[root])
	isInitial := func(ls legalState) bool {
		for i, ct := range cts {
			if ct.Depth >= 1 && len(dims[i][ls.idx[i]].rows) > 0 {
				return false
			}
			if ct.T.Name == root && init != nil {
				for _, tu := range dims[i][ls.idx[i]].rows {
					for j, c := range ct.Vars {
						if allowed := init[c.Name]; allowed != nil && !allowed[tu[j]] {
							return false
						}
					}
				}
			}
		}
		return true
	}
	covered := map[[2]string]bool{}
	keepAll := len(legal) <= g.MaxSeeds
	var seeds []Seed
	for _, ls := range mixed {
		if isInitial(ls) {
			seeds = append(seeds, Seed{Name: fmt.Sprintf("i%d", len(seeds)), Initial: true, Stmts: append(append([]string(nil), base...), ls.stmts...)})
			sp.Initial++
		}
	}
	for _, ls := range mixed {
		if isInitial(ls) {
			continue
		}
		fresh := keepAll
		for _, k := range featurePairs(features(cts, dims, ls.idx)) {
			if !covered[k] {
				covered[k] = true
				fresh = true
			}
		}
		if fresh && len(seeds) < g.MaxSeeds {
			seeds = append(seeds, Seed{Name: fmt.Sprintf("s%d", len(seeds)), Stmts: append(append([]string(nil), base...), ls.stmts...)})
		}
	}
	sp.Kept = len(seeds)
	return seeds, sp, nil
}

// features of a pre-state: per table its row count, and every enumerated column value present.
func features(cts []*coneTable, dims [][]choice, idx []int) []string {
	seen := map[string]bool{}
	var out []string
	add := func(f string) {
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	for i, ct := range cts {
		rows := dims[i][idx[i]].rows
		add(fmt.Sprintf("%s#%d", ct.T.Name, len(rows)))
		for _, tu := range rows {
			for j, c := range ct.Vars {
				add(ct.T.Name + "." + c.Name + "=" + tu[j])
			}
			if len(ct.Vars) > 1 {
				add(ct.T.Name + "(" + strings.Join(tu, ",") + ")") // the whole row
			}
		}
		if len(rows) > 1 {
			var ts []string
			for _, tu := range rows {
				ts = append(ts, strings.Join(tu, ","))
			}
			sort.Strings(ts)
			add(ct.T.Name + "{" + strings.Join(ts, ";") + "}") // the multiset of rows
		}
	}
	return out
}

// featurePairs is the pairwise-coverage unit: two features co-occurring in one pre-state.
func featurePairs(fs []string) [][2]string {
	var out [][2]string
	for a := 0; a < len(fs); a++ {
		for b := a; b < len(fs); b++ {
			x, y := fs[a], fs[b]
			if y < x {
				x, y = y, x
			}
			out = append(out, [2]string{x, y})
		}
	}
	return out
}

// choice is one multiset of rows (var tuples) for a cone table.
type choice struct {
	rows [][]string
}

func isConstraintErr(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToUpper(err.Error())
	return strings.Contains(s, "UNIQUE CONSTRAINT") ||
		strings.Contains(s, "PRIMARY KEY") ||
		strings.Contains(s, "CHECK CONSTRAINT") ||
		strings.Contains(s, "NOT NULL CONSTRAINT") ||
		strings.Contains(s, "FOREIGN KEY CONSTRAINT")
}

// attachPre attaches an empty copy of every table as schema "pre", so transition invariants
// (reading pre.<table>) parse and see "nothing changed" where no request ran.
func attachPre(ctx context.Context, conn *sql.Conn, s *Schema, path string) error {
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("ATTACH DATABASE '%s' AS pre", path)); err != nil {
		return fmt.Errorf("attach pre: %w", err)
	}
	for _, name := range s.Order {
		if t := s.Tables[name]; t != nil && !t.View {
			if _, err := conn.ExecContext(ctx, fmt.Sprintf("CREATE TABLE IF NOT EXISTS pre.%q AS SELECT * FROM main.%q WHERE 0", name, name)); err != nil {
				return fmt.Errorf("pre.%s: %w", name, err)
			}
		}
	}
	return nil
}
