package plothole

import (
	"encoding/json"
	"go/constant"
	"go/types"
	"sort"

	"golang.org/x/tools/go/ssa"
)

// Context values as inputs.
//
// The module reads some values from the context (ctx.Value(k).(T)): the authenticated
// principal, the tenant, a request id. The harness builds one for each key, and with a
// single fixed value every path behind a different caller stays out of reach: a staff-only
// step and a worker-only step can never both run, and a missing authorization check is
// never exercised by the caller it should have refused.
//
// So each key the entrypoint reads becomes one more input. Its variants are the
// combinations of the fields that select behavior (enum constants, booleans, small ints),
// covering every pair of field values (pairwise) within a small budget. They travel with
// the action as a trailing {"$ctx": {name: value}} argument that the registry strips and
// hands to the key's context function; actions without it get the default value.

// ctxArg is a context key whose value the harness can vary.
type ctxArg struct {
	Name string          // stable name in $ctx payloads (pkg.Type, plus #n when a key is read as several types)
	T    types.Type      // asserted type
	Fns  []*ssa.Function // the functions that read it
	Vars []any           // JSON values, the default first
}

// maxCtxVariants bounds the variants of one key; each adds an action per entrypoint that reads it.
const maxCtxVariants = 8

// ctxFieldAlts returns the values a field of a context value takes: the constants of an enum
// type, both booleans, two small ints. nil leaves the field at its zero value.
func ctxFieldAlts(t types.Type) []any {
	t = types.Unalias(t)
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
				return out
			}
		}
	}
	b, ok := t.Underlying().(*types.Basic)
	if !ok {
		return nil
	}
	switch {
	case b.Info()&types.IsBoolean != 0:
		return []any{false, true}
	case b.Info()&types.IsInteger != 0:
		return []any{1, 2}
	}
	return nil
}

// ctxVariants returns the JSON values to try for a context value of type t, the default first
// (it matches the literal the harness builds when no variant is given). nil when t has a single
// sensible value: then the key is not varied.
func ctxVariants(t types.Type) []any {
	t = types.Unalias(t)
	if p, ok := t.(*types.Pointer); ok {
		t = types.Unalias(p.Elem())
	}
	if a := ctxFieldAlts(t); len(a) > 1 {
		if len(a) > maxCtxVariants {
			a = a[:maxCtxVariants]
		}
		return a
	}
	st, ok := t.Underlying().(*types.Struct)
	if !ok {
		return nil
	}
	var fields []string
	var alts [][]any
	for i := 0; i < st.NumFields(); i++ {
		f := st.Field(i)
		if !f.Exported() {
			continue
		}
		if a := ctxFieldAlts(f.Type()); len(a) > 1 {
			fields = append(fields, f.Name())
			alts = append(alts, a)
		}
	}
	if len(fields) == 0 {
		return nil
	}
	rows := pairwise(alts, maxCtxVariants)
	out := make([]any, 0, len(rows))
	for _, r := range rows {
		m := map[string]any{}
		for i, v := range r {
			m[fields[i]] = alts[i][v]
		}
		out = append(out, m)
	}
	return out
}

// pairwise returns rows of value indexes (one per dimension) covering every pair of values of
// two dimensions, greedily, starting from the all-defaults row; at most limit rows.
func pairwise(dims [][]any, limit int) [][]int {
	n := len(dims)
	type pair struct{ i, vi, j, vj int }
	uncovered := map[pair]bool{}
	for i := 0; i < n; i++ {
		for j := i + 1; j < n; j++ {
			for vi := range dims[i] {
				for vj := range dims[j] {
					uncovered[pair{i, vi, j, vj}] = true
				}
			}
		}
	}
	cover := func(r []int) {
		for i := 0; i < n; i++ {
			for j := i + 1; j < n; j++ {
				delete(uncovered, pair{i, r[i], j, r[j]})
			}
		}
	}
	first := make([]int, n)
	rows := [][]int{first}
	cover(first)
	seenVal := make([]map[int]bool, n) // single values still unused (one dimension alone)
	for i := range dims {
		seenVal[i] = map[int]bool{0: true}
	}
	for len(rows) < limit {
		lonely := false
		for i := range dims {
			if len(seenVal[i]) < len(dims[i]) {
				lonely = true
			}
		}
		if len(uncovered) == 0 && !lonely {
			break
		}
		// build a row value by value, each maximizing new pairs with the values chosen so far
		r := make([]int, n)
		for i := 0; i < n; i++ {
			best, bestScore := 0, -1
			for v := range dims[i] {
				score := 0
				for j := 0; j < i; j++ {
					if uncovered[pair{j, r[j], i, v}] {
						score += 2
					}
				}
				if !seenVal[i][v] {
					score++
				}
				// look ahead: pairs this value could still form with later dimensions
				for j := i + 1; j < n; j++ {
					for vj := range dims[j] {
						if uncovered[pair{i, v, j, vj}] {
							score++
							break
						}
					}
				}
				if score > bestScore {
					best, bestScore = v, score
				}
			}
			r[i] = best
		}
		before := len(uncovered)
		cover(r)
		grew := false
		for i, v := range r {
			if !seenVal[i][v] {
				seenVal[i][v] = true
				grew = true
			}
		}
		if len(uncovered) == before && !grew {
			break
		}
		rows = append(rows, r)
	}
	return rows
}

// ctxPayloads returns the $ctx arguments for entrypoint e: nil when it reads no varied key,
// else the all-defaults payload first, then each key's other variants (the rest at default).
func ctxPayloads(args []ctxArg, e *Entry) []json.RawMessage {
	reach := map[*ssa.Function]bool{}
	for _, fn := range e.Reach {
		reach[fn] = true
	}
	var used []ctxArg
	for _, a := range args {
		for _, fn := range a.Fns {
			if reach[fn] {
				used = append(used, a)
				break
			}
		}
	}
	if len(used) == 0 {
		return nil
	}
	sort.Slice(used, func(i, j int) bool { return used[i].Name < used[j].Name })
	def := map[string]any{}
	for _, a := range used {
		def[a.Name] = a.Vars[0]
	}
	enc := func(m map[string]any) json.RawMessage {
		b, _ := json.Marshal(map[string]any{"$ctx": m})
		return b
	}
	out := []json.RawMessage{enc(def)}
	for _, a := range used {
		for _, v := range a.Vars[1:] {
			m := make(map[string]any, len(def))
			for k, dv := range def {
				m[k] = dv
			}
			m[a.Name] = v
			out = append(out, enc(m))
		}
	}
	return out
}

// withCtx appends the context payloads to the argument lists: every list gets the default
// payload, and the first list (the default arguments, then its correlated variant) also runs
// with each other payload.
func withCtx(acts [][]json.RawMessage, payloads []json.RawMessage) [][]json.RawMessage {
	if len(payloads) == 0 || len(acts) == 0 {
		return acts
	}
	add := func(args []json.RawMessage, p json.RawMessage) []json.RawMessage {
		return append(append([]json.RawMessage(nil), args...), p)
	}
	out := make([][]json.RawMessage, 0, len(acts)+2*(len(payloads)-1))
	for _, a := range acts {
		out = append(out, add(a, payloads[0]))
	}
	base := acts
	if len(base) > 2 {
		base = base[:2]
	}
	for _, p := range payloads[1:] {
		for _, a := range base {
			out = append(out, add(a, p))
		}
	}
	return out
}
