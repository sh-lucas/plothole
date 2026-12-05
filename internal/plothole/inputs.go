package plothole

import (
	"encoding/json"
	"go/constant"
	"go/types"
	"regexp"
	"sort"
	"strings"
	"time"
)

// inputGen proposes argument values from types: ids that exist in the pre-states, the
// constants of named types, the domain values the entry mentions, both booleans.
type inputGen struct {
	domainVals map[string]bool // every CHECK IN value of the schema
	strs       []string        // per entry: domain values mentioned by the entry's code
	now        string
	consts     []*types.Const      // module string constants reachable from the entry
	colDomain  map[string][]string // snake_case column name -> CHECK IN values (text columns)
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
			a := ig.alts(f.Type(), depth+1)
			if isPlainInt(f.Type()) && !reIDField.MatchString(f.Name()) {
				a = []any{0, 1, 100} // amounts, counts: 0 passes "a <= b" style validations
			}
			if b, ok := f.Type().(*types.Basic); ok && b.Info()&types.IsString != 0 {
				if m := ig.nameMatched(f.Name()); len(m) > 0 {
					a = m
				} else if d := ig.colDomain[snake(f.Name())]; len(d) > 0 {
					a = nil
					for _, v := range d {
						a = append(a, v)
					}
				} else if v, ok := formatValue(f.Name()); ok {
					a = []any{v, "x"}
				} else if reDateField.MatchString(f.Name()) {
					a = []any{ig.day(1), ig.day(0)}
				}
			}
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

// actions returns the argument lists to try for e (params after ctx), at most limit.
func (ig *inputGen) actions(e *Entry, limit int) [][]json.RawMessage {
	sig := e.Method.Type().(*types.Signature)
	var params [][]any
	for i := 0; i < sig.Params().Len(); i++ {
		pt := sig.Params().At(i).Type()
		if i == 0 && isContext(pt) {
			continue
		}
		params = append(params, ig.alts(pt, 0))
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

func newInputGen(s *Schema, e *Entry, consts []*types.Const) *inputGen {
	ig := &inputGen{domainVals: map[string]bool{}, now: time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)}
	for _, c := range consts {
		if e.StrConsts[constant.StringVal(c.Val())] {
			ig.consts = append(ig.consts, c)
		}
	}
	ig.colDomain = map[string][]string{}
	for _, name := range s.Order {
		t := s.Tables[name]
		for _, c := range t.Columns {
			if len(c.Domain) > 0 && strings.Contains(c.Type, "TEXT") && ig.colDomain[c.Name] == nil {
				ig.colDomain[c.Name] = c.Domain
			}
			for _, d := range c.Domain {
				if _, isNum := strconvNum(d); !isNum {
					ig.domainVals[d] = true
				}
			}
		}
	}
	for sc := range e.StrConsts {
		if ig.domainVals[sc] {
			ig.strs = append(ig.strs, sc)
		}
	}
	sort.Strings(ig.strs)
	if len(ig.strs) > 16 {
		ig.strs = ig.strs[:16]
	}
	return ig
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

var reIDField = regexp.MustCompile(`(ID|Id|_id)$`)

func isPlainInt(t types.Type) bool {
	if _, named := types.Unalias(t).(*types.Named); named {
		return false
	}
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&types.IsInteger != 0
}
