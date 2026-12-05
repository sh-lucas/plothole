package main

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
	Domain   []string // from CHECK (col IN (...)); string form
	FKTable  string
	FKColumn string
}

type Table struct {
	Name    string
	Columns []*Column
	ByName  map[string]*Column
	View    bool
}

type Schema struct {
	Tables map[string]*Table
	Order  []string
	SQL    []string // statements to recreate it (files' contents)
}

var reCheckIn = regexp.MustCompile(`(?is)CHECK\s*\(\s*"?(\w+)"?\s+IN\s*\(([^()]*)\)\s*\)`)

// LoadSchema applies the schema files to an in-memory SQLite and introspects it.
func LoadSchema(files []string) (schema *Schema, db *sql.DB, err error) {
	db, err = sql.Open("sqlite", ":memory:")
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
			c := &Column{Name: strings.ToLower(name), Type: strings.ToUpper(typ), NotNull: notnull == 1, Default: dflt, PK: pk > 0}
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
			for fr.Next() {
				var id, seq int
				var table, from string
				var to sql.NullString
				var a, b, c string
				if err := fr.Scan(&id, &seq, &table, &from, &to, &a, &b, &c); err != nil {
					return nil, nil, err
				}
				if col := t.ByName[strings.ToLower(from)]; col != nil {
					col.FKTable = strings.ToLower(table)
					col.FKColumn = strings.ToLower(to.String)
					if col.FKColumn == "" {
						col.FKColumn = "id"
					}
				}
			}
			fr.Close()
		}
		s.Tables[t.Name] = t
		s.Order = append(s.Order, t.Name)
	}
	sort.Strings(s.Order)
	return s, db, nil
}

// PK returns the single-column primary key name (or "rowid").
func (t *Table) PK() string {
	var pks []string
	for _, c := range t.Columns {
		if c.PK {
			pks = append(pks, c.Name)
		}
	}
	if len(pks) == 1 {
		return pks[0]
	}
	return "rowid"
}

// IsState says whether a column has a closed domain (CHECK IN) — the "machine" and flag columns.
func (c *Column) IsState() bool { return len(c.Domain) > 0 }
