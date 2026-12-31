package plothole

import (
	"slices"
	"sort"
	"strings"
)

// A deliberately small SQL reader: it only needs DML targets, assignments and simple
// predicates. Dialect specifics stay here so a Postgres reader can replace it later.

type tok struct {
	k      string // i=ident, s=string, n=number, p=param, o=operator/punct
	v      string
	quoted bool
}

func tokenize(sql string) []tok {
	var out []tok
	s := sql
	i := 0
	for i < len(s) {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '-' && i+1 < len(s) && s[i+1] == '-':
			for i < len(s) && s[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(s) && s[i+1] == '*':
			j := strings.Index(s[i+2:], "*/")
			if j < 0 {
				i = len(s)
			} else {
				i += j + 4
			}
		case c == '\'':
			j := i + 1
			var b strings.Builder
			for j < len(s) {
				if s[j] == '\'' {
					if j+1 < len(s) && s[j+1] == '\'' {
						b.WriteByte('\'')
						j += 2
						continue
					}
					break
				}
				b.WriteByte(s[j])
				j++
			}
			out = append(out, tok{k: "s", v: b.String()})
			i = j + 1
		case c == '"' || c == '`':
			j := strings.IndexByte(s[i+1:], c)
			if j < 0 {
				j = len(s) - i - 1
			}
			out = append(out, tok{k: "i", v: s[i+1 : i+1+j], quoted: true})
			i += j + 2
		case c >= '0' && c <= '9':
			j := i
			for j < len(s) && (s[j] >= '0' && s[j] <= '9' || s[j] == '.') {
				j++
			}
			out = append(out, tok{k: "n", v: s[i:j]})
			i = j
		case c == '?' || c == '$' || ((c == '@' || c == ':') && i+1 < len(s) && isIdentStart(s[i+1])):
			j := i + 1
			for j < len(s) && isIdentChar(s[j]) {
				j++
			}
			out = append(out, tok{k: "p", v: s[i:j]})
			i = j
		case isIdentStart(c):
			j := i
			for j < len(s) && isIdentChar(s[j]) {
				j++
			}
			out = append(out, tok{k: "i", v: s[i:j]})
			i = j
		default:
			two := ""
			if i+1 < len(s) {
				two = s[i : i+2]
			}
			switch two {
			case "<>", "!=", "<=", ">=", "||", "==", "::":
				out = append(out, tok{k: "o", v: two})
				i += 2
				continue
			}
			out = append(out, tok{k: "o", v: string(c)})
			i++
		}
	}
	// sqlc.arg(x) / sqlc.narg(x) / sqlc.slice(x) -> param token
	var res []tok
	for i := 0; i < len(out); i++ {
		if i+5 < len(out) && out[i].k == "i" && strings.EqualFold(out[i].v, "sqlc") && out[i+1].v == "." &&
			out[i+3].v == "(" && out[i+5].v == ")" {
			res = append(res, tok{k: "p", v: "@" + out[i+4].v})
			i += 5
			continue
		}
		res = append(res, out[i])
	}
	return res
}

func isIdentStart(c byte) bool { return c == '_' || (c|0x20 >= 'a' && c|0x20 <= 'z') }
func isIdentChar(c byte) bool  { return isIdentStart(c) || (c >= '0' && c <= '9') }

func (t tok) is(kw string) bool { return t.k == "i" && !t.quoted && strings.EqualFold(t.v, kw) }

// ValExpr classifies the right-hand side of an assignment or comparison.
type ValExpr struct {
	Kind string `json:"kind"` // const, param, null, expr
	Text string `json:"text"`
}

type Assign struct {
	Col string  `json:"col"`
	Val ValExpr `json:"val"`
}

type Atom struct {
	Col  string    `json:"col"`
	Op   string    `json:"op"`
	Vals []ValExpr `json:"vals"`
}

type DML struct {
	Kind       string   `json:"kind"` // INSERT, UPDATE, DELETE
	Table      string   `json:"table"`
	Set        []Assign `json:"set"`
	WhereAtoms []Atom   `json:"where"`
	Upsert     bool     `json:"upsert,omitempty"`
}

