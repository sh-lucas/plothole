package plothole

import (
	"fmt"
	"go/constant"
	"go/types"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// argShape describes one argument (or a part of it) well enough to build a plausible value and to
// change it one step at a time. Unlike the static alternatives in inputs.go, which are fixed
// lists, a shape is walked together with a concrete value, so any value can be varied: a
// generated one, one written in the config, or one the search has already improved.
type argShape struct {
	kind     string // id, enum, bool, int, num (numeric kept as text), string, time, slice, struct, opaque
	name     string
	optional bool   // a pointer: may be absent
	wrap     string // nullable wrapper ({String, Valid}): the field that holds the value
	fields   []*argShape
	elem     *argShape
	vals     []any     // enum: the closed set of values
	like     []any     // open values the code or schema suggests, best first
	blank    bool      // the code asks whether it is empty
	live     []liveCol // columns of the entrypoint's tables a value can be read from
	hint     colHint   // bounds from CHECK constraints and validate tags
	tab, col string    // id: the column it points at
	targets  []liveCol // id: other tables it may point at
	minItems int
	unsigned bool
	top      float64 // the largest value of a narrow integer type, 0 for the wide ones
}

type liveCol struct {
	tab, col string
	exact    bool // the column has the argument's name
}

var reNullable = regexp.MustCompile(`^(String|Int64|Int32|Int16|Int|Float64|Bool|Time|V|Bytes|UUID|Decimal|Date)$`)

// shape builds the argShape of a parameter or field. json selects JSON names for struct fields
// (HTTP bodies) instead of Go names.
func (ig *inputGen) shape(field *types.Var, name, tag string, t types.Type, json bool, depth int) *argShape {
	t = types.Unalias(t)
	sh := &argShape{kind: "opaque", name: name}
	if depth > 6 {
		return sh
	}
	if p, ok := t.Underlying().(*types.Pointer); ok {
		sh = ig.shape(field, name, tag, p.Elem(), json, depth+1)
		sh.optional = true
		return sh
	}
	if isNamedT(t, "time", "Time") {
		sh.kind = "time"
		return sh
	}
	if tab, col, ok := ig.inferIDTable(name, t); ok {
		sh.kind, sh.tab, sh.col = "id", tab, col
		sh.targets = ig.idTargets(name, t, tab)
		return sh
	}
	if isUUIDLikeType(t) {
		sh.kind = "string"
		sh.like = []any{"00000000-0000-4000-8000-000000000099", "00000000-0000-4000-8000-000000000100"}
		sh.live = ig.liveCols(name, false)
		return sh
	}
	n, named := t.(*types.Named)
	if named {
		if b, ok := n.Underlying().(*types.Basic); ok && b.Info()&(types.IsString|types.IsInteger) != 0 {
			for _, c := range namedConsts(n) {
				switch c.Val().Kind() {
				case constant.String:
					sh.vals = append(sh.vals, constant.StringVal(c.Val()))
				case constant.Int:
					v, _ := constant.Int64Val(c.Val())
					sh.vals = append(sh.vals, v)
				}
			}
			if len(sh.vals) > 0 {
				sh.kind = "enum"
				return sh
			}
		} else if !ok && hasUnmarshalText(n) {
			low := strings.ToLower(n.Obj().Name())
			sh.kind = "string"
			if strings.Contains(low, "decimal") || strings.Contains(low, "money") || strings.Contains(low, "numeric") {
				sh.kind = "num"
			}
		}
	}
	switch u := t.Underlying().(type) {
	case *types.Basic:
		switch {
		case u.Info()&types.IsBoolean != 0:
			sh.kind = "bool"
		case u.Info()&(types.IsInteger|types.IsFloat) != 0:
			sh.kind = "int"
			sh.unsigned = u.Info()&types.IsUnsigned != 0
			switch u.Kind() {
			case types.Int8:
				sh.top = math.MaxInt8
			case types.Uint8:
				sh.top = math.MaxUint8
			case types.Int16:
				sh.top = math.MaxInt16
			case types.Uint16:
				sh.top = math.MaxUint16
			}
		case u.Info()&types.IsString != 0:
			sh.kind = "string"
		}
	case *types.Slice:
		if b, ok := u.Elem().Underlying().(*types.Basic); ok && (b.Kind() == types.Byte || b.Kind() == types.Uint8) {
			return sh
		}
		sh.kind = "slice"
		one := pluralIDStem(name)
		if one == "" {
			one = strings.TrimSuffix(name, "s")
		}
		own, dive, _ := strings.Cut(tag, "dive")
		sh.elem = ig.shape(nil, one, strings.Trim(dive, ","), u.Elem(), json, depth+1)
		sh.applyTag(strings.Trim(own, ","))
		return sh
	case *types.Struct:
		if sh.kind != "opaque" {
			break
		}
		if u.NumFields() == 2 && u.Field(1).Name() == "Valid" && reNullable.MatchString(u.Field(0).Name()) && !json {
			sh = ig.shape(field, name, tag, u.Field(0).Type(), json, depth+1)
			sh.optional, sh.wrap = true, u.Field(0).Name()
			return sh
		}
		sh.kind = "struct"
		for i := 0; i < u.NumFields(); i++ {
			f := u.Field(i)
			key := f.Name()
			if json {
				var keep bool
				if key, keep = jsonFieldName(u, i); !keep {
					continue
				}
			}
			ft := reflect.StructTag(u.Tag(i)).Get("validate")
			fname := f.Name()
			if named && (strings.EqualFold(fname, "id") || strings.EqualFold(fname, "uuid")) {
				// User.ID is a users row, whatever the entrypoint itself is about
				if _, _, ok := ig.inferIDTable(n.Obj().Name()+"ID", f.Type()); ok {
					fname = n.Obj().Name() + "ID"
				}
			}
			fs := ig.shape(f, fname, ft, f.Type(), json, depth+1)
			fs.name = key
			sh.fields = append(sh.fields, fs)
		}
		return sh
	}
	if sh.kind == "string" || sh.kind == "int" || sh.kind == "num" {
		ig.describeScalar(sh, field, name)
	}
	sh.applyTag(tag)
	return sh
}

// describeScalar fills what the schema and the code say about a plain value from its name.
func (ig *inputGen) describeScalar(sh *argShape, field *types.Var, name string) {
	sh.hint = ig.colHints[snake(name)]
	sh.live = ig.liveCols(name, sh.kind != "string")
	if sh.kind != "string" || len(sh.like) > 0 {
		return
	}
	// A column with the argument's name lends its closed set of values, unless the code compares
	// this very field with something else: then the column is another one that shares the name.
	declared := ig.declaredStringAlts(name)
	foreign := field != nil && slices.ContainsFunc(ig.fieldConsts[field], func(c string) bool { return c != "" && !slices.Contains(declared, any(c)) })
	if len(declared) > 0 && !foreign {
		sh.kind, sh.vals = "enum", declared
		return
	}
	add := func(v any) {
		for _, x := range sh.like {
			if x == v {
				return
			}
		}
		sh.like = append(sh.like, v)
	}
	if field != nil {
		for _, c := range ig.fieldConsts[field] {
			add(c)
		}
		sh.blank = ig.fieldBlank[field]
	}
	for _, v := range declared {
		add(v)
	}
	if v, alt, ok := formatValue(name); ok {
		add(sh.hint.text(v, 1))
		if alt != "" {
			add(alt)
		}
	}
	if reDateField.MatchString(name) {
		add(ig.day(1))
		add(ig.day(0))
	}
	if reHourField.MatchString(name) {
		add("10:00")
	}
	for _, s := range ig.strs {
		add(s)
	}
	add(sh.hint.text("abc", 1))
}

var reHourField = regexp.MustCompile(`(?i)(^|_)(hora|horario|hour|time)|(Hora|Horario|Hour|Time)$`)

// liveCols lists the columns of the entrypoint's tables an argument can copy: the ones with its
// name, then (for numbers) the other amounts the entrypoint reads.
func (ig *inputGen) liveCols(name string, numeric bool) []liveCol {
	if ig.schema == nil || ig.entry == nil || isIDName(name) {
		return nil
	}
	sn := snake(name)
	var exact, other []liveCol
	seen := map[string]bool{}
	for _, tn := range append(ig.entry.ReadTableList(), ig.entry.WriteTableList()...) {
		t := ig.schema.Tables[tn]
		if t == nil || t.View || seen[tn] {
			continue
		}
		seen[tn] = true
		for _, c := range t.Columns {
			// a number that is a key has a name that says so; a text (code, slug) often does not
			if numeric && (c.PK || c.FKTable != "") || len(c.Domain) > 0 || c.IsNumeric() != numeric {
				continue
			}
			if c.Name == sn {
				exact = append(exact, liveCol{tn, c.Name, true})
			} else if numeric && !reTimeCol.MatchString(c.Name) && !isIDName(c.Name) {
				other = append(other, liveCol{tn, c.Name, false})
			}
		}
	}
	out := append(exact, other...)
	if len(out) > 3 {
		out = out[:3]
	}
	return out
}

// idTargets lists the other rows an id may mean: the ones the entrypoint's tables reference. A
// column whose name shares a word with the argument's (actorID, actor_user_id) comes first.
func (ig *inputGen) idTargets(name string, t types.Type, chosen string) []liveCol {
	if ig.schema == nil || ig.entry == nil {
		return nil
	}
	isInt, isStr := idValueKind(t, name)
	stem := idStem(name)
	var near, far []liveCol
	seen := map[string]bool{chosen: true}
	for _, near1 := range []bool{true, false} {
		for _, tn := range append(ig.entry.WriteTableList(), ig.entry.ReadTableList()...) {
			tb := ig.schema.Tables[tn]
			if tb == nil || tb.View {
				continue
			}
			for _, fk := range tb.FKs {
				rt := ig.schema.Tables[fk.RefTable]
				pk, pkc, ok := tableSinglePK(rt)
				if !ok || seen[rt.Name] || !colMatchesIDKind(pkc, isInt, isStr) {
					continue
				}
				like := false
				for _, c := range fk.Cols {
					like = like || stem != "" && strings.Contains(c, stem)
				}
				if like == near1 {
					seen[rt.Name] = true
					if like {
						near = append(near, liveCol{rt.Name, pk, true})
					} else {
						far = append(far, liveCol{rt.Name, pk, false})
					}
				}
			}
		}
	}
	out := append(near, far...)
	if len(out) > 5 {
		out = out[:5]
	}
	return out
}

// applyTag narrows sh by a validate:"..." tag, the rules a router checks before the call.
func (sh *argShape) applyTag(tag string) {
	if tag == "" {
		return
	}
	textual := sh.kind == "string"
	for _, rule := range strings.Split(tag, ",") {
		key, arg, _ := strings.Cut(strings.TrimSpace(rule), "=")
		num, numErr := strconv.ParseFloat(arg, 64)
		switch key {
		case "oneof":
			if strings.TrimSpace(arg) == "" {
				continue
			}
			sh.kind, sh.vals = "enum", nil
			for _, v := range strings.Fields(arg) {
				v = strings.Trim(v, "'")
				if n, err := strconv.ParseInt(v, 10, 64); err == nil && !textual {
					sh.vals = append(sh.vals, n)
				} else {
					sh.vals = append(sh.vals, v)
				}
			}
			return
		case "min", "gte", "gt", "max", "lte", "lt", "len":
			if numErr != nil {
				continue
			}
			if key == "gt" {
				num++
			} else if key == "lt" {
				num--
			}
			lower := key == "min" || key == "gte" || key == "gt" || key == "len"
			upper := key == "max" || key == "lte" || key == "lt" || key == "len"
			switch {
			case sh.kind == "slice":
				if lower {
					sh.minItems = int(num)
				}
			case textual:
				if lower {
					sh.hint.MinLen = int(num)
				}
				if upper {
					sh.hint.MaxLen = int(num)
				}
			default:
				if v := num; lower {
					sh.hint.Min = &v
				}
				if v := num; upper {
					sh.hint.Max = &v
				}
			}
		case "email":
			sh.like = append([]any{"cliente@example.com"}, sh.like...)
		case "uuid", "uuid4", "uuid_rfc4122", "uuid4_rfc4122":
			sh.like = append([]any{"00000000-0000-4000-8000-000000000099"}, sh.like...)
		case "e164":
			sh.like = append([]any{"+5511987654321"}, sh.like...)
		case "url", "uri", "http_url":
			sh.like = append([]any{"https://example.com/a"}, sh.like...)
		case "numeric", "number":
			sh.like = append([]any{"123"}, sh.like...)
		case "datetime":
			ref := time.Now().UTC().Add(24 * time.Hour)
			sh.like = []any{ref.Format(arg), ref.Add(24 * time.Hour).Format(arg), ref.Add(-48 * time.Hour).Format(arg)}
			return
		}
	}
	if textual {
		for i, v := range sh.like {
			if s, ok := v.(string); ok {
				sh.like[i] = sh.hint.text(s, 1)
			}
		}
	}
}

// good returns a plausible value; n tells apart the elements of a list. Times grow within one
// value, so a start comes before its end.
func (sh *argShape) good(ig *inputGen, n int, clock *int) any {
	var v any
	switch sh.kind {
	case "id":
		return sh.wrapped(map[string]any{"$id": sh.tab, "col": sh.col, "i": n})
	case "enum":
		v = sh.vals[0]
	case "bool":
		v = false
	case "int":
		v = jsonNum(sh.hint.num(1))
	case "num":
		v = formatNum(sh.hint.num(1))
	case "string":
		v = sh.hint.text("abc", n+1)
		if len(sh.like) > 0 {
			v = sh.like[0]
		}
	case "time":
		*clock++
		v = ig.at(time.Duration(*clock) * time.Hour)
	case "slice":
		out := []any{}
		for i := 0; i < max(1, sh.minItems); i++ {
			out = append(out, sh.elem.good(ig, n+i, clock))
		}
		v = out
	case "struct":
		m := map[string]any{}
		for _, f := range sh.fields {
			m[f.name] = f.good(ig, n, clock)
		}
		v = m
	default:
		return nil
	}
	return sh.wrapped(v)
}

func (sh *argShape) wrapped(v any) any {
	if sh.wrap == "" {
		return v
	}
	return map[string]any{sh.wrap: v, "Valid": v != nil}
}

// at is the search's "now" moved by d.
func (ig *inputGen) at(d time.Duration) any {
	if ig.clockEnabled {
		return map[string]any{"$now": true, "add": int64(d / time.Second)}
	}
	t, _ := time.Parse(time.RFC3339, ig.now)
	return t.Add(d).Format(time.RFC3339)
}

func jsonNum(v float64) any {
	if v == float64(int64(v)) {
		return int64(v)
	}
	return v
}

// variant is one changed value. risky ones probe a boundary (blank, zero, huge); the others are
// also plausible and are used to repair a value the code refuses.
type variant struct {
	v     any
	what  string
	risky bool
}

// steps returns the values one step away from cur.
func (sh *argShape) steps(ig *inputGen, cur any, words []string) []variant {
	var out []variant
	if sh.wrap != "" {
		if m, ok := cur.(map[string]any); ok {
			cur = m[sh.wrap]
			if m["Valid"] == false {
				cur = nil
			}
		}
	}
	add := func(risky bool, v any, format string, args ...any) {
		if sameJSON(v, cur) {
			return
		}
		out = append(out, variant{sh.wrapped(v), fmt.Sprintf(format, args...), risky})
	}
	if cur == nil {
		clock := 0
		if v := sh.good(ig, 0, &clock); v != nil {
			return []variant{{v, " present", false}}
		}
		return nil
	}
	if ref, ok := cur.(map[string]any); ok && ref["$id"] != nil {
		if !sh.optional && sh.wrap == "" { // Go code often says "none" with a zero id, and that is another path
			if t := ig.schema.Tables[sh.tab]; t != nil && t.ByName[sh.col] != nil && t.ByName[sh.col].IsNumeric() {
				add(false, jsonNum(0), "=0")
			}
		}
		for _, i := range []int{0, 1, -1} {
			m := map[string]any{"$id": ref["$id"], "col": ref["col"], "i": i}
			add(false, m, " = %v", refText(m))
		}
		for _, l := range sh.targets {
			m := map[string]any{"$id": l.tab, "col": l.col, "i": 0}
			add(false, m, " = %v", refText(m))
		}
	} else {
		switch sh.kind {
		case "enum":
			for _, v := range sh.vals {
				add(false, v, "=%v", v)
			}
		case "bool":
			add(false, cur != true, "=%v", cur != true)
		case "int", "num":
			num := func(v float64) any {
				if sh.kind == "num" {
					return formatNum(v)
				}
				return jsonNum(v)
			}
			for _, v := range []float64{1, 2, 10, 100} {
				add(false, num(sh.hint.num(v)), "=%s", formatNum(sh.hint.num(v)))
			}
			for _, l := range sh.live {
				add(!l.exact, map[string]any{"$id": l.tab, "col": l.col, "i": -1}, " = the stored %s.%s", l.tab, l.col)
				if sh.kind == "int" {
					add(true, map[string]any{"$id": l.tab, "col": l.col, "i": -1, "add": 1}, " = the stored %s.%s + 1", l.tab, l.col)
				}
			}
			add(true, num(0), "=0")
			if !sh.unsigned {
				add(true, num(-1), "=-1")
			}
			if sh.hint.Max != nil {
				add(true, num(*sh.hint.Max), "=%s", formatNum(*sh.hint.Max))
			}
			if sh.top > 0 {
				add(true, num(sh.top), "=%s", formatNum(sh.top))
			} else {
				add(true, num(1_000_000_000), " huge")
			}
		case "string":
			for _, w := range words { // the error shows how it should look
				if strings.Contains(w, "/") {
					add(false, w, "=%q", w)
				}
			}
			for _, v := range sh.like {
				add(false, v, "=%q", v)
			}
			if v, ok := cur.(string); ok && v != "" {
				add(false, another(v), "=%q", another(v)) // storing what is already there changes nothing
			}
			for _, w := range words {
				if !strings.Contains(w, "/") {
					add(false, w, "=%q", w)
				}
			}
			for _, l := range sh.live {
				add(false, map[string]any{"$id": l.tab, "col": l.col, "i": 0}, " = the stored %s.%s", l.tab, l.col)
			}
			add(false, "123", "=%q", "123")
			add(!sh.blank, "", " empty")
			add(true, "   ", " blank")
		case "time":
			for _, h := range []int{0, 1, 2, 24, 48, -24, -48} {
				add(h < 0, ig.at(time.Duration(h)*time.Hour), " %+dh from now", h)
			}
		case "slice":
			if s, ok := cur.([]any); ok {
				clock := len(s)
				next := sh.elem.good(ig, len(s), &clock)
				add(false, append(append([]any{}, s...), next), " with %d items", len(s)+1)
				if flipped := sh.elem.flip(next); flipped != nil {
					add(false, append(append([]any{}, s...), flipped), " with %d different items", len(s)+1)
				}
				one := next
				if len(s) > 0 {
					one = s[0]
				}
				for _, e := range sh.elem.oneOfEach(one, ig.textSets) {
					add(false, e.list, " with one item per %s", e.what)
				}
				if len(s) == 0 {
					second := sh.elem.good(ig, 1, &clock)
					if flipped := sh.elem.flip(second); flipped != nil {
						second = flipped
					}
					add(false, []any{next, second}, " with 2 different items")
				}
				if len(s) > 0 {
					add(true, append(append([]any{}, s...), deepCopyJSON(s[len(s)-1])), " with a repeated item")
					add(true, []any{}, " empty")
				}
			}
		}
	}
	if sh.optional {
		out = append(out, variant{sh.wrappedNil(), " absent", false})
	}
	return out
}

type eachList struct {
	list []any
	what string
}

// oneOfEach returns lists that hold a copy of item for every value the code knows for it, or for
// one of its fields: a photo of each kind, a price for each currency. The code may ask for some of
// the kinds only, and then it keeps those in a list of its own, one of sets.
func (sh *argShape) oneOfEach(item any, sets [][]string) (all []eachList) {
	m, _ := item.(map[string]any)
	try := func(f *argShape, what string, with func(v any) any) {
		known := f.like
		if f.kind == "enum" {
			known = f.vals
		} else if f.kind != "string" {
			return
		}
		has := map[any]bool{}
		for _, v := range known {
			if s, ok := v.(string); ok {
				has[s] = true
			}
		}
		groups := [][]any{}
		for _, set := range sets {
			var g []any
			for _, v := range set {
				if has[v] {
					g = append(g, v)
				}
			}
			if len(g) == len(set) && len(set) < len(known) {
				groups = append(groups, g)
			}
		}
		for i, g := range append(groups, known) {
			if len(g) < 2 {
				continue
			}
			var out []any
			for _, v := range g {
				out = append(out, with(f.wrapped(v)))
			}
			l := eachList{out, what}
			if i < len(groups) {
				l.what = fmt.Sprintf("%s of the %d that start with %v", what, len(g), g[0])
			}
			all = append(all, l)
		}
	}
	try(sh, "value", func(v any) any { return v })
	if sh.kind == "struct" && m != nil {
		for _, f := range sh.fields {
			try(f, f.name, func(v any) any {
				e := deepCopyJSON(m).(map[string]any)
				e[f.name] = v
				return e
			})
		}
	}
	return all
}

// names reports whether the text mentions a value that sh, or a field of it, may take.
func (sh *argShape) names(low string) bool {
	for _, v := range append(sh.like[:len(sh.like):len(sh.like)], sh.vals...) {
		if s, ok := v.(string); ok && len(s) > 4 && strings.Contains(low, strings.ToLower(s)) {
			return true
		}
	}
	return sh.elem != nil && sh.elem.names(low) || slices.ContainsFunc(sh.fields, func(f *argShape) bool { return f.names(low) })
}

func (sh *argShape) wrappedNil() any {
	if sh.wrap == "" {
		return nil
	}
	return map[string]any{sh.wrap: nil, "Valid": false}
}

// flip changes every enum of v to its second value (debit to credit), nil when it has none.
func (sh *argShape) flip(v any) any {
	switch sh.kind {
	case "enum":
		if len(sh.vals) > 1 {
			return sh.wrapped(sh.vals[1])
		}
	case "struct":
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		var out map[string]any
		for _, f := range sh.fields {
			if f.kind != "enum" {
				continue
			}
			if nv := f.flip(m[f.name]); nv != nil {
				if out == nil {
					out = deepCopyJSON(m).(map[string]any)
				}
				out[f.name] = nv
			}
		}
		if out != nil {
			return out
		}
	}
	return nil
}

func refText(m map[string]any) string {
	s := fmt.Sprintf("%v.%v", m["$id"], m["col"])
	switch fmt.Sprint(m["i"]) {
	case "0", "<nil>":
		return "the first " + s
	case "-1":
		return "the last " + s
	case "1":
		return "the second " + s
	}
	return fmt.Sprintf("%s #%v", s, m["i"])
}

// another returns a different text of the same form: another mailbox, the next number.
func another(v string) string {
	last := len(v) - 1
	switch at := strings.IndexByte(v, '@'); {
	case at > 0:
		return v[:at] + "2" + v[at:]
	case v[last] == '9':
		return v[:last] + "8"
	case v[last] >= '0' && v[last] < '9':
		return v[:last] + string(v[last]+1)
	}
	return v + " 2"
}
