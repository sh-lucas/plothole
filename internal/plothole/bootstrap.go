package plothole

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Bootstrap builds the smallest useful start when no hand-shaped pre-state exists: two rows in
// every reference table (tenants, users, catalogs), and nothing else. A reference table is one no
// invariant looks at, or one no checked entrypoint inserts into: the rows the invariants judge
// still have to be created by the code.
//
// It goes parent tables first and lets the database judge each row. A row it refuses is retried
// with other shapes (dates and numbers in ascending order, optional columns filled); a table that
// takes none stays empty, and so do the tables that need it. The first row of each table is as
// complete as the database and the invariants allow, the second as bare: "an approved installer"
// and "one who just signed up" are different customers of the same code.
func (g *SeedGen) Bootstrap(db *sql.DB, created map[string]bool) (Seed, []string, error) {
	return g.addRows(db, Seed{Name: "reference rows", Initial: true}, func(name string) bool { return !created[name] }, true)
}

// fill adds rows to tables, on top of base, and to the parents they need that base leaves empty.
// Unlike a reference table, one of these stays empty rather than break an invariant: they are what
// the invariants, and the promises, are about.
func (g *SeedGen) fill(db *sql.DB, base Seed, tables []string) (Seed, []string, error) {
	want := map[string]bool{}
	var need func(name string)
	need = func(name string) {
		if t := g.S.Tables[name]; t != nil && !want[name] {
			want[name] = true
			for _, p := range t.requiredParents() {
				need(p)
			}
		}
	}
	for _, t := range tables {
		need(t)
	}
	base.Stmts = slices.Clone(base.Stmts)
	return g.addRows(db, base, func(name string) bool { return want[name] }, false)
}

// addRows adds rows to the wanted tables that seed leaves empty. With relax, a table that can only
// have rows that break an invariant gets them.
func (g *SeedGen) addRows(db *sql.DB, seed Seed, want func(table string) bool, relax bool) (Seed, []string, error) {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return seed, nil, err
	}
	defer conn.Close()
	if !g.isPG() {
		// Generate leaves the rows it hung its candidates on; they would vouch for rows that then
		// reach the harness without them
		if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
			return seed, nil, err
		}
		for _, name := range g.S.Order {
			if !g.S.Tables[name].View {
				if _, err := conn.ExecContext(ctx, fmt.Sprintf("DELETE FROM main.%q", name)); err != nil {
					return seed, nil, err
				}
			}
		}
		if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys=ON"); err != nil {
			return seed, nil, err
		}
	}
	if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
		return seed, nil, err
	}
	defer conn.ExecContext(ctx, "ROLLBACK")
	for _, stmt := range seed.Stmts {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return seed, nil, fmt.Errorf("%s: %w", stmt, err)
		}
	}
	// broken lists the invariants the rows so far violate, for the ones that can be asked
	broken := func() map[string]bool {
		out := map[string]bool{}
		for _, inv := range g.Invs {
			if _, err := conn.ExecContext(ctx, "SAVEPOINT inv"); err != nil {
				return out
			}
			if rows, err := conn.QueryContext(ctx, inv.SQL); err == nil {
				if rows.Next() {
					out[inv.Name] = true
				}
				rows.Close()
			}
			conn.ExecContext(ctx, "ROLLBACK TO SAVEPOINT inv")
			conn.ExecContext(ctx, "RELEASE SAVEPOINT inv")
		}
		return out
	}
	was, strict := broken(), true
	accepts := func(stmt string) error {
		if _, err := conn.ExecContext(ctx, "SAVEPOINT boot"); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, stmt)
		if err == nil && g.isPG() {
			_, err = conn.ExecContext(ctx, "SET CONSTRAINTS ALL IMMEDIATE")
		}
		if err == nil && strict {
			for name := range broken() {
				if !was[name] {
					err = fmt.Errorf("breaks %s", name)
				}
			}
		}
		if err != nil {
			conn.ExecContext(ctx, "ROLLBACK TO SAVEPOINT boot")
		}
		conn.ExecContext(ctx, "RELEASE SAVEPOINT boot")
		return err
	}
	rb := &rowBuilder{g: g, cone: map[string]bool{}, catalog: map[string]bool{}}
	var filled []string
	for _, name := range g.S.TopoOrder() {
		t := g.S.Tables[name]
		if !want(name) {
			continue
		}
		if len(seed.Stmts) > 0 {
			if has, err := anyRow(ctx, conn, "SELECT 1 FROM "+pgQuoteIdent(name)); err != nil {
				return seed, nil, err
			} else if has {
				continue
			}
		}
		ok := false
		fill := func() {
			for k := 1; k <= 2; k++ {
				for _, vals := range g.rowShapes(t, k) {
					stmt := rb.insert(t, k, k, vals)
					if accepts(stmt) == nil {
						seed.Stmts = append(seed.Stmts, stmt)
						ok = true
						break
					}
				}
			}
		}
		if fill(); !ok && relax {
			// "a tenant has three members" refuses every first tenant. The other invariants still
			// need one; this one is reported as broken from the start.
			strict = false
			fill()
			strict, was = true, broken()
		}
		if ok {
			filled = append(filled, name)
			if vals := rb.shared(t); vals != nil {
				if stmt := rb.insert(t, 3, 3, vals); accepts(stmt) == nil {
					seed.Stmts = append(seed.Stmts, stmt)
				}
			}
		}
	}
	// tables that point at each other: the first row gets its optional references now that the
	// rows they need exist
	for _, name := range filled {
		t := g.S.Tables[name]
		pks := t.PKCols()
		if len(pks) != 1 {
			continue
		}
		for _, c := range t.Columns {
			if c.FKTable == "" || c.NotNull || c.PK || c.FKTable == name {
				continue
			}
			stmt := fmt.Sprintf("UPDATE %s SET %s = %s WHERE %s = %s AND %s IS NULL", pgQuoteIdent(name), pgQuoteIdent(c.Name),
				rb.refValue(c.FKTable, c.FKColumn, 1, 0), pgQuoteIdent(pks[0].Name), g.colPKValue(t, pks[0], 1), pgQuoteIdent(c.Name))
			if accepts(stmt) == nil {
				seed.Stmts = append(seed.Stmts, stmt)
			}
		}
	}
	return seed, filled, nil
}

