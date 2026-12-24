package plothole

import (
	"math"
	"regexp"
	"regexp/syntax"
	"strconv"
	"strings"
)

// colHint is what a column's CHECK constraints say about one of its values, read well enough to
// propose good and boundary values. It is never used to judge one: the database does that.
type colHint struct {
	Min, Max       *float64 // inclusive
	MinLen, MaxLen int      // 0 = no limit
	Pattern        string   // Postgres "col ~ 'pattern'"
}

func (h colHint) zero() bool { return h == colHint{} }

const (
	reHintCol  = `"?\b(\w+)\b"?\)*(?:::[\w ]+\)*)*`
	reHintNum  = `\(*'?(-?\d+(?:\.\d+)?)'?`
	reHintComp = `\s*(>=|<=|>|<)\s*`
)

var (
	reHintLen     = regexp.MustCompile(`(?i)\b(?:char_length|character_length|length)\s*\(\s*(?:b?trim\s*\()?\(*` + reHintCol + `\s*\)*\s*(>=|<=|>|<|=)\s*(\d+)`)
	reHintCmp     = regexp.MustCompile(reHintCol + reHintComp + reHintNum)
	reHintCmpRev  = regexp.MustCompile(`(?:^|[\s(])(-?\d+(?:\.\d+)?)` + reHintComp + `\(*"?\b([A-Za-z_]\w*)\b"?`)
	reHintBetween = regexp.MustCompile(`(?i)` + reHintCol + `\s+BETWEEN\s+` + reHintNum + `\s+AND\s+` + reHintNum)
	reHintRegex   = regexp.MustCompile(reHintCol + `\s*~\s*'((?:[^']|'')*)'`)
	reCheckOpen   = regexp.MustCompile(`(?i)\bCHECK\s*\(`)
)

// checkBodies returns the text inside every CHECK (...) of a table or constraint definition.
func checkBodies(def string) []string {
	var out []string
	for _, loc := range reCheckOpen.FindAllStringIndex(def, -1) {
		depth, quoted := 1, false
		for i := loc[1]; i < len(def); i++ {
			switch c := def[i]; {
			case c == '\'':
				quoted = !quoted
			case quoted:
			case c == '(':
				depth++
			case c == ')':
				depth--
			}
			if depth == 0 {
				out = append(out, def[loc[1]:i])
				break
			}
		}
	}
	return out
}

// parseCheckHints reads bounds, lengths and patterns out of CHECK constraints, by column.
func parseCheckHints(def string) map[string]colHint {
	out := map[string]colHint{}
	bound := func(h *colHint, op string, v float64) {
		switch op {
		case ">":
			v = above(v)
			h.Min = &v
		case ">=":
			h.Min = &v
		case "<":
			v = below(v)
			h.Max = &v
		case "<=":
			h.Max = &v
		}
	}
	for _, body := range checkBodies(def) {
		if strings.Contains(strings.ToUpper(strings.ReplaceAll(body, " ", "")), "NOT(") {
			continue
		}
		set := func(col string, f func(*colHint)) {
			h := out[strings.ToLower(col)]
			f(&h)
			out[strings.ToLower(col)] = h
		}
		for _, m := range reHintRegex.FindAllStringSubmatch(body, -1) {
			set(m[1], func(h *colHint) { h.Pattern = strings.ReplaceAll(m[2], "''", "'") })
		}
		body = reHintRegex.ReplaceAllString(body, " ")
		for _, m := range reHintLen.FindAllStringSubmatch(body, -1) {
			n, _ := strconv.Atoi(m[3])
			set(m[1], func(h *colHint) {
				switch m[2] {
				case ">":
					h.MinLen = n + 1
				case ">=":
					h.MinLen = n
				case "<":
					h.MaxLen = n - 1
				case "<=":
					h.MaxLen = n
				case "=":
					h.MinLen, h.MaxLen = n, n
				}
			})
		}
		body = reHintLen.ReplaceAllString(body, " ")
		for _, m := range reHintBetween.FindAllStringSubmatch(body, -1) {
			lo, err1 := strconv.ParseFloat(m[2], 64)
			hi, err2 := strconv.ParseFloat(m[3], 64)
			if err1 == nil && err2 == nil {
				set(m[1], func(h *colHint) { h.Min, h.Max = &lo, &hi })
			}
		}
		body = reHintBetween.ReplaceAllString(body, " ")
		for _, m := range reHintCmp.FindAllStringSubmatch(body, -1) {
			if _, num := strconvNum(m[1]); num {
				continue
			}
			if v, err := strconv.ParseFloat(m[3], 64); err == nil {
				set(m[1], func(h *colHint) { bound(h, m[2], v) })
			}
		}
		flip := map[string]string{">": "<", ">=": "<=", "<": ">", "<=": ">="}
		for _, m := range reHintCmpRev.FindAllStringSubmatch(body, -1) {
			if v, err := strconv.ParseFloat(m[1], 64); err == nil {
				set(m[3], func(h *colHint) { bound(h, flip[m[2]], v) })
			}
		}
	}
	for c, h := range out {
		if h.zero() {
			delete(out, c)
		}
	}
	return out
}

