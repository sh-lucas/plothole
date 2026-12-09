package plothole

import (
	"encoding/json"
	"go/constant"
	"go/types"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"
)

// inputGen proposes argument values from types: ids that exist in the pre-states, the
// constants of named types, the domain values the entry mentions, both booleans.
type inputGen struct {
	schema       *Schema
	entry        *Entry
	root         string
	explicit     map[string][][]any
	domainVals   map[string]bool // CHECK IN / configured domain values of touched tables
	strs         []string        // per entry: domain values mentioned by the entry's code
	now          string
	clockEnabled bool
	consts       []*types.Const      // module string constants reachable from the entry
	colDomain    map[string][]string // snake_case column name -> CHECK IN / configured values (text columns)
	genNamed     []*types.Named
	sqlDBT       types.Type
	pgxPoolT     types.Type
}

func snake(s string) string {
	var b strings.Builder
	for i, r := range s {
		if r >= 'A' && r <= 'Z' {
			if i > 0 && !(s[i-1] >= 'A' && s[i-1] <= 'Z') {
				b.WriteByte('_')
			}
			b.WriteRune(r + 32)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// alts returns the default value first, then alternatives.
func (ig *inputGen) alts(t types.Type, depth int) []any {
	t = types.Unalias(t)
	if isNamedT(t, "time", "Time") {
		if ig.clockEnabled {
			return []any{map[string]any{"$now": true}}
		}
		return []any{ig.now}
	}
	if depth > 5 {
		return []any{nil}
	}
	if n, ok := t.(*types.Named); ok {
		if b, ok := n.Underlying().(*types.Basic); ok && b.Info()&(types.IsString|types.IsInteger) != 0 {
			if cs := namedConsts(n); len(cs) > 0 {
				var out []any
				for _, c := range cs {
					switch c.Val().Kind() {
					case constant.String:
						out = append(out, constant.StringVal(c.Val()))
					case constant.Int:
						v, _ := constant.Int64Val(c.Val())
						out = append(out, v)
					}
				}
				if len(out) > 0 {
					return out
				}
			}
		}
	}
	switch u := t.Underlying().(type) {
	case *types.Basic:
		switch {
		case u.Info()&types.IsBoolean != 0:
			return []any{false, true}
		case u.Info()&types.IsInteger != 0:
			return []any{1, 2}
		case u.Info()&types.IsFloat != 0:
			return []any{1.0}
		case u.Info()&types.IsString != 0:
			out := []any{"x"}
			for _, s := range ig.strs {
				out = append(out, s)
			}
			return out
		}
	case *types.Pointer:
		inner := ig.alts(u.Elem(), depth+1)
		if _, basic := u.Elem().Underlying().(*types.Basic); basic {
			return []any{nil, inner[0]} // optional scalar: absent is the neutral default
		}
		return append(inner[:1:1], nil)
	case *types.Slice:
		if b, ok := u.Elem().Underlying().(*types.Basic); ok && (b.Kind() == types.Byte || b.Kind() == types.Uint8) {
			return []any{nil}
		}
		e := ig.alts(u.Elem(), depth+1)
		out := []any{[]any{e[0]}, []any{}}
		if b, ok := u.Elem().Underlying().(*types.Basic); ok && b.Info()&types.IsInteger != 0 {
			out = append(out, []any{1, 2})
		}
		return out
	case *types.Struct:
		def := map[string]any{}
		var fieldAlts []struct {
			name string
			vals []any
		}
		for i := 0; i < u.NumFields(); i++ {
			f := u.Field(i)
			a := ig.altsFor(f.Name(), f.Type(), depth+1)
			def[f.Name()] = a[0]
			if len(a) > 1 {
				fieldAlts = append(fieldAlts, struct {
					name string
					vals []any
				}{f.Name(), a[1:]})
			}
		}
		out := []any{def}
		for _, fa := range fieldAlts {
			for _, v := range fa.vals {
				m := map[string]any{}
				for k, x := range def {
					m[k] = x
				}
				m[fa.name] = v
				out = append(out, m)
			}
		}
		return out
	}
	return []any{nil}
}

// altsFor refines alts using parameter/field name, schema FKs/PKs, and domain heuristics.
func (ig *inputGen) altsFor(name string, t types.Type, depth int) []any {
	t = types.Unalias(t)
	if p, ok := t.(*types.Pointer); ok {
		if idA := ig.idAlts(name, p.Elem()); len(idA) > 0 {
			return []any{nil, idA[0]}
		}
		return ig.alts(t, depth)
	}
	if idA := ig.idAlts(name, t); len(idA) > 0 {
		return idA
	}
	if name != "" && isPlainInt(t) && !isIDName(name) {
		if depth == 0 {
			if isUnsignedInt(t) {
				return []any{1, 2, 0, 100}
			}
			return []any{1, 2, 0, -1, 100}
		}
		if isUnsignedInt(t) {
			return []any{0, 1, 100}
		}
		return []any{0, 1, -1, 100} // amounts, counts: boundary values (0 passes "a <= b" style validations)
	}
	if isUUIDLikeType(t) {
		return []any{"00000000-0000-4000-8000-000000000099", "00000000-0000-4000-8000-000000000100"}
	}
	if name != "" {
		if b, ok := t.(*types.Basic); ok && b.Info()&types.IsString != 0 {
			if m := ig.nameMatched(name); len(m) > 0 {
				return m
			} else if d := ig.colDomain[snake(name)]; len(d) > 0 {
				a := make([]any, 0, len(d))
				for _, v := range d {
					a = append(a, v)
				}
				return a
			} else if v, ok := formatValue(name); ok {
				return []any{v, "x"}
			} else if reDateField.MatchString(name) {
				return []any{ig.day(1), ig.day(0)}
			}
		}
	}
	return ig.alts(t, depth)
}

// actions returns the argument lists to try for e (params after ctx), at most limit.
func (ig *inputGen) actions(e *Entry, limit int) [][]json.RawMessage {
	if len(ig.explicit) > 0 {
		if exp, ok := ig.explicit[e.Key]; ok {
			var out [][]json.RawMessage
			for _, combo := range exp {
				var args []json.RawMessage
				for _, v := range combo {
					b, _ := json.Marshal(v)
					args = append(args, b)
				}
				out = append(out, args)
			}
			return out
		}
	}
	if e.HTTP != nil {
		return ig.httpActions(e, limit)
	}
	sig := e.Method.Type().(*types.Signature)
	var params [][]any
	for i := 0; i < sig.Params().Len(); i++ {
		p := sig.Params().At(i)
		pt := p.Type()
		if i == 0 && isContext(pt) {
			continue
		}
		if e.Recv == nil && isPkgFuncDBParam(pt, ig.genNamed, ig.sqlDBT, ig.pgxPoolT) {
			continue
		}
		params = append(params, ig.altsFor(p.Name(), pt, 0))
	}
	total := 1
	for _, p := range params {
		total *= len(p)
	}
	var combos [][]any
	if total <= limit {
		combos = [][]any{{}}
		for _, p := range params {
			var next [][]any
			for _, c := range combos {
				for _, v := range p {
					next = append(next, append(append([]any(nil), c...), v))
				}
			}
			combos = next
		}
	} else {
		def := make([]any, len(params))
		for i, p := range params {
			def[i] = p[0]
		}
		combos = [][]any{def}
		for i, p := range params {
			for _, v := range p[1:] {
				c := append([]any(nil), def...)
				c[i] = v
				combos = append(combos, c)
			}
		}
		if len(combos) > limit {
			combos = combos[:limit]
		}
	}
	var out [][]json.RawMessage
	for _, c := range combos {
		var args []json.RawMessage
		for _, v := range c {
			b, _ := json.Marshal(v)
			args = append(args, b)
		}
		out = append(out, args)
	}
	return out
}

var reDateField = regexp.MustCompile(`^(?i:data|date|dia)|(Data|Date|Dia|Em|At)$`)

func (ig *inputGen) day(offset int) string {
	t, _ := time.Parse(time.RFC3339, ig.now)
	return t.AddDate(0, 0, offset).Format("2006-01-02")
}

// nameMatched returns the values of reachable string constants named <field>Something.
func (ig *inputGen) nameMatched(field string) []any {
	var out []any
	lf := strings.ToLower(field)
	for _, c := range ig.consts {
		if len(c.Name()) > len(field) && strings.HasPrefix(strings.ToLower(c.Name()), lf) {
			out = append(out, constant.StringVal(c.Val()))
		}
	}
	return out
}

func newInputGen(s *Schema, e *Entry, consts []*types.Const, colValues map[string][]string, explicit map[string][][]any, root string) *inputGen {
	ig := &inputGen{
		schema:     s,
		entry:      e,
		root:       root,
		explicit:   explicit,
		domainVals: map[string]bool{},
		now:        time.Now().UTC().Truncate(time.Second).Format(time.RFC3339),
		colDomain:  map[string][]string{},
	}
	for _, c := range consts {
		if e != nil && e.StrConsts[constant.StringVal(c.Val())] {
			ig.consts = append(ig.consts, c)
		}
	}
	touched := map[string]bool{}
	if e != nil {
		for _, t := range e.WriteTableList() {
			touched[t] = true
		}
		for _, t := range e.ReadTableList() {
			touched[t] = true
		}
	}
	scopeTable := func(tname string) bool {
		return len(touched) == 0 || touched[tname]
	}
	if len(colValues) > 0 {
		keys := make([]string, 0, len(colValues))
		for k := range colValues {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			tbl, col, ok := strings.Cut(strings.ToLower(k), ".")
			if !ok || !scopeTable(tbl) {
				continue
			}
			vs := colValues[k]
			if len(vs) > 0 && ig.colDomain[col] == nil {
				ig.colDomain[col] = vs
			}
			for _, d := range vs {
				if _, isNum := strconvNum(d); !isNum {
					ig.domainVals[d] = true
				}
			}
		}
	}
	if s != nil {
		for _, name := range s.Order {
			if !scopeTable(name) {
				continue
			}
			t := s.Tables[name]
			for _, c := range t.Columns {
				if len(c.Domain) > 0 && c.IsTextLike() && ig.colDomain[c.Name] == nil {
					ig.colDomain[c.Name] = c.Domain
				}
				for _, d := range c.Domain {
					if _, isNum := strconvNum(d); !isNum {
						ig.domainVals[d] = true
					}
				}
			}
		}
	}
	if e != nil {
		for sc := range e.StrConsts {
			if ig.domainVals[sc] {
				ig.strs = append(ig.strs, sc)
			}
		}
	}
	sort.Strings(ig.strs)
	if len(ig.strs) > 16 {
		ig.strs = ig.strs[:16]
	}
	return ig
}

func (ig *inputGen) idAlts(name string, t types.Type) []any {
	tab, col, ok := ig.inferIDTable(name, t)
	if !ok {
		return nil
	}
	return []any{
		map[string]any{"$id": tab, "col": col, "i": 0},
		map[string]any{"$id": tab, "col": col, "i": 1},
	}
}

func isIDName(name string) bool {
	if name == "" {
		return false
	}
	low := strings.ToLower(name)
	if low == "id" || low == "uuid" {
		return true
	}
	if strings.HasSuffix(name, "ID") || strings.HasSuffix(name, "Id") || strings.HasSuffix(name, "UUID") {
		return true
	}
	return strings.HasSuffix(low, "_id") || strings.HasSuffix(low, "_uuid")
}

func idStem(name string) string {
	low := strings.ToLower(name)
	if low == "id" || low == "uuid" {
		return ""
	}
	switch {
	case strings.HasSuffix(low, "_uuid"):
		return strings.TrimSuffix(low, "_uuid")
	case strings.HasSuffix(low, "_id"):
		return strings.TrimSuffix(low, "_id")
	case strings.HasSuffix(name, "UUID"):
		return snake(strings.TrimSuffix(name, "UUID"))
	case strings.HasSuffix(name, "ID"):
		return snake(strings.TrimSuffix(name, "ID"))
	case strings.HasSuffix(name, "Id"):
		return snake(strings.TrimSuffix(name, "Id"))
	}
	return ""
}

func isUUIDLikeType(t types.Type) bool {
	n, ok := types.Unalias(t).(*types.Named)
	if !ok || isNamedT(n, "time", "Time") {
		return false
	}
	name := strings.ToLower(n.Obj().Name())
	switch u := n.Underlying().(type) {
	case *types.Array:
		if b, ok := u.Elem().Underlying().(*types.Basic); ok && (b.Kind() == types.Byte || b.Kind() == types.Uint8) && u.Len() == 16 {
			return strings.Contains(name, "uuid")
		}
		return false
	case *types.Basic:
		return u.Info()&types.IsString != 0 && strings.Contains(name, "uuid")
	case *types.Struct:
		// Only match explicit UUID struct types (e.g. pgtype.UUID), never sqlc param structs like GetByUUIDParams.
		return name == "uuid" || name == "nulluuid"
	default:
		return false
	}
}

func isUnsignedInt(t types.Type) bool {
	b, ok := types.Unalias(t).Underlying().(*types.Basic)
	return ok && b.Info()&types.IsUnsigned != 0
}

func hasUnmarshalText(n *types.Named) bool {
	return types.NewMethodSet(types.NewPointer(n)).Lookup(nil, "UnmarshalText") != nil
}

func idValueKind(t types.Type, name string) (isInt, isStr bool) {
	t = types.Unalias(t)
	if n, ok := t.(*types.Named); ok {
		if b, ok := n.Underlying().(*types.Basic); ok && b.Info()&(types.IsString|types.IsInteger) != 0 {
			if len(namedConsts(n)) > 0 {
				return false, false
			}
		}
		if isUUIDLikeType(n) {
			return false, true
		}
		if isIDName(name) && !isNamedT(n, "time", "Time") && hasUnmarshalText(n) {
			return false, true
		}
	}
	if b, ok := t.Underlying().(*types.Basic); ok {
		if b.Info()&types.IsInteger != 0 {
			return true, false
		}
		if b.Info()&types.IsString != 0 {
			return false, true
		}
	}
	return false, false
}

func colMatchesIDKind(c *Column, isInt, isStr bool) bool {
	if c == nil {
		return isInt
	}
	if strings.Contains(c.Type, "INT") {
		return isInt
	}
	return isStr
}

func tableSinglePK(tb *Table) (string, *Column, bool) {
	if tb == nil || tb.View {
		return "", nil, false
	}
	pks := tb.PKCols()
	if len(pks) == 1 {
		return pks[0].Name, pks[0], true
	}
	if len(pks) == 0 {
		return "rowid", nil, true
	}
	return "", nil, false
}

func tableMatchesStem(table, stem string) bool {
	if table == stem || table == stem+"s" || table == stem+"es" {
		return true
	}
	if strings.TrimSuffix(table, "s") == stem {
		return true
	}
	if strings.HasSuffix(stem, "y") && table == strings.TrimSuffix(stem, "y")+"ies" {
		return true
	}
	return false
}

func whereParamCols(sqlText string) map[string]bool {
	ts := tokenize(sqlText)
	out := map[string]bool{}
	inWhere := false
	for i := 0; i < len(ts); i++ {
		if !inWhere {
			if ts[i].is("WHERE") {
				inWhere = true
			}
			continue
		}
		if ts[i].is("GROUP") || ts[i].is("ORDER") || ts[i].is("LIMIT") || ts[i].is("RETURNING") || ts[i].is("FOR") {
			break
		}
		// [alias.]col = param
		if i+2 < len(ts) && ts[i].k == "i" && ts[i+1].k == "o" && ts[i+1].v == "=" && ts[i+2].k == "p" {
			out[strings.ToLower(ts[i].v)] = true
		}
		// param = [alias.]col
		if i+2 < len(ts) && ts[i].k == "p" && ts[i+1].k == "o" && ts[i+1].v == "=" && ts[i+2].k == "i" {
			if i+4 < len(ts) && ts[i+3].v == "." && ts[i+4].k == "i" {
				out[strings.ToLower(ts[i+4].v)] = true
			} else {
				out[strings.ToLower(ts[i+2].v)] = true
			}
		}
	}
	return out
}

func (ig *inputGen) inferIDTable(name string, t types.Type) (string, string, bool) {
	if ig.schema == nil {
		return "", "", false
	}
	isInt, isStr := idValueKind(t, name)
	if !isInt && !isStr {
		return "", "", false
	}
	namedID := isIDName(name)
	uuidType := isUUIDLikeType(t)
	if !namedID && !uuidType {
		return "", "", false
	}

	stem := idStem(name)
	if stem != "" {
		// 1. Direct table name match (singular/plural)
		for _, tname := range ig.schema.Order {
			tb := ig.schema.Tables[tname]
			if !tableMatchesStem(tb.Name, stem) {
				continue
			}
			if pkName, pkCol, ok := tableSinglePK(tb); ok && colMatchesIDKind(pkCol, isInt, isStr) {
				return tb.Name, pkName, true
			}
		}
		// 2. FK column name match (prioritizing tables touched by the entry)
		sn := snake(name)
		var ordered []string
		seen := map[string]bool{}
		if ig.entry != nil {
			for _, q := range ig.entry.Writes {
				if q.DML != nil && !seen[q.DML.Table] {
					seen[q.DML.Table] = true
					ordered = append(ordered, q.DML.Table)
				}
			}
			for _, q := range ig.entry.Reads {
				for _, rt := range q.Reads {
					if !seen[rt] {
						seen[rt] = true
						ordered = append(ordered, rt)
					}
				}
			}
		}
		sort.Strings(ordered)
		for _, tname := range ig.schema.Order {
			if !seen[tname] {
				ordered = append(ordered, tname)
			}
		}
		for _, tname := range ordered {
			tb := ig.schema.Tables[tname]
			if tb == nil {
				continue
			}
			if c := tb.ByName[sn]; c != nil && c.FKTable != "" {
				rt := ig.schema.Tables[c.FKTable]
				if rt != nil && !rt.View {
					rc := rt.ByName[c.FKColumn]
					if colMatchesIDKind(rc, isInt, isStr) {
						return rt.Name, c.FKColumn, true
					}
				}
			}
		}
		// 3. Direct single-PK column name match
		for _, tname := range ig.schema.Order {
			tb := ig.schema.Tables[tname]
			if pkName, pkCol, ok := tableSinglePK(tb); ok && pkName == sn && colMatchesIDKind(pkCol, isInt, isStr) {
				return tb.Name, pkName, true
			}
		}
		if namedID {
			return "", "", false
		}
	}

	// Bare id/uuid (or untitled UUID type): infer from entry reads, writes, and FKs.
	if ig.entry == nil {
		return "", "", false
	}
	cands := map[string]string{} // table -> pkCol
	for _, tname := range ig.schema.Order {
		tb := ig.schema.Tables[tname]
		if pkName, pkCol, ok := tableSinglePK(tb); ok && colMatchesIDKind(pkCol, isInt, isStr) {
			cands[tb.Name] = pkName
		}
	}
	if len(cands) == 0 {
		return "", "", false
	}
	score := map[string]int{}
	for _, q := range ig.entry.Writes {
		if q.DML == nil {
			continue
		}
		wp := whereParamCols(q.SQL)
		wt := ig.schema.Tables[q.DML.Table]
		switch q.DML.Kind {
		case "UPDATE", "DELETE":
			if wt != nil {
				if pkName, ok := cands[wt.Name]; ok {
					if wp[pkName] {
						score[wt.Name] += 10
					} else {
						score[wt.Name] += 2
					}
				}
				for colName := range wp {
					if fc := wt.ByName[colName]; fc != nil && fc.FKTable != "" {
						if _, ok := cands[fc.FKTable]; ok {
							score[fc.FKTable] += 6
						}
					}
				}
			}
		case "INSERT":
			if wt != nil {
				for _, fc := range wt.Columns {
					if fc.FKTable != "" {
						if _, ok := cands[fc.FKTable]; ok {
							score[fc.FKTable] += 6
						}
					}
				}
			}
		}
	}
	for _, q := range ig.entry.Reads {
		wp := whereParamCols(q.SQL)
		for _, rtName := range q.Reads {
			if pkName, ok := cands[rtName]; ok {
				if wp[pkName] {
					score[rtName] += 8
				} else {
					score[rtName] += 3
				}
			}
		}
	}
	bestTable := ""
	bestScore := 0
	for _, tname := range ig.schema.Order {
		sc := score[tname]
		if sc <= 0 {
			continue
		}
		if sc > bestScore || (sc == bestScore && tname == ig.root) {
			bestTable = tname
			bestScore = sc
		}
	}
	if bestTable == "" {
		return "", "", false
	}
	return bestTable, cands[bestTable], true
}

func strconvNum(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	var f float64
	if err := json.Unmarshal([]byte(s), &f); err != nil {
		return 0, false
	}
	return f, true
}

// formatValues are syntactically valid examples for fields whose name says they hold a common
// validated format; validators reject "x", which hides everything behind them.
var formatValues = []struct {
	re  *regexp.Regexp
	val string
}{
	{regexp.MustCompile(`(?i)cnpj`), "11222333000181"},
	{regexp.MustCompile(`(?i)(cpf|documento|^doc)`), "52998224725"},
	{regexp.MustCompile(`(?i)e-?mail`), "cliente@example.com"},
	{regexp.MustCompile(`(?i)cep|zip|postal`), "01001000"},
	{regexp.MustCompile(`(?i)(celular|telefone|phone|fone|whats)`), "11987654321"},
	{regexp.MustCompile(`(?i)^(nome|name)`), "Fulano de Tal"},
	{regexp.MustCompile(`(?i)^uf$|estado$`), "SP"},
	{regexp.MustCompile(`(?i)^(numero|number)$`), "100"},
}

func formatValue(field string) (string, bool) {
	for _, f := range formatValues {
		if f.re.MatchString(field) {
			return f.val, true
		}
	}
	return "", false
}

func isPlainInt(t types.Type) bool {
	if _, named := types.Unalias(t).(*types.Named); named {
		return false
	}
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&types.IsInteger != 0
}

func jsonFieldName(st *types.Struct, i int) (string, bool) {
	f := st.Field(i)
	if !f.Exported() {
		return "", false
	}
	if jv, ok := reflect.StructTag(st.Tag(i)).Lookup("json"); ok {
		name, _, _ := strings.Cut(jv, ",")
		if name == "-" {
			return "", false
		}
		if name != "" {
			return name, true
		}
	}
	return f.Name(), true
}

// inferHTTPPathParam resolves a path parameter like {id} or {local_subject} to live column
// values ($id placeholders) from tables touched by the HTTP handler.
func (ig *inputGen) inferHTTPPathParam(param string) []any {
	sn := snake(param)
	if ig.schema != nil && ig.entry != nil {
		// For generic ID params ({id}, {order_id}, {uuid}), use ID-table scoring first so
		// /orders/{id} resolves to orders.id rather than an alphabetically earlier audit table.
		if isIDName(param) {
			if tab, col, ok := ig.inferIDTable(param, types.Typ[types.String]); ok {
				return []any{
					map[string]any{"$id": tab, "col": col, "i": 0},
					map[string]any{"$id": tab, "col": col, "i": 1},
				}
			}
			if tab, col, ok := ig.inferIDTable(param, types.Typ[types.Int64]); ok {
				return []any{
					map[string]any{"$id": tab, "col": col, "i": 0},
					map[string]any{"$id": tab, "col": col, "i": 1},
				}
			}
		}
		// Direct column name match in tables read or written by this handler (e.g. local_subject).
		seen := map[string]bool{}
		var tables []string
		for _, t := range append(ig.entry.WriteTableList(), ig.entry.ReadTableList()...) {
			if !seen[t] {
				seen[t] = true
				tables = append(tables, t)
			}
		}
		sort.Strings(tables)
		for _, tname := range tables {
			tb := ig.schema.Tables[tname]
			if tb == nil || tb.View {
				continue
			}
			if c := tb.ByName[sn]; c != nil {
				return []any{
					map[string]any{"$id": tb.Name, "col": c.Name, "i": 0},
					map[string]any{"$id": tb.Name, "col": c.Name, "i": 1},
				}
			}
		}
	}
	return ig.altsFor(param, types.Typ[types.String], 0)
}

func (ig *inputGen) jsonBodyAlts(t types.Type, depth int) []any {
	if t == nil {
		return []any{nil}
	}
	st, ok := types.Unalias(t).Underlying().(*types.Struct)
	if !ok {
		return ig.alts(t, depth)
	}
	def := map[string]any{}
	type fa struct {
		key  string
		vals []any
	}
	var fieldAlts []fa
	for i := 0; i < st.NumFields(); i++ {
		key, keep := jsonFieldName(st, i)
		if !keep {
			continue
		}
		f := st.Field(i)
		ft := types.Unalias(f.Type())
		var a []any
		// For pointer-to-scalar in JSON PATCH/PUT bodies (e.g. Email *string), prefer non-nil first so
		// the default body actually supplies a value instead of sending all-nil (400 invalid_request).
		if p, isPtr := ft.(*types.Pointer); isPtr {
			inner := ig.altsFor(f.Name(), p.Elem(), depth+1)
			a = append([]any{inner[0]}, nil)
			if len(inner) > 1 {
				a = append(a, inner[1:]...)
			}
		} else {
			a = ig.altsFor(f.Name(), ft, depth+1)
		}
		if len(a) == 0 {
			continue
		}
		def[key] = a[0]
		if len(a) > 1 {
			fieldAlts = append(fieldAlts, fa{key: key, vals: a[1:]})
		}
	}
	out := []any{def}
	for _, x := range fieldAlts {
		for _, v := range x.vals {
			m := map[string]any{}
			for k, val := range def {
				m[k] = val
			}
			m[x.key] = v
			out = append(out, m)
		}
	}
	return out
}

// httpActions returns 3-element JSON tuples [pathMap, queryMap, bodyObj] for a net/http handler.
func (ig *inputGen) httpActions(e *Entry, limit int) [][]json.RawMessage {
	meta := e.HTTP
	// Build pathMap alternatives.
	pathMaps := []any{map[string]any{}}
	if len(meta.PathParams) > 0 {
		def := map[string]any{}
		type pa struct {
			name string
			vals []any
		}
		var alts []pa
		for _, p := range meta.PathParams {
			vs := ig.inferHTTPPathParam(p)
			def[p] = vs[0]
			if len(vs) > 1 {
				alts = append(alts, pa{name: p, vals: vs[1:]})
			}
		}
		pathMaps = []any{def}
		for _, a := range alts {
			for _, v := range a.vals {
				m := map[string]any{}
				for k, val := range def {
					m[k] = val
				}
				m[a.name] = v
				pathMaps = append(pathMaps, m)
			}
		}
	}
	// Build queryMap alternatives.
	queryMaps := []any{map[string]any{}}
	if len(meta.QueryParams) > 0 {
		def := map[string]any{}
		for _, q := range meta.QueryParams {
			vs := ig.altsFor(q, types.Typ[types.String], 0)
			if len(vs) > 0 {
				def[q] = vs[0]
			}
		}
		queryMaps = []any{def, map[string]any{}}
	}
	// Build body alternatives.
	bodies := []any{nil}
	if meta.BodyType != nil {
		bodies = ig.jsonBodyAlts(meta.BodyType, 1)
	}
	params := [][]any{pathMaps, queryMaps, bodies}
	total := len(pathMaps) * len(queryMaps) * len(bodies)
	var combos [][]any
	if total <= limit {
		combos = [][]any{{}}
		for _, p := range params {
			var next [][]any
			for _, c := range combos {
				for _, v := range p {
					next = append(next, append(append([]any(nil), c...), v))
				}
			}
			combos = next
		}
	} else {
		def := []any{pathMaps[0], queryMaps[0], bodies[0]}
		combos = [][]any{def}
		for i, p := range params {
			for _, v := range p[1:] {
				c := append([]any(nil), def...)
				c[i] = v
				combos = append(combos, c)
			}
		}
		if len(combos) > limit {
			combos = combos[:limit]
		}
	}
	var out [][]json.RawMessage
	for _, c := range combos {
		var args []json.RawMessage
		for _, v := range c {
			b, _ := json.Marshal(v)
			args = append(args, b)
		}
		out = append(out, args)
	}
	return out
}