// shared returns the references of one more row for a table that links two others: the second of
// one also gets the first of the other. Two workers then serve city 1 and one serves city 2, so
// "another candidate" and "nobody else" both exist.
func (rb *rowBuilder) shared(t *Table) map[string]string {
	var links []*Column
	for _, c := range t.Columns {
		if c.FKTable != "" && c.NotNull && c.FKTable != t.Name {
			links = append(links, c)
		} else if c.NotNull && !c.PK && !c.Default.Valid && !c.Computed {
			return nil // it carries something of its own
		}
	}
	if len(links) != 2 || links[0].FKTable == links[1].FKTable {
		return nil
	}
	return map[string]string{
		links[0].Name: rb.refValue(links[0].FKTable, links[0].FKColumn, 2, 0),
		links[1].Name: rb.refValue(links[1].FKTable, links[1].FKColumn, 1, 0),
	}
}

// rowShapes returns the column overrides to try for row k of t, plainest first.
func (g *SeedGen) rowShapes(t *Table, k int) []map[string]string {
	base, _ := time.Parse("2006-01-02 15:04:05", g.Now)
	ascending := map[string]string{}
	times, nums := 0, 0
	for _, fk := range t.FKs { // an optional reference is left out, also inside a composite key
		for _, cn := range fk.Cols {
			if c := t.ByName[cn]; c != nil && !c.NotNull && !c.PK {
				ascending[cn] = "NULL"
			}
		}
	}
	for _, c := range t.Columns {
		if c.PK || c.FKTable != "" || !c.NotNull || c.Default.Valid || len(c.Domain) > 0 || c.Computed {
			continue
		}
		switch {
		case isTimeCol(c):
			times++
			at := base.Add(time.Duration(times) * time.Hour)
			switch {
			case c.Type == "DATE":
				ascending[c.Name] = at.AddDate(0, 0, times).Format("'2006-01-02'")
			case g.isPG():
				ascending[c.Name] = at.Format("'2006-01-02T15:04:05Z'")
			default:
				ascending[c.Name] = at.Format("'2006-01-02 15:04:05'")
			}
		case c.IsNumeric():
			ascending[c.Name] = formatNum(c.Hint.num(float64(nums)))
			nums++
		}
	}
	with := func(cols ...*Column) map[string]string {
		m := map[string]string{}
		for c, v := range ascending {
			m[c] = v
		}
		rb := &rowBuilder{g: g, cone: map[string]bool{}, catalog: map[string]bool{}}
		for _, c := range cols {
			if c.FKTable != "" {
				m[c.Name] = rb.refValue(c.FKTable, c.FKColumn, k, 0)
			} else {
				m[c.Name] = g.fillValue(t.Name, c, k)
			}
		}
		return m
	}
	var optional []*Column
	for _, c := range t.Columns {
		if !c.NotNull && !c.PK && !c.Computed && c.FKTable != t.Name {
			optional = append(optional, c)
		}
	}
	shapes := []map[string]string{nil, ascending}
	if k == 1 {
		var own []*Column
		for _, c := range optional {
			if c.FKTable == "" {
				own = append(own, c)
			}
		}
		shapes = []map[string]string{with(optional...), with(own...), nil, ascending}
	}
	for i, c := range optional {
		if i < 6 {
			shapes = append(shapes, with(c)) // "exactly one of these is set"
		}
	}
	for _, c := range t.Columns {
		if dom := g.domainOf(t.Name, c); len(dom) > 1 && len(dom) <= 12 {
			for _, v := range dom {
				m := with()
				m[c.Name] = g.sqlLit(c, v)
				shapes = append(shapes, m)
			}
		}
	}
	return append(shapes, with(optional...))
}

// addBootstrap puts the bootstrap state first when Generate found no initial state.
func (g *SeedGen) addBootstrap(db *sql.DB, seeds []Seed, sp *SeedSpace) ([]Seed, error) {
	created := map[string]bool{}
	for _, ct := range sp.Tables {
		created[ct.T.Name] = g.Inserted[ct.T.Name]
	}
	seed, filled, err := g.Bootstrap(db, created)
	if err != nil {
		return nil, fmt.Errorf("reference rows: %w", err)
	}
	if len(filled) == 0 {
		seed.Name = "empty"
	}
	sp.Bootstrap = filled
	sp.Initial = 1
	seeds = append([]Seed{seed}, seeds...)
	sp.Kept = len(seeds)
	return seeds, nil
}

// bootstrapNote tells the reader what the search started from.
func (sp *SeedSpace) bootstrapNote() string {
	from := "an empty database"
	if len(sp.Bootstrap) > 0 {
		from = "two or three rows in each table the invariants do not judge or no checked entrypoint inserts into (" + strings.Join(sp.Bootstrap, ", ") + ")"
	}
	why := "no combination of synthetic rows satisfied the schema and the invariants"
	if sp.Refused != "" {
		why = "the schema refuses synthetic rows: " + sp.Refused
	}
	return "the search starts from " + from + "; " + why
}
