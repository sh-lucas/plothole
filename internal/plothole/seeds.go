package plothole

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// Seed is a pre-state: SQL statements that build it on an empty schema.
type Seed struct {
	Name    string   `json:"name"`
	Stmts   []string `json:"stmts"`
	Initial bool     `json:"initial,omitempty"` // root row(s) with no dependent rows: start of reachability search
	File    string   `json:"-"`                 // the seed file it comes from
}

// coneTable is a table referenced by the invariants, placed in the row tree.
type coneTable struct {
	T          *Table
	Parent     string   // structural parent table ("" for the root and singletons)
	FKCol      *Column  // column pointing to Parent
	ReqParents []string // all cone tables referenced by NOT NULL/PK FKs of T (excluding T)
	Depth      int      // 0 root/singleton, 1 child of root, 2 grandchild...
	Vars       []*Column
	Tuples     [][]string // SQL literals, one per var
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
	Refused    string   // why no synthetic pre-state could be built
	Bootstrap  []string // tables filled for the fallback initial state (bootstrap.go)
	Fallback   bool     // Generate found no initial state
}

type SeedGen struct {
	S            *Schema
	Invs         []*Invariant
	Dialect      string // "" or "sqlite" for SQLite; "postgres" for PostgreSQL
	Now          string // SQL timestamp text
	MaxChildren  int
	MaxSeeds     int
	MaxCand      int
	Pref         map[string]map[string]int // column name -> literal compared with '=' in the code's queries -> count
	Inserts      []*DML                    // INSERT statements of the project: initial values of the root
	Inserted     map[string]bool           // tables a checked entrypoint inserts into, left empty by Bootstrap
	ColumnValues map[string][]string       // "table.col" (lowercase) -> override domain/default values
}