func (d *DML) Columns() []string {
	var out []string
	for _, a := range d.Set {
		out = append(out, a.Col)
	}
	return out
}

// stripPGCast strips trailing Postgres ::type casts (e.g. 'open'::text, $1::uuid, ('a')::character varying(50)[]).
func stripPGCast(ts []tok) []tok {
	// Find the first top-level "::" and verify that everything after it is a type specification.
	depth := 0
	castIdx := -1
	for i := 0; i < len(ts); i++ {
		if ts[i].k == "o" {
			switch ts[i].v {
			case "(":
				depth++
			case ")":
				depth--
			case "::":
				if depth == 0 && i > 0 {
					castIdx = i
				}
			}
		}
		if castIdx >= 0 {
			break
		}
	}
	if castIdx < 0 {
		return ts
	}
	// Verify every token from castIdx onward is valid in a Postgres type chain (idents, ::, [, ], parens).
	d := 0
	for i := castIdx + 1; i < len(ts); i++ {
		t := ts[i]
		if d > 0 {
			if t.k == "o" && t.v == "(" {
				d++
			} else if t.k == "o" && t.v == ")" {
				d--
			}
			continue
		}
		if t.k == "i" {
			continue
		}
		if t.k == "o" && (t.v == "::" || t.v == "[" || t.v == "]" || t.v == ".") {
			continue
		}
		if t.k == "o" && t.v == "(" {
			d++
			continue
		}
		// Found an operator like '+', '-', etc. after the cast: this is a compound expression, not a single cast value.
		return ts
	}
	if d != 0 {
		return ts
	}
	return ts[:castIdx]
}

func classify(ts []tok) ValExpr {
	// strip Postgres ::type casts, CAST(x AS T), and matching outer parens
	for {
		n := len(ts)
		ts = stripPGCast(ts)
		for len(ts) >= 3 && ts[0].k == "o" && ts[0].v == "(" && matchParen(ts, 0) == len(ts)-1 {
			ts = ts[1 : len(ts)-1]
		}
		if len(ts) >= 4 && ts[0].is("cast") && ts[1].k == "o" && ts[1].v == "(" && matchParen(ts, 1) == len(ts)-1 {
			for j := 2; j < len(ts); j++ {
				if ts[j].is("as") {
					ts = ts[2:j]
					break
				}
			}
		}
		if len(ts) == n {
			break
		}
	}
	if len(ts) == 1 {
		switch ts[0].k {
		case "s":
			return ValExpr{"const", ts[0].v}
		case "n":
			return ValExpr{"const", ts[0].v}
		case "p":
			return ValExpr{"param", ts[0].v}
		case "i":
			if ts[0].is("null") {
				return ValExpr{"null", "NULL"}
			}
			if ts[0].is("true") {
				return ValExpr{"const", "1"}
			}
			if ts[0].is("false") {
				return ValExpr{"const", "0"}
			}
		}
	}
	if len(ts) == 2 && ts[0].v == "-" && ts[1].k == "n" {
		return ValExpr{"const", "-" + ts[1].v}
	}
	var b []string
	for _, t := range ts {
		b = append(b, t.v)
	}
	return ValExpr{"expr", strings.Join(b, " ")}
}

// splitTop splits ts by top-level commas.
func splitTop(ts []tok) [][]tok {
	var out [][]tok
	depth, start := 0, 0
	for i, t := range ts {
		if t.k != "o" {
			continue
		}
		switch t.v {
		case "(":
			depth++
		case ")":
			depth--
		case ",":
			if depth == 0 {
				out = append(out, ts[start:i])
				start = i + 1
			}
		}
	}
	if start < len(ts) {
		out = append(out, ts[start:])
	}
	return out
}