func above(v float64) float64 {
	if v == math.Trunc(v) {
		return v + 1
	}
	return math.Ceil(v)
}

func below(v float64) float64 {
	if v == math.Trunc(v) {
		return v - 1
	}
	return math.Floor(v)
}

func (t *Table) addCheckHints(def string) {
	for col, h := range parseCheckHints(def) {
		c := t.ByName[col]
		if c == nil {
			continue
		}
		if h.Min != nil {
			c.Hint.Min = h.Min
		}
		if h.Max != nil {
			c.Hint.Max = h.Max
		}
		if h.MinLen > 0 {
			c.Hint.MinLen = h.MinLen
		}
		if h.MaxLen > 0 {
			c.Hint.MaxLen = h.MaxLen
		}
		if h.Pattern != "" {
			c.Hint.Pattern = h.Pattern
		}
	}
}

// num returns v moved inside the bounds.
func (h colHint) num(v float64) float64 {
	if h.Min != nil && v < *h.Min {
		v = *h.Min
	}
	if h.Max != nil && v > *h.Max {
		v = *h.Max
	}
	return v
}

// text returns a string the hint allows: s when it already fits, else one built for it. n tells
// apart the values of rows that must differ.
func (h colHint) text(s string, n int) string {
	if h.Pattern != "" {
		re, err := regexp.Compile(h.Pattern)
		if err != nil || re.MatchString(s) {
			return s
		}
		if v, ok := samplePattern(h.Pattern, n); ok {
			return v
		}
		return s
	}
	if h.MaxLen > 0 && len(s) > h.MaxLen {
		tail := strconv.Itoa(n)
		if len(tail) > h.MaxLen {
			tail = tail[len(tail)-h.MaxLen:]
		}
		s = s[:h.MaxLen-len(tail)] + tail
	}
	for len(s) < h.MinLen {
		s += "x"
	}
	return s
}

// samplePattern builds a string matching pattern. n (1-based) picks different characters.
func samplePattern(pattern string, n int) (string, bool) {
	p, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return "", false
	}
	var b strings.Builder
	var walk func(*syntax.Regexp)
	walk = func(r *syntax.Regexp) {
		switch r.Op {
		case syntax.OpLiteral:
			b.WriteString(string(r.Rune))
		case syntax.OpCharClass:
			b.WriteRune(classRune(r.Rune, n))
		case syntax.OpAnyChar, syntax.OpAnyCharNotNL:
			b.WriteRune('a' + rune((n-1)%26))
		case syntax.OpCapture, syntax.OpPlus:
			walk(r.Sub[0])
		case syntax.OpRepeat:
			for i := 0; i < r.Min; i++ {
				walk(r.Sub[0])
			}
		case syntax.OpConcat:
			for _, s := range r.Sub {
				walk(s)
			}
		case syntax.OpAlternate:
			walk(r.Sub[0])
		}
	}
	if n < 1 {
		n = 1
	}
	walk(p)
	re, err := regexp.Compile(pattern)
	if err != nil || !re.MatchString(b.String()) {
		return "", false
	}
	return b.String(), true
}

// classRune picks the n-th letter or digit of a character class, else its first character.
func classRune(ranges []rune, n int) rune {
	for i := 0; i+1 < len(ranges); i += 2 {
		lo, hi := ranges[i], ranges[i+1]
		for _, ab := range [][2]rune{{'A', 'Z'}, {'a', 'z'}, {'0', '9'}} {
			if l, h := max(lo, ab[0]), min(hi, ab[1]); l <= h {
				return l + rune(n-1)%(h-l+1)
			}
		}
	}
	if len(ranges) > 0 {
		return ranges[0]
	}
	return 'a'
}
