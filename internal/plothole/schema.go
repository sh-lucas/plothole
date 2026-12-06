package plothole

import (
	"database/sql"
	"fmt"
	"regexp"
	"sort"
	"strings"

	_ "modernc.org/sqlite"
)

type Column struct {
	Name     string
	Type     string // upper-cased declared type
	NotNull  bool
	Default  sql.NullString
	PK       bool
	PKOrder  int      // 1-based position in PRIMARY KEY (0 if not part of PK)
	Domain   []string // from CHECK (col IN (...)); string form
	FKTable  string
	FKColumn string
}

type FK struct {
	ID       int
	Cols     []string
	RefTable string
	RefCols  []string
}

type Table struct {
	Name    string
	Columns []*Column
	ByName  map[string]*Column
	FKs     []*FK
	View    bool
}

type Schema struct {
	Tables map[string]*Table
	Order  []string
	SQL    []string // statements to recreate it (files' contents)
}

var reCheckIn = regexp.MustCompile(`(?is)CHECK\s*\(\s*"?(\w+)"?\s+IN\s*\(([^()]*)\)\s*\)`)

// LoadSchema applies the schema files to an in-memory SQLite and introspects it.
func LoadSchema(files []string) (_ *Schema, _ *sql.DB, err error) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if err != nil {
			db.Close()
		}
	}()
	db.SetMaxOpenConns(1)
	for i, f := range files {
		if _, err := db.Exec(f); err != nil {
			return nil, nil, fmt.Errorf("schema file %d: %w", i, err)
		}
	}
	s := &Schema{Tables: map[string]*Table{}, SQL: files}
	rows, err := db.Query(`SELECT type, name, COALESCE(sql,'') FROM sqlite_master WHERE type IN ('table','view') AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return nil, nil, err
	}
	type tdef struct{ typ, name, sql string }
	var defs []tdef
	for rows.Next() {
		var d tdef
		if err := rows.Scan(&d.typ, &d.name, &d.sql); err != nil {
			return nil, nil, err
		}
		defs = append(defs, d)
	}
	rows.Close()
	for _, d := range defs {
		t := &Table{Name: strings.ToLower(d.name), ByName: map[string]*Column{}, View: d.typ == "view"}
		cr, err := db.Query(fmt.Sprintf(`PRAGMA table_info(%q)`, d.name))
		if err != nil {
			return nil, nil, err
		}
		for cr.Next() {
			var cid, notnull, pk int
			var name, typ string
			var dflt sql.NullString
			if err := cr.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
				return nil, nil, err
			}
			c := &Column{Name: strings.ToLower(name), Type: strings.ToUpper(typ), NotNull: notnull == 1, Default: dflt, PK: pk > 0, PKOrder: pk}
			t.Columns = append(t.Columns, c)
			t.ByName[c.Name] = c
		}
		cr.Close()
		for _, m := range reCheckIn.FindAllStringSubmatch(d.sql, -1) {
			if c := t.ByName[strings.ToLower(m[1])]; c != nil {
				for _, part := range splitTop(tokenize(m[2])) {
					if v := classify(part); v.Kind == "const" {
						c.Domain = append(c.Domain, v.Text)
					}
				}
			}
		}
		if !t.View {
			fr, err := db.Query(fmt.Sprintf(`PRAGMA foreign_key_list(%q)`, d.name))
			if err != nil {
				return nil, nil, err
			}
			type fkPart struct {
				seq      int
				refTable string
				from     string
				to       string
			}
			byID := map[int][]fkPart{}
			for fr.Next() {
				var id, seq int
				var table, from string
				var to sql.NullString
				var a, b, c string
				if err := fr.Scan(&id, &seq, &table, &from, &to, &a, &b, &c); err != nil {
					fr.Close()
					return nil, nil, err
				}
				byID[id] = append(byID[id], fkPart{
					seq:      seq,
					refTable: strings.ToLower(table),
					from:     strings.ToLower(from),
					to:       strings.ToLower(to.String),
				})
			}
			fr.Close()
			ids := make([]int, 0, len(byID))
			for id := range byID {
				ids = append(ids, id)
			}
			sort.Ints(ids)
			for _, id := range ids {
				parts := byID[id]
				sort.Slice(parts, func(i, j int) bool { return parts[i].seq < parts[j].seq })
				fk := &FK{ID: id, RefTable: parts[0].refTable}
				for _, p := range parts {
					fk.Cols = append(fk.Cols, p.from)
					fk.RefCols = append(fk.RefCols, p.to)
				}
				t.FKs = append(t.FKs, fk)
			}
		}
		s.Tables[t.Name] = t
		s.Order = append(s.Order, t.Name)
	}
	sort.Strings(s.Order)
	// Resolve omitted FK target columns against referenced PKs and populate single-column FK shortcuts.
	for _, name := range s.Order {
		t := s.Tables[name]
		for _, fk := range t.FKs {
			var refPKs []*Column
			if rt := s.Tables[fk.RefTable]; rt != nil {
				refPKs = rt.PKCols()
			}
			for i, rc := range fk.RefCols {
				if rc != "" {
					continue
				}
				if i < len(refPKs) {
					fk.RefCols[i] = refPKs[i].Name
				} else if len(fk.Cols) == 1 {
					fk.RefCols[i] = "id"
				}
			}
			if len(fk.Cols) == 1 {
				if col := t.ByName[fk.Cols[0]]; col != nil {
					col.FKTable = fk.RefTable
					col.FKColumn = fk.RefCols[0]
					if col.FKColumn == "" {
						col.FKColumn = "id"
					}
				}
			}
		}
	}
	return s, db, nil
}

// PKCols returns the table's primary key columns ordered by PKOrder (1-based).
func (t *Table) PKCols() []*Column {
	var pks []*Column
	for _, c := range t.Columns {
		if c.PK {
			pks = append(pks, c)
		}
	}
	sort.Slice(pks, func(i, j int) bool {
		if pks[i].PKOrder != pks[j].PKOrder {
			return pks[i].PKOrder < pks[j].PKOrder
		}
		return pks[i].Name < pks[j].Name
	})
	return pks
}

// PK returns the single-column primary key name (or "rowid").
func (t *Table) PK() string {
	pks := t.PKCols()
	if len(pks) == 1 {
		return pks[0].Name
	}
	return "rowid"
}

// IsUUID reports whether a column holds UUID values (by declared type or default expression).
func (c *Column) IsUUID() bool {
	if strings.Contains(c.Type, "UUID") {
		return true
	}
	return c.Default.Valid && strings.Contains(strings.ToLower(c.Default.String), "uuid")
}

// IsState says whether a column has a closed domain (CHECK IN) — the "machine" and flag columns.
func (c *Column) IsState() bool { return len(c.Domain) > 0 }