// untilTop returns the index of the first top-level token matching one of kws (or len).
func untilTop(ts []tok, from int, kws ...string) int {
	depth := 0
	for i := from; i < len(ts); i++ {
		if ts[i].k == "o" {
			switch ts[i].v {
			case "(":
				depth++
				continue
			case ")":
				depth--
				continue
			}
		}
		if depth == 0 {
			for _, k := range kws {
				if ts[i].is(k) || (ts[i].k == "o" && ts[i].v == k) {
					return i
				}
			}
		}
	}
	return len(ts)
}

func matchParen(ts []tok, i int) int {
	depth := 0
	for j := i; j < len(ts); j++ {
		if ts[j].k == "o" && ts[j].v == "(" {
			depth++
		} else if ts[j].k == "o" && ts[j].v == ")" {
			depth--
			if depth == 0 {
				return j
			}
		}
	}
	return len(ts) - 1
}

func colName(ts []tok) string {
	// a.b -> b ; b -> b
	if len(ts) == 3 && ts[1].v == "." {
		return strings.ToLower(ts[2].v)
	}
	if len(ts) == 1 && ts[0].k == "i" {
		return strings.ToLower(ts[0].v)
	}
	return ""
}

func parseAssigns(ts []tok) []Assign {
	var out []Assign
	for _, part := range splitTop(ts) {
		eq := -1
		for j, t := range part {
			if t.v == "=" {
				eq = j
				break
			}
		}
		if eq <= 0 {
			continue
		}
		c := colName(part[:eq])
		if c == "" {
			continue
		}
		out = append(out, Assign{Col: c, Val: classify(part[eq+1:])})
	}
	return out
}

// parseAtoms extracts simple `col op value` predicates anywhere in ts.
func parseAtoms(ts []tok) []Atom {
	var out []Atom
	for i := 0; i < len(ts); i++ {
		if ts[i].k != "i" || isSQLKeyword(ts[i].v) {
			continue
		}
		var col string
		j := i + 1
		if j+1 < len(ts) && ts[j].v == "." && ts[j+1].k == "i" {
			col = strings.ToLower(ts[j+1].v)
			j += 2
		} else {
			col = strings.ToLower(ts[i].v)
		}
		// Skip optional ::type cast on LHS (e.g. status::text = 'open').
		for j < len(ts) && ts[j].k == "o" && ts[j].v == "::" {
			j++
			for j < len(ts) && (ts[j].k == "i" || (ts[j].k == "o" && (ts[j].v == "[" || ts[j].v == "]" || ts[j].v == "."))) {
				j++
			}
			if j < len(ts) && ts[j].k == "o" && ts[j].v == "(" {
				j = matchParen(ts, j) + 1
			}
		}
		if j >= len(ts) {
			break
		}
		op := ""
		switch {
		case ts[j].k == "o" && (ts[j].v == "=" || ts[j].v == "==" || ts[j].v == "<>" || ts[j].v == "!=" || ts[j].v == "<" || ts[j].v == ">" || ts[j].v == "<=" || ts[j].v == ">="):
			op = ts[j].v
			j++
		case ts[j].is("is") && j+1 < len(ts) && ts[j+1].is("not"):
			op = "IS NOT"
			j += 2
		case ts[j].is("is"):
			op = "IS"
			j++
		case ts[j].is("in"):
			op = "IN"
			j++
		case ts[j].is("not") && j+1 < len(ts) && ts[j+1].is("in"):
			op = "NOT IN"
			j += 2
		default:
			continue
		}
		if j >= len(ts) {
			break
		}
		var vals []ValExpr
		if (op == "IN" || op == "NOT IN") && ts[j].v == "(" {
			k := matchParen(ts, j)
			if k > j+1 && ts[j+1].is("select") {
				vals = []ValExpr{{"expr", "subquery"}}
			} else {
				for _, part := range splitTop(ts[j+1 : k]) {
					vals = append(vals, classify(part))
				}
			}
			i = k
		} else {
			end := j + 1
			if ts[j].v == "(" {
				end = matchParen(ts, j) + 1
			} else if j+2 < len(ts) && ts[j+1].v == "." {
				end = j + 3
			}
			// Include trailing ::type cast on RHS (e.g. $1::uuid, 'open'::account_status).
			for end < len(ts) && ts[end].k == "o" && ts[end].v == "::" {
				end++
				for end < len(ts) && (ts[end].k == "i" || (ts[end].k == "o" && (ts[end].v == "[" || ts[end].v == "]" || ts[end].v == "."))) {
					end++
				}
				if end < len(ts) && ts[end].k == "o" && ts[end].v == "(" {
					end = matchParen(ts, end) + 1
				}
			}
			vals = []ValExpr{classify(ts[j:end])}
			i = end - 1
		}
		out = append(out, Atom{Col: col, Op: op, Vals: vals})
	}
	return out
}

