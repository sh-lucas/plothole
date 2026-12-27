package plothole

import (
	"database/sql"
	"fmt"
	"regexp"
	"slices"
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
	Domain   []string // from CHECK (col IN (...)), CHECK (col = ANY (ARRAY[...])), or PG ENUM
	IsEnum   bool     // true for native Postgres ENUM columns
	FKTable  string
	FKColumn string
	Hint     colHint // bounds, lengths and patterns from CHECK constraints
	Always   bool    // GENERATED ALWAYS AS IDENTITY: an explicit value needs OVERRIDING SYSTEM VALUE
	Computed bool    // GENERATED ALWAYS AS (expr): never written
}

type FK struct {
	ID       int
	Name     string // constraint name (Postgres)
	OnDelete string // NO ACTION, CASCADE, SET NULL...
	OnUpdate string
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
	ViewSQL string // the view's defining query
}

type Schema struct {
	Tables map[string]*Table
	Order  []string
	SQL    []string // statements to recreate it (files' contents)
	// Triggers holds every trigger with the code it runs
	Triggers []triggerDef
}

var reCheckIn = regexp.MustCompile(`(?is)CHECK\s*\(\s*"?(\w+)"?\s+IN\s*\(([^()]*)\)\s*\)`)
var reCheckAnyArray = regexp.MustCompile(`(?is)"?(\w+)"?\s*(?:\)\s*::\s*[a-zA-Z0-9_ "\[\]]+|\s*::\s*[a-zA-Z0-9_ "\[\]]+)?\s*=\s*ANY\s*\(\s*\(*\s*ARRAY\s*\[([^\]]+)\]`)

type checkDomain struct {
	col  string
	vals []string
}

// parseCheckDomains extracts closed column domains from SQL CHECK constraints,
// supporting both `CHECK (col IN (...))` and Postgres's normalized
// `CHECK ((col = ANY (ARRAY['a'::text, 'b'::text])))` forms.
func parseCheckDomains(def string) []checkDomain {
	var out []checkDomain
	for _, m := range reCheckIn.FindAllStringSubmatch(def, -1) {
		var vals []string
		for _, part := range splitTop(tokenize(m[2])) {
			if v := classify(part); v.Kind == "const" {
				vals = append(vals, v.Text)
			}
		}
		if len(vals) > 0 {
			out = append(out, checkDomain{col: strings.ToLower(m[1]), vals: vals})
		}
	}
	for _, loc := range reCheckAnyArray.FindAllStringSubmatchIndex(def, -1) {
		prefix := strings.ToUpper(strings.TrimSpace(def[:loc[0]]))
		if strings.HasSuffix(prefix, "NOT") || strings.HasSuffix(prefix, "NOT (") || strings.HasSuffix(prefix, "NOT(") {
			continue
		}
		colName := def[loc[2]:loc[3]]
		arrText := def[loc[4]:loc[5]]
		var vals []string
		for _, part := range splitTop(tokenize(arrText)) {
			if v := classify(part); v.Kind == "const" {
				vals = append(vals, v.Text)
			}
		}
		if len(vals) > 0 {
			out = append(out, checkDomain{col: strings.ToLower(colName), vals: vals})
		}
	}
	return out
}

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
		if t.View {
			t.ViewSQL = d.sql
		}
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
		for _, cd := range parseCheckDomains(d.sql) {
			if c := t.ByName[cd.col]; c != nil {
				c.Domain = append(c.Domain, cd.vals...)
			}
		}
		t.addCheckHints(d.sql)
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
				onDelete string
				onUpdate string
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
					onDelete: strings.ToUpper(b),
					onUpdate: strings.ToUpper(a),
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
				fk := &FK{ID: id, RefTable: parts[0].refTable, OnDelete: parts[0].onDelete, OnUpdate: parts[0].onUpdate}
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
	tr, err := db.Query(`SELECT tbl_name, sql FROM sqlite_master WHERE type = 'trigger' AND sql IS NOT NULL ORDER BY name`)
	if err != nil {
		return nil, nil, err
	}
	for tr.Next() {
		var d triggerDef
		if err := tr.Scan(&d.Table, &d.Body); err != nil {
			tr.Close()
			return nil, nil, err
		}
		d.Table = strings.ToLower(d.Table)
		s.Triggers = append(s.Triggers, d)
	}
	tr.Close()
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