func formatNum(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

func (g *SeedGen) isPG() bool { return g.Dialect == "postgres" }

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
			return g.sqlLit(c, dom[idx])
		}
	}
	if t != nil && c != nil && c.IsUUID() {
		// rows of different tables never share a UUID in production: if they did here, an id
		// passed where another table's id belongs would go unnoticed
		n := sort.SearchStrings(g.S.Order, t.Name) + 1
		return fmt.Sprintf("'00000000-%04d-4000-8000-%012d'", n, id)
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
				dv := classify(tokenize(c.Default.String))
				switch dv.Kind {
				case "const":
					out[c.Name][g.sqlLit(c, dv.Text)] = true
				case "null":
					out[c.Name]["NULL"] = true
				default:
					// Non-constant default (e.g. gen_random_uuid(), now()): fall back to trimmed literal only for simple values.
					raw := strings.Trim(c.Default.String, "'\"")
					if !strings.Contains(raw, "(") && !strings.Contains(raw, "::") {
						out[c.Name][g.sqlLit(c, raw)] = true
					} else {
						any[c.Name] = true
					}
				}
			case !ok, v.Kind == "null":
				out[c.Name]["NULL"] = true
			case v.Kind == "const":
				out[c.Name][g.sqlLit(c, v.Text)] = true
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
var reTimeVal = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}`)

func isTimeType(c *Column) bool {
	if c == nil {
		return false
	}
	return strings.Contains(c.Type, "TIMESTAMP") ||
		strings.Contains(c.Type, "DATETIME") ||
		c.Type == "DATE"
}

func isTimeCol(c *Column) bool {
	if c == nil {
		return false
	}
	if isTimeType(c) {
		return true
	}
	if len(c.Domain) > 0 {
		return false
	}
	return reTimeCol.MatchString(c.Name)
}

// isTemporalStateCol reports whether c should be tracked via the presence abstraction "set:<col>"
// rather than raw values in abstract state keys. Real TIMESTAMP/DATETIME/DATE columns always use
// "set:" (so now() drift never explodes states); name-matched text columns only do so when they do
// not have an explicit enum domain or non-timestamp column_values override.
func isTemporalStateCol(c *Column, colVals []string) bool {
	if c == nil {
		return false
	}
	if isTimeType(c) {
		return true
	}
	if len(c.Domain) > 0 || !reTimeCol.MatchString(c.Name) {
		return false
	}
	for _, v := range colVals {
		v = strings.TrimSpace(v)
		if v == "" || strings.EqualFold(v, "null") {
			continue
		}
		if !reTimeVal.MatchString(v) {
			return false
		}
	}
	return true
}

func sqlLit(c *Column, v string) string {
	return sqlLitDialect("sqlite", c, v)
}

func (g *SeedGen) sqlLit(c *Column, v string) string {
	return sqlLitDialect(g.Dialect, c, v)
}

func sqlLitDialect(dialect string, c *Column, v string) string {
	if strings.EqualFold(v, "NULL") {
		return "NULL"
	}
	if dialect == "postgres" && c != nil && strings.Contains(c.Type, "BOOL") {
		if v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "t") {
			return "TRUE"
		}
		if v == "0" || strings.EqualFold(v, "false") || strings.EqualFold(v, "f") {
			return "FALSE"
		}
	}
	isNumeric := c == nil || (!c.IsTextLike() && !strings.Contains(c.Type, "UUID") && !strings.Contains(c.Type, "BYTEA") && !strings.Contains(c.Type, "JSON") && !strings.HasSuffix(c.Type, "[]"))
	if isNumeric {
		if _, err := strconv.ParseFloat(v, 64); err == nil {
			return v
		}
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
		return g.sqlLit(c, best)
	}
	if c.IsUUID() {
		return pkValue(c, id)
	}
	t := c.Type
	if g.isPG() {
		switch {
		case strings.HasSuffix(t, "[]"):
			return "'{}'"
		case strings.Contains(t, "BOOL"):
			return "FALSE"
		case strings.Contains(t, "BYTEA"):
			return "'\\x'"
		case strings.Contains(t, "JSON"):
			return "'{}'"
		case strings.Contains(t, "TIMESTAMP"):
			return "'" + strings.ReplaceAll(g.Now, " ", "T") + "Z'"
		case strings.Contains(t, "INTERVAL"):
			return "'1 second'"
		case strings.Contains(t, "POINT"):
			return "'(0,0)'"
		case strings.HasPrefix(t, "TIME"):
			return "'00:00:00'"
		case t == "DATE":
			if len(g.Now) >= 10 {
				return "'" + g.Now[:10] + "'"
			}
			return "'2026-01-01'"
		case strings.Contains(t, "BIT"):
			return "B'0'"
		case strings.Contains(t, "XML"):
			return "'<x/>'"
		case strings.Contains(t, "INET"), strings.Contains(t, "CIDR"):
			return "'127.0.0.1'"
		case strings.Contains(t, "INT"), strings.Contains(t, "REAL"), strings.Contains(t, "NUM"), strings.Contains(t, "DEC"),
			strings.Contains(t, "FLOA"), strings.Contains(t, "DOUB"), strings.Contains(t, "SERIAL"), strings.Contains(t, "MONEY"):
			return formatNum(c.Hint.num(0))
		}
		if reTimeCol.MatchString(c.Name) {
			return "'" + strings.ReplaceAll(g.Now, " ", "T") + "Z'"
		}
		if fv, ok := seedFormatValue(c.Name, id); ok {
			return g.sqlLit(c, c.Hint.text(fv, id))
		}
		return g.sqlLit(c, c.Hint.text(fmt.Sprintf("%s%d", c.Name, id), id))
	}
	switch {
	case strings.Contains(t, "INT"), strings.Contains(t, "REAL"), strings.Contains(t, "NUM"), strings.Contains(t, "DEC"),
		strings.Contains(t, "FLOA"), strings.Contains(t, "DOUB"), strings.Contains(t, "BOOL"):
		return formatNum(c.Hint.num(0))
	case strings.Contains(t, "BLOB"):
		return "X''"
	}
	if reTimeCol.MatchString(c.Name) {
		return "'" + g.Now + "'"
	}
	if fv, ok := seedFormatValue(c.Name, id); ok {
		return g.sqlLit(c, c.Hint.text(fv, id))
	}
	return g.sqlLit(c, c.Hint.text(fmt.Sprintf("%s%d", c.Name, id), id))
}

var (
	reSeedCPF   = regexp.MustCompile(`(?i)(^|_)cpf($|_)`)
	reSeedCNPJ  = regexp.MustCompile(`(?i)(^|_)cnpj($|_)`)
	reSeedEmail = regexp.MustCompile(`(?i)(^|_)e?_?mail$`)
	reSeedPhone = regexp.MustCompile(`(?i)(^|_)(phone|celular|telefone|fone|whatsapp)$`)
	reSeedZone  = regexp.MustCompile(`(?i)(^|_)(time_?zone|tz|fuso)$`)
	reSeedMoney = regexp.MustCompile(`(?i)(^|_)(currency|moeda|currency_code)$`)
	reSeedCEP   = regexp.MustCompile(`(?i)(^|_)(cep|zip|zip_code|postal_code)$`)
)

// validCPF generates a deterministic, unique, mod-11-valid 11-digit CPF for 1-based id.
func validCPF(id int) string {
	if id < 1 {
		id = 1
	}
	// Avoid all-equal digits by mixing id into a non-repeating 9-digit base.
	base := 100000000 + (id*7919)%899999999
	var d [11]int
	n := base
	for i := 8; i >= 0; i-- {
		d[i] = n % 10
		n /= 10
	}
	s1 := 0
	for i := 0; i < 9; i++ {
		s1 += d[i] * (10 - i)
	}
	d[9] = (s1 * 10) % 11
	if d[9] == 10 {
		d[9] = 0
	}
	s2 := 0
	for i := 0; i < 10; i++ {
		s2 += d[i] * (11 - i)
	}
	d[10] = (s2 * 10) % 11
	if d[10] == 10 {
		d[10] = 0
	}
	var b strings.Builder
	b.Grow(11)
	for _, x := range d {
		b.WriteByte(byte('0' + x))
	}
	return b.String()
}

// validCNPJ generates a deterministic, unique, mod-11-valid 14-digit CNPJ for 1-based id.
func validCNPJ(id int) string {
	if id < 1 {
		id = 1
	}
	base := 11222333 + (id*97)%80000000
	var d [14]int
	n := base
	for i := 7; i >= 0; i-- {
		d[i] = n % 10
		n /= 10
	}
	d[8], d[9], d[10], d[11] = 0, 0, 0, 1
	w1 := [12]int{5, 4, 3, 2, 9, 8, 7, 6, 5, 4, 3, 2}
	s1 := 0
	for i := 0; i < 12; i++ {
		s1 += d[i] * w1[i]
	}
	if r := s1 % 11; r < 2 {
		d[12] = 0
	} else {
		d[12] = 11 - r
	}
	w2 := [13]int{6, 5, 4, 3, 2, 9, 8, 7, 6, 5, 4, 3, 2}
	s2 := 0
	for i := 0; i < 13; i++ {
		s2 += d[i] * w2[i]
	}
	if r := s2 % 11; r < 2 {
		d[13] = 0
	} else {
		d[13] = 11 - r
	}
	var b strings.Builder
	b.Grow(14)
	for _, x := range d {
		b.WriteByte(byte('0' + x))
	}
	return b.String()
}

// seedFormatValue returns a deterministic, unique, format-valid string for columns whose name
// indicates a common validated format (CPF, CNPJ, email, E.164 phone, CEP) so regex/LIKE CHECK
// constraints and UNIQUE constraints both succeed during seed generation.
func seedFormatValue(colName string, id int) (string, bool) {
	if id < 1 {
		id = 1
	}
	switch {
	case reSeedCPF.MatchString(colName):
		return validCPF(id), true
	case reSeedCNPJ.MatchString(colName):
		return validCNPJ(id), true
	case reSeedEmail.MatchString(colName):
		return fmt.Sprintf("user%d@example.com", id), true
	case reSeedPhone.MatchString(colName):
		return fmt.Sprintf("+551198765%04d", id%10000), true
	case reSeedZone.MatchString(colName):
		return "America/Sao_Paulo", true
	case reSeedMoney.MatchString(colName):
		return []string{"BRL", "USD", "EUR", "GBP", "JPY"}[(id-1)%5], true
	case reSeedCEP.MatchString(colName):
		return fmt.Sprintf("%08d", 1001000+id), true
	}
	return "", false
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
	// Collect every NOT NULL/PK foreign key from each cone table to another cone table, and
	// topologically order cts so every required parent precedes its child during DFS (needed for
	// associative tables with 2+ NOT NULL FKs when the DB enforces FKs, e.g. Postgres).
	origIdx := make(map[string]int, len(cts))
	inDeg := make(map[string]int, len(cts))
	children := map[string][]string{}
	for i, ct := range cts {
		origIdx[ct.T.Name] = i
		seenP := map[string]bool{}
		addReq := func(ref string) {
			if ref == "" || ref == ct.T.Name || !inCone[ref] || seenP[ref] {
				return
			}
			seenP[ref] = true
			ct.ReqParents = append(ct.ReqParents, ref)
			children[ref] = append(children[ref], ct.T.Name)
			inDeg[ct.T.Name]++
		}
		for _, c := range ct.T.Columns {
			if c.FKTable != "" && (c.NotNull || c.PK) {
				addReq(c.FKTable)
			}
		}
		for _, fk := range ct.T.FKs {
			if fk.RefTable == "" || fk.RefTable == ct.T.Name || !inCone[fk.RefTable] {
				continue
			}
			for _, cn := range fk.Cols {
				if c := ct.T.ByName[cn]; c != nil && (c.NotNull || c.PK) {
					addReq(fk.RefTable)
					break
				}
			}
		}
	}
	var ready []string
	for _, ct := range cts {
		if inDeg[ct.T.Name] == 0 {
			ready = append(ready, ct.T.Name)
		}
	}
	sortReady := func() {
		sort.Slice(ready, func(i, j int) bool { return origIdx[ready[i]] < origIdx[ready[j]] })
	}
	sortReady()
	topo := make([]*coneTable, 0, len(cts))
	emitted := make(map[string]bool, len(cts))
	for len(ready) > 0 {
		cur := ready[0]
		ready = ready[1:]
		topo = append(topo, placed[cur])
		emitted[cur] = true
		added := false
		for _, ch := range children[cur] {
			inDeg[ch]--
			if inDeg[ch] == 0 {
				ready = append(ready, ch)
				added = true
			}
		}
		if added {
			sortReady()
		}
	}
	if len(topo) < len(cts) {
		for _, ct := range cts {
			if !emitted[ct.T.Name] {
				topo = append(topo, ct)
			}
		}
	}
	cts = topo
	// the root's lifecycle columns (text/enum CHECK/override domains with 3+ values) are always enumerated:
	// rules rarely mention them, but they gate almost every entrypoint
	for _, c := range g.S.Tables[root].Columns {
		if len(g.domainOf(root, c)) >= 3 && c.IsTextLike() {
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
					vals = append(vals, g.sqlLit(c, d))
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
	sql, _ := rb.insertKeyed(t, id, k, vals)
	return sql
}

// insertKeyed is insert plus the row's primary-key literals ("" when the table has no PK),
// so callers can skip rows whose key repeats (e.g. a PK domain smaller than the row count).
func (rb *rowBuilder) insertKeyed(t *Table, id, k int, vals map[string]string) (string, string) {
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
	var cols, lits, pk []string
	overriding := ""
	for _, c := range t.Columns {
		v, ok := vals[c.Name]
		if c.Computed {
			continue
		}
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
		if c.Always {
			overriding = " OVERRIDING SYSTEM VALUE"
		}
		if c.PK {
			pk = append(pk, v)
		}
	}
	return fmt.Sprintf("INSERT INTO %q (%s)%s VALUES (%s)", t.Name, strings.Join(cols, ","), overriding, strings.Join(lits, ",")), strings.Join(pk, "\x00")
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

// Space computes the invariant cone and variable tables without enumerating synthetic seeds.
// Used when seeds.only_files is enabled so stateTables, focusTables, and root tracking still work.
func (g *SeedGen) Space() (*SeedSpace, error) {
	root, cts, err := g.cone()
	if err != nil {
		return nil, err
	}
	return &SeedSpace{Root: root, Tables: cts}, nil
}

// baseRowError means the schema refuses the rows every synthetic pre-state is built on.
type baseRowError struct{ error }

func (e *baseRowError) Unwrap() error { return e.error }

// Initials is Generate with a fallback: a schema that refuses every hand-made row (a trigger that
// demands more than column types tell) still has a start, the reference rows it does accept.
func (g *SeedGen) Initials(db *sql.DB) ([]Seed, *SeedSpace, error) {
	seeds, sp, err := g.Generate(db)
	if base := (*baseRowError)(nil); errors.As(err, &base) {
		if sp, err = g.Space(); err == nil {
			sp.Refused = base.Error()
		}
	}
	if err != nil {
		return nil, nil, err
	}
	if sp.Initial == 0 {
		sp.Fallback = true
		if seeds, err = g.addBootstrap(db, seeds, sp); err != nil {
			return nil, nil, err
		}
	}
	return seeds, sp, nil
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
	type seedStmt struct {
		table string
		sql   string
	}
	catRows := max(2, g.MaxChildren)
	var catalog []seedStmt
	catKeys := map[string]bool{}
	addCatalog := func(tname string) {
		for k := 1; k <= catRows; k++ {
			sql, key := rb.insertKeyed(g.S.Tables[tname], k, k, nil)
			// a configured PK domain smaller than catRows repeats keys: keep the first row only
			// (refs to row k resolve to the same key, so they still point at an existing row)
			if key != "" {
				if catKeys[tname+"\x00"+key] {
					continue
				}
				catKeys[tname+"\x00"+key] = true
			}
			catalog = append(catalog, seedStmt{table: tname, sql: sql})
		}
	}
	for i := 0; i < len(rb.order); i++ { // rb.order grows while building
		addCatalog(rb.order[i])
	}
	prevCatalog := len(rb.order)
	// aggregate completion: one row in each other table hanging from the root by a NOT NULL FK
	var completion []seedStmt
	for _, name := range g.S.Order {
		t := g.S.Tables[name]
		if t.View || rb.cone[name] || rb.catalog[name] {
			continue
		}
		for _, c := range t.Columns {
			if c.FKTable == root && c.NotNull {
				completion = append(completion, seedStmt{table: name, sql: rb.insert(t, 1, 1, nil)})
				sp.Completion = append(sp.Completion, name)
				break
			}
		}
	}
	for i := prevCatalog; i < len(rb.order); i++ {
		addCatalog(rb.order[i])
	}
	sp.Catalog = append(sp.Catalog, rb.order...)

	topoRank := map[string]int{}
	for idx, tname := range g.S.TopoOrder() {
		topoRank[tname] = idx
	}
	orderStmts := func(parts ...[]seedStmt) []string {
		var all []seedStmt
		for _, p := range parts {
			all = append(all, p...)
		}
		sort.SliceStable(all, func(i, j int) bool {
			return topoRank[all[i].table] < topoRank[all[j].table]
		})
		out := make([]string, len(all))
		for i, s := range all {
			out[i] = s.sql
		}
		return out
	}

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
	rowsFor := func(i, choice int) []seedStmt {
		ct := cts[i]
		var stmts []seedStmt
		for r, tu := range dims[i][choice].rows {
			vals := map[string]string{}
			for j, c := range ct.Vars {
				vals[c.Name] = tu[j]
			}
			if ct.FKCol != nil {
				vals[ct.FKCol.Name] = rb.refValue(ct.FKCol.FKTable, ct.FKCol.FKColumn, 1, 0)
			}
			stmts = append(stmts, seedStmt{table: ct.T.Name, sql: rb.insert(ct.T, r+1, r+1, vals)})
		}
		return stmts
	}
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer conn.Close()
	if g.isPG() {
		if err := attachPrePG(ctx, conn, g.S); err != nil {
			return nil, nil, err
		}
		if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
			return nil, nil, err
		}
		defer conn.ExecContext(ctx, "ROLLBACK")
		// In Postgres FKs are enforced, so only insert catalog rows before DFS (completion rows hang from root).
		for _, s := range orderStmts(catalog) {
			if _, err := conn.ExecContext(ctx, s); err != nil {
				return nil, nil, &baseRowError{fmt.Errorf("base row: %s: %w", s, err)}
			}
		}
	} else {
		if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
			return nil, nil, err
		}
		for _, s := range orderStmts(catalog, completion) {
			if _, err := conn.ExecContext(ctx, s); err != nil {
				return nil, nil, &baseRowError{fmt.Errorf("base row: %s: %w", s, err)}
			}
		}
		if err := attachPre(ctx, conn, g.S, ":memory:"); err != nil {
			return nil, nil, err
		}
	}
	// invariants become checkable at the first level where all their tables are assigned
	level := map[string]int{}
	for i, ct := range cts {
		level[ct.T.Name] = i
	}
	checkAt := make([][]*Invariant, len(cts))
	for _, inv := range g.Invs {
		if inv.Promise {
			continue
		}
		lv := 0
		for _, t := range inv.Refs.Tables {
			if l, ok := level[t]; ok && l > lv {
				lv = l
			}
		}
		checkAt[lv] = append(checkAt[lv], inv)
	}
	rollbackSavepoint := func(sv string) error {
		if _, err := conn.ExecContext(ctx, "ROLLBACK TO SAVEPOINT "+sv); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, "RELEASE SAVEPOINT "+sv); err != nil {
			return err
		}
		return nil
	}
	type legalState struct {
		idx   []int
		stmts []seedStmt
		busy  bool // has rows of a promise
	}
	var legal []legalState
	// busy tells whether the rows on the connection include some that a promise is about
	busy := func() (bool, error) {
		for _, inv := range g.Invs {
			if !inv.Promise {
				continue
			}
			some, err := anyRow(ctx, conn, inv.SQL)
			if err != nil {
				return false, fmt.Errorf("leaves %s: %w", inv.Name, err)
			}
			if some {
				return true, nil
			}
		}
		return false, nil
	}
	// checked is run once per state that passed everything else. On Postgres it fires the deferred
	// constraints, which otherwise only run at the COMMIT this enumeration never does, and drops
	// the completion rows the schema refuses.
	completionTried := false
	checked := func() (bool, error) {
		if !g.isPG() {
			return true, nil
		}
		if _, err := conn.ExecContext(ctx, "SAVEPOINT leaf"); err != nil {
			return false, err
		}
		_, bad := conn.ExecContext(ctx, "SET CONSTRAINTS ALL IMMEDIATE")
		if err := rollbackSavepoint("leaf"); err != nil {
			return false, err
		}
		if bad != nil {
			if !isConstraintErr(bad) {
				return false, bad
			}
			return false, nil
		}
		if completionTried {
			return true, nil
		}
		completionTried = true
		var keep []seedStmt
		for _, st := range completion {
			if _, err := conn.ExecContext(ctx, "SAVEPOINT leaf"); err != nil {
				return false, err
			}
			_, bad := conn.ExecContext(ctx, st.sql)
			if bad == nil {
				_, bad = conn.ExecContext(ctx, "SET CONSTRAINTS ALL IMMEDIATE")
			}
			if err := rollbackSavepoint("leaf"); err != nil {
				return false, err
			}
			if bad == nil {
				keep = append(keep, st)
			}
		}
		completion = keep
		return true, nil
	}
	idx := make([]int, len(cts))
	parentRows := map[string]int{}
	missingReqParent := func(i int, ct *coneTable) bool {
		for _, p := range ct.ReqParents {
			if lv, ok := level[p]; ok && lv < i && parentRows[p] == 0 {
				return true
			}
		}
		return false
	}
	var dfs func(i int, stmts []seedStmt) error
	dfs = func(i int, stmts []seedStmt) error {
		if i == len(cts) {
			if ok, err := checked(); err != nil || !ok {
				return err
			}
			has, err := busy()
			if err != nil {
				return err
			}
			legal = append(legal, legalState{idx: append([]int(nil), idx...), stmts: append([]seedStmt(nil), stmts...), busy: has})
			return nil
		}
		ct := cts[i]
		for c := range dims[i] {
			if sp.Candidates >= g.MaxCand {
				sp.Truncated = true
				return nil
			}
			n := len(dims[i][c].rows)
			if n > 0 && missingReqParent(i, ct) {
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
				if _, err := conn.ExecContext(ctx, st.sql); err != nil {
					if isConstraintErr(err) {
						ok = false
						break
					}
					return fmt.Errorf("%s: %w", st.sql, err)
				}
			}
			if ok {
				for _, inv := range checkAt[i] {
					bad, err := anyRow(ctx, conn, inv.SQL)
					if err != nil {
						return fmt.Errorf("invariant %s: %w", inv.Name, err)
					}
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
			if err := rollbackSavepoint(sv); err != nil {
				return err
			}
		}
		return nil
	}
	product := 1.0
	for i := range dims {
		product *= float64(len(dims[i]))
	}
	enumLimit := 300000.0
	if g.isPG() {
		enumLimit = 20000.0
	}
	if product <= enumLimit {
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
		var rdfs func(i int, stmts []seedStmt, force func(int) (int, bool)) (bool, error)
		rdfs = func(i int, stmts []seedStmt, force func(int) (int, bool)) (bool, error) {
			if i == len(cts) {
				if ok, err := checked(); err != nil || !ok {
					return false, err
				}
				fresh := false
				for _, pr := range featurePairs(features(cts, dims, cur)) {
					if !seenPair[pr] {
						seenPair[pr] = true
						fresh = true
					}
				}
				if fresh {
					stale = 0
					has, err := busy()
					if err != nil {
						return false, err
					}
					legal = append(legal, legalState{idx: append([]int(nil), cur...), stmts: append([]seedStmt(nil), stmts...), busy: has})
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
				if n > 0 && missingReqParent(i, ct) {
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
					if _, err := conn.ExecContext(ctx, st.sql); err != nil {
						if isConstraintErr(err) {
							ok = false
							break
						}
						return false, fmt.Errorf("%s: %w", st.sql, err)
					}
				}
				if ok {
					for _, inv := range checkAt[i] {
						bad, err := anyRow(ctx, conn, inv.SQL)
						if err != nil {
							return false, fmt.Errorf("invariant %s: %w", inv.Name, err)
						}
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
				if err := rollbackSavepoint(sv); err != nil {
					return false, err
				}
				if done {
					return true, nil
				}
			}
			return false, nil
		}
		// a wide schema whose rows never fit together by chance: more chances will not help, and
		// the caller has another way to start (bootstrap.go)
		hopeless := func() bool { return len(legal) == 0 && sp.Candidates > 20000 }
		free := func(int) (int, bool) { return 0, false }
		rootIdx := level[root]
		// initial states first: every root choice with no dependent rows
		for c := range dims[rootIdx] {
			if hopeless() {
				break
			}
			if _, err := rdfs(0, nil, func(i int) (int, bool) {
				if i == rootIdx {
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
		for sp.Candidates < g.MaxCand/10 && !hopeless() && stale < 3000 && len(legal) < 4*g.MaxSeeds {
			if _, err := rdfs(0, nil, free); err != nil {
				return nil, nil, err
			}
		}
	}
	sp.Legal = len(legal)
	// keep a pairwise cover: every pair of (table choice, table choice) seen in some legal state
	// interleave by root choice so any prefix covers every root state
	rootIdx := level[root]
	byRoot := map[int][]legalState{}
	var roots []int
	for _, ls := range legal {
		r := ls.idx[rootIdx]
		if _, ok := byRoot[r]; !ok {
			roots = append(roots, r)
		}
		byRoot[r] = append(byRoot[r], ls)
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
		if ls.busy { // a promise is about rows that calls bring in
			return false
		}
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
			seeds = append(seeds, Seed{Name: fmt.Sprintf("i%d", len(seeds)), Initial: true, Stmts: orderStmts(catalog, ls.stmts, completion)})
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
			seeds = append(seeds, Seed{Name: fmt.Sprintf("s%d", len(seeds)), Stmts: orderStmts(catalog, ls.stmts, completion)})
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
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23505", "23514", "23502", "23503", "23P01", "23001", "23000", "P0001":
			return true
		}
	}
	s := strings.ToUpper(err.Error())
	return strings.Contains(s, "UNIQUE CONSTRAINT") ||
		strings.Contains(s, "PRIMARY KEY") ||
		strings.Contains(s, "CHECK CONSTRAINT") ||
		strings.Contains(s, "NOT NULL CONSTRAINT") ||
		strings.Contains(s, "FOREIGN KEY CONSTRAINT") ||
		strings.Contains(s, "DUPLICATE KEY") ||
		strings.Contains(s, "VIOLATES") ||
		strings.Contains(s, "SQLSTATE 23505") ||
		strings.Contains(s, "SQLSTATE 23514") ||
		strings.Contains(s, "SQLSTATE 23502") ||
		strings.Contains(s, "SQLSTATE 23503")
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

// attachPrePG ensures schema "pre" has an empty copy of every public table in Postgres.
func attachPrePG(ctx context.Context, conn *sql.Conn, s *Schema) error {
	if _, err := conn.ExecContext(ctx, "CREATE SCHEMA IF NOT EXISTS pre"); err != nil {
		return fmt.Errorf("create pre schema: %w", err)
	}
	for _, name := range s.Order {
		if t := s.Tables[name]; t != nil && !t.View {
			q := fmt.Sprintf("CREATE TABLE IF NOT EXISTS pre.%s (LIKE public.%s)", pgQuoteIdent(name), pgQuoteIdent(name))
			if _, err := conn.ExecContext(ctx, q); err != nil {
				return fmt.Errorf("pre.%s: %w", name, err)
			}
		}
	}
	return nil
}

// anyRow reports whether a query returns a row. Some drivers only tell on the first read that a
// query failed.
func anyRow(ctx context.Context, conn *sql.Conn, q string) (bool, error) {
	rows, err := conn.QueryContext(ctx, q)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	return rows.Next(), rows.Err()
}