var sqlKeywords = map[string]bool{}

func init() {
	for _, k := range strings.Fields(`select from where and or not in is null update set insert into values delete
		on conflict do nothing returning as join left right inner outer cross case when then else end exists
		group by order having limit offset distinct union all with cast coalesce count sum max min
		ifnull nullif like glob between asc desc true false current_timestamp datetime date strftime
		nowait ilike lateral recursive`) {
		sqlKeywords[k] = true
	}
}

func isSQLKeyword(s string) bool { return sqlKeywords[strings.ToLower(s)] }

// parseTableRef reads `[ONLY] [schema.]table` starting at ts[i] and returns (lowercase table, next index).
func parseTableRef(ts []tok, i int) (string, int) {
	if i < len(ts) && ts[i].is("only") {
		i++
	}
	if i >= len(ts) || ts[i].k != "i" {
		return "", i
	}
	if i+2 < len(ts) && ts[i+1].v == "." && ts[i+2].k == "i" {
		return strings.ToLower(ts[i+2].v), i + 3
	}
	return strings.ToLower(ts[i].v), i + 1
}

// fromRef is one table of a FROM clause.
type fromRef struct{ schema, table, alias string }

// fromTables reads the tables of every FROM clause in ts, in order: the ones after a comma or a
// JOIN, inside parentheses and in subqueries included. The FROM of IS DISTINCT FROM and of
// EXTRACT(x FROM y) starts no list, and what is called like a function is not a table.
func fromTables(ts []tok) []fromRef {
	type level struct { // one per open parenthesis
		query bool // a SELECT, UPDATE or DELETE started here, so a FROM may follow
		list  bool // inside a FROM clause: a comma brings another table
	}
	levels := []level{{}}
	var out []fromRef
	next := false // the coming token starts an item of the list
	for i := 0; i < len(ts); i++ {
		t, lv, item := ts[i], &levels[len(levels)-1], next
		next = false
		if t.k == "o" {
			switch t.v {
			case "(": // FROM (a JOIN b ON ...) is still the list; a subquery there says SELECT
				levels = append(levels, level{list: item})
				next = item
			case ")":
				if len(levels) > 1 {
					levels = levels[:len(levels)-1]
				}
			case ",":
				next = lv.list
			case ";":
				*lv = level{}
			}
			continue
		}
		if t.k != "i" {
			continue
		}
		if !t.quoted {
			switch strings.ToLower(t.v) {
			case "select", "update", "delete":
				*lv = level{query: true}
				continue
			case "from":
				distinct := i >= 2 && ts[i-1].is("distinct") && (ts[i-2].is("is") || ts[i-2].is("not"))
				if lv.query && !distinct {
					lv.list, next = true, true
				}
				continue
			case "join":
				lv.list, next = true, true
				continue
			case "where", "group", "having", "window", "order", "limit", "offset", "fetch", "for", "union", "except",
				"intersect", "returning", "set", "values":
				lv.list = false
				continue
			case "lateral", "only":
				next = item
				continue
			}
		}
		if !item || (!t.quoted && isSQLKeyword(t.v)) {
			continue
		}
		r := fromRef{table: strings.ToLower(t.v)}
		if i+2 < len(ts) && ts[i+1].v == "." && ts[i+2].k == "i" {
			r.schema, r.table = r.table, strings.ToLower(ts[i+2].v)
			i += 2
		}
		if i+1 < len(ts) && ts[i+1].k == "o" && ts[i+1].v == "(" {
			continue
		}
		j := i + 1
		if j < len(ts) && ts[j].is("as") {
			j++
		}
		if j < len(ts) && ts[j].k == "i" && (ts[j].quoted || !isSQLKeyword(ts[j].v)) {
			r.alias = strings.ToLower(ts[j].v)
		}
		out = append(out, r)
	}
	return out
}