// expandViews adds to refs the tables behind every view it reads (transitively), so an invariant
// over a view is about the rows the view is computed from.
func (s *Schema) expandViews(refs *SQLRefs) {
	if s == nil || refs == nil {
		return
	}
	has := map[string]bool{}
	for _, t := range refs.Tables {
		has[t] = true
	}
	for i := 0; i < len(refs.Tables); i++ { // grows while expanding
		t := s.Tables[refs.Tables[i]]
		if t == nil || !t.View || t.ViewSQL == "" {
			continue
		}
		under := Refs(t.ViewSQL)
		s.resolveBare(under)
		for _, u := range under.Tables {
			ut := s.Tables[u]
			if ut == nil || u == t.Name {
				continue
			}
			if !has[u] {
				has[u] = true
				refs.Tables = append(refs.Tables, u)
			}
			for _, c := range under.Columns[u] {
				if ut.ByName[c] != nil && !slices.Contains(refs.Columns[u], c) {
					refs.Columns[u] = append(refs.Columns[u], c)
				}
			}
		}
	}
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

// IsTextLike reports whether a column holds text/string or enum values.
func (c *Column) IsTextLike() bool {
	return c.IsEnum || strings.Contains(c.Type, "TEXT") || strings.Contains(c.Type, "CHAR")
}

// IsNumeric reports whether a column holds a plain number.
func (c *Column) IsNumeric() bool {
	if c.IsTextLike() || c.IsUUID() || strings.Contains(c.Type, "INTERVAL") || strings.Contains(c.Type, "POINT") || strings.HasSuffix(c.Type, "[]") {
		return false
	}
	for _, k := range []string{"INT", "REAL", "NUM", "DEC", "FLOA", "DOUB", "MONEY"} {
		if strings.Contains(c.Type, k) {
			return true
		}
	}
	return false
}

// IsState says whether a column has a closed domain (CHECK IN / ENUM) — the "machine" and flag columns.
func (c *Column) IsState() bool { return len(c.Domain) > 0 }

// TopoOrder returns all non-view tables ordered so parent tables precede child tables
// according to foreign keys, with alphabetical tie-breaking (and alphabetical fallback on cycles).
func (s *Schema) TopoOrder() []string {
	var tables []string
	present := map[string]bool{}
	for _, name := range s.Order {
		if t := s.Tables[name]; t != nil && !t.View {
			tables = append(tables, name)
			present[name] = true
		}
	}
	inDeg := map[string]int{}
	children := map[string][]string{}
	edgeSeen := map[[2]string]bool{}
	for _, name := range tables {
		inDeg[name] = 0
	}
	for _, name := range tables {
		t := s.Tables[name]
		addParent := func(parent string) {
			if parent == "" || parent == name || !present[parent] {
				return
			}
			edge := [2]string{parent, name}
			if edgeSeen[edge] {
				return
			}
			edgeSeen[edge] = true
			children[parent] = append(children[parent], name)
			inDeg[name]++
		}
		for _, fk := range t.FKs {
			addParent(fk.RefTable)
		}
		for _, c := range t.Columns {
			addParent(c.FKTable)
		}
	}
	var ready []string
	for _, name := range tables {
		if inDeg[name] == 0 {
			ready = append(ready, name)
		}
	}
	sort.Strings(ready)
	out := make([]string, 0, len(tables))
	placed := map[string]bool{}
	for len(ready) > 0 {
		cur := ready[0]
		ready = ready[1:]
		out = append(out, cur)
		placed[cur] = true
		added := false
		for _, ch := range children[cur] {
			inDeg[ch]--
			if inDeg[ch] == 0 {
				ready = append(ready, ch)
				added = true
			}
		}
		if added {
			sort.Strings(ready)
		}
	}
	if len(out) < len(tables) {
		for _, name := range tables {
			if !placed[name] {
				out = append(out, name)
			}
		}
	}
	return out
}

// referencedBy counts, per table, the foreign keys of other tables pointing at it.
func (s *Schema) referencedBy() map[string]int {
	out := map[string]int{}
	for name, t := range s.Tables {
		for _, fk := range t.FKs {
			if fk.RefTable != name {
				out[fk.RefTable]++
			}
		}
	}
	return out
}
