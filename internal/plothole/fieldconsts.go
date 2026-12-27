package plothole

import (
	"go/constant"
	"go/token"
	"go/types"
	"slices"
	"sort"
	"strings"

	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

// Which texts does the code accept in a field? It rarely says so in a type: it compares the field,
// switches on it, looks it up in a map or a list of valid values, and before that it may trim it,
// copy it to another struct or hand it to a function. collectFieldConsts follows the field through
// those and returns the texts it meets, and the fields that are compared with "".
func (a *Analysis) collectFieldConsts() (map[*types.Var][]string, map[*types.Var]bool) {
	// a place is a field of a struct (*types.Var) or a parameter (*ssa.Parameter)
	texts := map[any]map[string]bool{}
	flows := map[any]map[any]bool{} // place -> places its value is copied to
	note := func(p any, c string) {
		if texts[p] == nil {
			texts[p] = map[string]bool{}
		}
		texts[p][c] = true
	}
	flow := func(from, to any) {
		if from == to {
			return
		}
		if flows[from] == nil {
			flows[from] = map[any]bool{}
		}
		flows[from][to] = true
	}
	var fns []*ssa.Function
	for fn := range ssautil.AllFunctions(a.Prog) {
		if a.isModFn(fn) {
			fns = append(fns, fn)
		}
	}
	// the texts of the maps and lists that package variables start with; one list may be built from
	// another, so look again until nothing new shows up
	global := map[*ssa.Global][]string{}
	for hop := 0; hop < 4; hop++ {
		grew := false
		for _, fn := range fns {
			if fn.Name() != "init" {
				continue
			}
			for _, b := range fn.Blocks {
				for _, ins := range b.Instrs {
					st, ok := ins.(*ssa.Store)
					if !ok {
						continue
					}
					g, ok := st.Addr.(*ssa.Global)
					if !ok {
						continue
					}
					for _, c := range literalTexts(st.Val, global, 0) {
						if !slices.Contains(global[g], c) {
							global[g], grew = append(global[g], c), true
						}
					}
				}
			}
		}
		if !grew {
			break
		}
	}
	for _, l := range global {
		if len(l) > 1 && len(l) <= 40 {
			a.textSets = append(a.textSets, l)
		}
	}
	sort.Slice(a.textSets, func(i, j int) bool {
		x, y := a.textSets[i], a.textSets[j]
		return len(x) < len(y) || len(x) == len(y) && strings.Join(x, " ") < strings.Join(y, " ")
	})
	set := func(v ssa.Value) []string { return literalTexts(v, global, 0) }
	for _, fn := range fns {
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				switch x := ins.(type) {
				case *ssa.BinOp:
					if x.Op != token.EQL && x.Op != token.NEQ {
						continue
					}
					for _, pair := range [][2]ssa.Value{{x.X, x.Y}, {x.Y, x.X}} {
						if c, ok := constText(pair[1]); ok {
							for _, p := range placesOf(pair[0], 0) {
								note(p, c)
							}
						}
					}
				case *ssa.Lookup:
					for _, p := range placesOf(x.Index, 0) {
						for _, c := range set(x.X) {
							note(p, c)
						}
					}
				case *ssa.Store:
					if f := fieldAt(x.Addr); f != nil && isText(f.Type()) {
						for _, p := range placesOf(x.Val, 0) {
							flow(p, f)
						}
					}
				case ssa.CallInstruction:
					callee := x.Common().StaticCallee()
					if callee == nil {
						continue
					}
					args := x.Common().Args
					if o := callee.Origin(); o != nil {
						callee = o
					}
					if callee.String() == "slices.Contains" && len(args) == 2 {
						for _, p := range placesOf(args[1], 0) {
							for _, c := range set(args[0]) {
								note(p, c)
							}
						}
						continue
					}
					if !a.isModFn(callee) || len(callee.Params) != len(args) {
						continue
					}
					for i, arg := range args {
						if isText(callee.Params[i].Type()) {
							for _, p := range placesOf(arg, 0) {
								flow(p, callee.Params[i])
							}
						}
					}
				}
			}
		}
	}
	for grew := true; grew; {
		grew = false
		for from, tos := range flows {
			for to := range tos {
				for c := range texts[to] {
					if !texts[from][c] {
						note(from, c)
						grew = true
					}
				}
			}
		}
	}
	out, blank := map[*types.Var][]string{}, map[*types.Var]bool{}
	for p, cs := range texts {
		f, ok := p.(*types.Var)
		if !ok || len(cs) > 40 { // a dictionary, not a choice
			continue
		}
		var vals []string
		for c := range cs {
			if c != "" {
				vals = append(vals, c)
			}
		}
		blank[f] = cs[""]
		if len(vals) == 0 {
			continue
		}
		sort.Strings(vals)
		if cs[""] {
			vals = append(vals, "")
		}
		out[f] = vals
	}
	return out, blank
}