// ParseStatement returns everything a statement writes (nil for reads) and the tables it reads.
// WITH paid AS (UPDATE ...) INSERT ... writes twice: the parts come in the order they are written.
func ParseStatement(sql string) ([]*DML, []string) {
	ts := tokenize(sql)
	var writes []*DML
	add := func(ts []tok) {
		if d := parseDMLTokens(ts); d != nil {
			writes = append(writes, d)
		}
	}
	depth, main := 0, false // main: the statement itself was found
	for i, t := range ts {
		if t.k == "o" {
			switch t.v {
			case "(":
				depth++
			case ")":
				depth--
			}
			continue
		}
		switch {
		case depth == 0 && t.is("select"):
			main = true
		case !startsWrite(ts[i:]):
		case i > 0 && ts[i-1].k == "o" && ts[i-1].v == "(":
			add(ts[i:matchParen(ts, i-1)])
		case depth == 0 && !main && (i == 0 || !ts[i-1].is("for") && !ts[i-1].is("key")): // SELECT ... FOR [NO KEY] UPDATE
			main = true
			add(ts[i:])
		}
	}
	var reads []string
	for _, r := range fromTables(ts) {
		// a target is written, not (only) read
		if !slices.Contains(reads, r.table) && !slices.ContainsFunc(writes, func(d *DML) bool { return d.Table == r.table }) {
			reads = append(reads, r.table)
		}
	}
	return writes, reads
}

// startsWrite reports whether ts begins with INSERT INTO, REPLACE INTO, UPDATE or DELETE. REPLACE
// is also a function.
func startsWrite(ts []tok) bool {
	return ts[0].is("insert") || ts[0].is("update") || ts[0].is("delete") || ts[0].is("replace") && len(ts) > 1 && ts[1].is("into")
}

func parseDMLTokens(ts []tok) *DML {
	if len(ts) == 0 {
		return nil
	}
	d := &DML{}
	i := 0
	switch {
	case ts[i].is("insert") || ts[i].is("replace"):
		d.Kind = "INSERT"
		for i < len(ts) && !ts[i].is("into") {
			i++
		}
		i++
		if i >= len(ts) {
			return nil
		}
		d.Table, i = parseTableRef(ts, i)
		if d.Table == "" {
			return nil
		}
		if i < len(ts) && ts[i].is("as") {
			i += 2
		}
		var cols []string
		if i < len(ts) && ts[i].v == "(" {
			k := matchParen(ts, i)
			for _, part := range splitTop(ts[i+1 : k]) {
				if c := colName(part); c != "" {
					cols = append(cols, c)
				}
			}
			i = k + 1
		}
		var vals [][]tok
		if i < len(ts) && ts[i].is("values") && i+1 < len(ts) && ts[i+1].v == "(" {
			k := matchParen(ts, i+1)
			vals = splitTop(ts[i+2 : k])
			i = k + 1
		}
		if len(vals) == 0 && i < len(ts) && ts[i].is("select") {
			k := untilTop(ts, i+1, "from", "where", "on", "returning", ";")
			vals = splitTop(ts[i+1 : k])
		}
		for n, c := range cols {
			v := ValExpr{"expr", "?"}
			if n < len(vals) {
				v = classify(vals[n])
			}
			d.Set = append(d.Set, Assign{Col: c, Val: v})
		}
		if on := untilTop(ts, i, "conflict"); on < len(ts) {
			if set := untilTop(ts, on, "set"); set < len(ts) {
				end := untilTop(ts, set+1, "where", "returning", ";")
				d.Upsert = true
				for _, a := range parseAssigns(ts[set+1 : end]) {
					a.Col = "upsert:" + a.Col
					d.Set = append(d.Set, a)
				}
			}
		}
	case ts[i].is("update"):
		d.Kind = "UPDATE"
		i++
		if i < len(ts) && ts[i].is("or") {
			i += 2
		}
		if i >= len(ts) {
			return nil
		}
		d.Table, i = parseTableRef(ts, i)
		if d.Table == "" {
			return nil
		}
		set := untilTop(ts, i, "set")
		end := untilTop(ts, set+1, "where", "from", "returning", ";")
		if set < len(ts) {
			d.Set = parseAssigns(ts[set+1 : end])
		}
		if w := untilTop(ts, set, "where"); w < len(ts) {
			we := untilTop(ts, w+1, "returning", ";")
			d.WhereAtoms = parseAtoms(ts[w+1 : we])
		}
	case ts[i].is("delete"):
		d.Kind = "DELETE"
		for i < len(ts) && !ts[i].is("from") {
			i++
		}
		i++
		if i >= len(ts) {
			return nil
		}
		d.Table, i = parseTableRef(ts, i)
		if d.Table == "" {
			return nil
		}
		if w := untilTop(ts, i, "where"); w < len(ts) {
			we := untilTop(ts, w+1, "returning", ";")
			d.WhereAtoms = parseAtoms(ts[w+1 : we])
		}
	default:
		return nil
	}
	return d
}

