package plothole

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// Bootstrap builds the smallest useful start when no hand-shaped pre-state exists: two rows in
// every reference table, those no checked entrypoint inserts into (tenants, users, catalogs), and
// nothing else, so everything the entrypoints create still has to be created by them.
//
// It goes parent tables first and lets the database judge each row. A row it refuses is retried
// with other shapes (dates and numbers in ascending order, optional columns filled); a table that
// takes none stays empty, and so do the tables that need it.
func (g *SeedGen) Bootstrap(db *sql.DB, inserted map[string]bool) (Seed, []string, error) {
	seed := Seed{Name: "reference rows", Initial: true}
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return seed, nil, err
	}
	defer conn.Close()
	if !g.isPG() {
		if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys=ON"); err != nil {
			return seed, nil, err
		}
	}
	if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
		return seed, nil, err
	}
	defer conn.ExecContext(ctx, "ROLLBACK")
	accepts := func(stmt string) error {
		if _, err := conn.ExecContext(ctx, "SAVEPOINT boot"); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, stmt)
		if err == nil && g.isPG() {
			_, err = conn.ExecContext(ctx, "SET CONSTRAINTS ALL IMMEDIATE")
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
		if inserted[name] {
			continue
		}
		ok := false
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
		if ok {
			filled = append(filled, name)
		}
	}
	return seed, filled, nil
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
	seed, filled, err := g.Bootstrap(db, g.Inserted)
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
		from = "two rows in each table no checked entrypoint inserts into (" + strings.Join(sp.Bootstrap, ", ") + ")"
	}
	why := "no combination of synthetic rows satisfied the schema and the invariants"
	if sp.Refused != "" {
		why = "the schema refuses synthetic rows: " + sp.Refused
	}
	return "the search starts from " + from + "; " + why
}