func isText(t types.Type) bool {
	if p, ok := types.Unalias(t).Underlying().(*types.Pointer); ok {
		t = p.Elem()
	}
	b, ok := types.Unalias(t).Underlying().(*types.Basic)
	return ok && b.Info()&types.IsString != 0
}

func constText(v ssa.Value) (string, bool) {
	c, ok := v.(*ssa.Const)
	if !ok || c.Value == nil || c.Value.Kind() != constant.String {
		return "", false
	}
	return constant.StringVal(c.Value), true
}

// fieldAt is the struct field at an address.
func fieldAt(v ssa.Value) *types.Var {
	x, ok := v.(*ssa.FieldAddr)
	if !ok {
		return nil
	}
	p, ok := types.Unalias(x.X.Type()).Underlying().(*types.Pointer)
	if !ok {
		return nil
	}
	s, ok := p.Elem().Underlying().(*types.Struct)
	if !ok {
		return nil
	}
	return s.Field(x.Field)
}

// placesOf returns the fields and parameters a text comes from: directly, converted, trimmed, or
// as one of the values a variable may have.
func placesOf(v ssa.Value, depth int) []any {
	if depth > 6 {
		return nil
	}
	switch x := v.(type) {
	case *ssa.Parameter:
		if isText(x.Type()) {
			return []any{x}
		}
	case *ssa.UnOp:
		if x.Op == token.MUL {
			if f := fieldAt(x.X); f != nil {
				return []any{f}
			}
			if at, ok := x.X.(*ssa.Alloc); ok { // a local variable whose address is taken
				var out []any
				for _, r := range *at.Referrers() {
					if st, ok := r.(*ssa.Store); ok && st.Addr == at {
						out = append(out, placesOf(st.Val, depth+1)...)
					}
				}
				return out
			}
			return placesOf(x.X, depth+1)
		}
	case *ssa.Field:
		if s, ok := types.Unalias(x.X.Type()).Underlying().(*types.Struct); ok {
			return []any{s.Field(x.Field)}
		}
	case *ssa.ChangeType:
		return placesOf(x.X, depth+1)
	case *ssa.Convert:
		if isText(x.X.Type()) {
			return placesOf(x.X, depth+1)
		}
	case *ssa.Phi:
		var out []any
		for _, e := range x.Edges {
			out = append(out, placesOf(e, depth+1)...)
		}
		return out
	case *ssa.Call:
		if f := x.Call.StaticCallee(); f != nil && len(x.Call.Args) == 1 {
			switch f.String() {
			case "strings.TrimSpace", "strings.ToLower", "strings.ToUpper":
				return placesOf(x.Call.Args[0], depth+1)
			}
		}
	}
	return nil
}

// literalTexts returns the text keys of a map, or the texts of a list: a literal, a package
// variable, or lists put together with append and slices.Clone.
func literalTexts(v ssa.Value, global map[*ssa.Global][]string, depth int) (out []string) {
	if depth > 6 {
		return nil
	}
	add := func(v ssa.Value) {
		if c, ok := constText(v); ok {
			out = append(out, c)
		}
	}
	switch x := v.(type) {
	case *ssa.UnOp:
		if g, ok := x.X.(*ssa.Global); ok && x.Op == token.MUL {
			return global[g]
		}
	case *ssa.ChangeType:
		return literalTexts(x.X, global, depth+1)
	case *ssa.Phi:
		for _, e := range x.Edges {
			out = append(out, literalTexts(e, global, depth+1)...)
		}
	case *ssa.Call:
		name := ""
		if b, ok := x.Call.Value.(*ssa.Builtin); ok {
			name = b.Name()
		} else if f := x.Call.StaticCallee(); f != nil {
			if o := f.Origin(); o != nil {
				f = o
			}
			name = f.String()
		}
		switch name {
		case "append", "slices.Clone":
			for _, arg := range x.Call.Args {
				out = append(out, literalTexts(arg, global, depth+1)...)
			}
		}
	case *ssa.MakeMap:
		for _, r := range *x.Referrers() {
			if u, ok := r.(*ssa.MapUpdate); ok && u.Map == v {
				add(u.Key)
			}
		}
	case *ssa.Slice:
		arr, ok := x.X.(*ssa.Alloc)
		if !ok {
			return literalTexts(x.X, global, depth+1)
		}
		for _, r := range *arr.Referrers() {
			at, ok := r.(*ssa.IndexAddr)
			if !ok {
				continue
			}
			for _, w := range *at.Referrers() {
				if st, ok := w.(*ssa.Store); ok && st.Addr == at {
					add(st.Val)
				}
			}
		}
	}
	return out
}