// SQLRefs is what an invariant query talks about.
type SQLRefs struct {
	Tables  []string            // in order of appearance
	Alias   map[string]string   // alias -> table
	Columns map[string][]string // table -> referenced columns
	Root    string              // first FROM table
	Pre     []string            // tables read as pre.<table> (state before the request)
	bare    []string            // columns written without their table, see resolveBare
}

func Refs(sql string) *SQLRefs {
	ts := tokenize(sql)
	r := &SQLRefs{Alias: map[string]string{}, Columns: map[string][]string{}}
	for _, f := range fromTables(ts) {
		if f.schema == "pre" {
			r.Pre = append(r.Pre, f.table)
		}
		if !slices.Contains(r.Tables, f.table) {
			r.Tables = append(r.Tables, f.table)
		}
		if r.Root == "" {
			r.Root = f.table
		}
		r.Alias[f.table] = f.table
		if f.alias != "" {
			r.Alias[f.alias] = f.table
		}
	}
	cs := map[string]map[string]bool{}
	for i := 0; i+2 < len(ts); i++ {
		if ts[i].k == "i" && ts[i+1].v == "." && ts[i+2].k == "i" {
			if t, ok := r.Alias[strings.ToLower(ts[i].v)]; ok {
				if cs[t] == nil {
					cs[t] = map[string]bool{}
				}
				cs[t][strings.ToLower(ts[i+2].v)] = true
			}
		}
	}
	for t, m := range cs {
		for c := range m {
			r.Columns[t] = append(r.Columns[t], c)
		}
		sort.Strings(r.Columns[t])
	}
	for i, t := range ts {
		if t.k != "i" || isSQLKeyword(t.v) || i > 0 && (ts[i-1].v == "." || ts[i-1].is("as")) || i+1 < len(ts) && (ts[i+1].v == "." || ts[i+1].v == "(") {
			continue
		}
		if c := strings.ToLower(t.v); !slices.Contains(r.bare, c) {
			r.bare = append(r.bare, c)
		}
	}
	return r
}

// resolveBare adds the columns written without their table, as in WHERE status = 'paid', to the
// tables of the query that have them.
func (s *Schema) resolveBare(r *SQLRefs) {
	for _, c := range r.bare {
		for _, t := range r.Tables {
			if tb := s.Tables[t]; tb != nil && tb.ByName[c] != nil && !slices.Contains(r.Columns[t], c) {
				r.Columns[t] = append(r.Columns[t], c)
				sort.Strings(r.Columns[t])
			}
		}
	}
	r.bare = nil
}
