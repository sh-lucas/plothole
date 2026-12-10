package plothole

import (
	"go/constant"
	"go/token"
	"go/types"
	"regexp"
	"slices"
	"sort"
	"strings"

	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

// HTTPMeta describes an entrypoint with a standard net/http HandlerFunc signature
// (func(http.ResponseWriter, *http.Request)), discovered from ServeMux route registrations
// or exported handler methods.
type HTTPMeta struct {
	Method      string     // HTTP method (e.g. POST, PUT, DELETE)
	Pattern     string     // URL path pattern (e.g. /v1/profiles/{local_subject}/contacts)
	PathParams  []string   // path parameter names from pattern and r.PathValue(...)
	QueryParams []string   // query/form parameter names from r.URL.Query().Get(...) / r.FormValue(...)
	BodyType    types.Type // struct type decoded from JSON body (may be an anonymous local struct)
	// PathConsts: string constants a path parameter is compared with (r.PathValue("kind") == "billing")
	PathConsts map[string][]string
}

func isHTTPResponseWriter(t types.Type) bool {
	return isNamedT(t, "net/http", "ResponseWriter")
}

func isHTTPRequest(t types.Type) bool {
	p, ok := types.Unalias(t).(*types.Pointer)
	return ok && isNamedT(p.Elem(), "net/http", "Request")
}

func isHTTPHandlerSig(sig *types.Signature) bool {
	if sig == nil || sig.TypeParams() != nil || sig.Results().Len() != 0 || sig.Params().Len() != 2 {
		return false
	}
	return isHTTPResponseWriter(sig.Params().At(0).Type()) && isHTTPRequest(sig.Params().At(1).Type())
}

var rePathParam = regexp.MustCompile(`\{([a-zA-Z_][a-zA-Z0-9_]*)(?:\.\.\.)?\}`)

func parseServeMuxPattern(raw string) (method, pattern string, pathParams []string) {
	s := strings.TrimSpace(raw)
	method = "POST"
	if idx := strings.IndexAny(s, " \t"); idx > 0 {
		m := strings.ToUpper(strings.TrimSpace(s[:idx]))
		switch m {
		case "GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS":
			method = m
			s = strings.TrimSpace(s[idx+1:])
		}
	}
	// Strip optional host prefix before first '/'.
	if slash := strings.IndexByte(s, '/'); slash >= 0 {
		s = s[slash:]
	} else {
		s = "/" + s
	}
	pattern = s
	seen := map[string]bool{}
	for _, m := range rePathParam.FindAllStringSubmatch(pattern, -1) {
		if !seen[m[1]] {
			seen[m[1]] = true
			pathParams = append(pathParams, m[1])
		}
	}
	return method, pattern, pathParams
}

type httpTarget struct {
	fn   *ssa.Function
	recv *types.Named
	obj  *types.Func
	pkg  *types.Package
}

// unwrapHTTPHandler traces a ServeMux Handle/HandleFunc argument back to its underlying module
// handler method or function (including bound method values, http.HandlerFunc conversions,
// and thin middleware wrapper calls).
func (a *Analysis) unwrapHTTPHandler(v ssa.Value, depth int) (httpTarget, bool) {
	if v == nil || depth > 6 {
		return httpTarget{}, false
	}
	switch x := v.(type) {
	case *ssa.MakeInterface:
		return a.unwrapHTTPHandler(x.X, depth+1)
	case *ssa.ChangeType:
		return a.unwrapHTTPHandler(x.X, depth+1)
	case *ssa.MakeClosure:
		fn, _ := x.Fn.(*ssa.Function)
		if fn == nil {
			return httpTarget{}, false
		}
		// Bound method thunk: (*Server).updateContacts$bound
		if obj, ok := fn.Object().(*types.Func); ok && obj.Pkg() != nil {
			if sig, ok := obj.Type().(*types.Signature); ok && isHTTPHandlerSig(sig) {
				var recv *types.Named
				if r := sig.Recv(); r != nil {
					rt := types.Unalias(r.Type())
					if p, ok := rt.(*types.Pointer); ok {
						rt = types.Unalias(p.Elem())
					}
					recv, _ = rt.(*types.Named)
				}
				if orig := a.Prog.FuncValue(obj); orig != nil && orig.Blocks != nil && a.isModFn(orig) {
					return httpTarget{fn: orig, recv: recv, obj: obj, pkg: obj.Pkg()}, true
				}
			}
		}
		return httpTarget{}, false
	case *ssa.Function:
		if obj, ok := x.Object().(*types.Func); ok && obj.Pkg() != nil && a.isModFn(x) && x.Blocks != nil {
			if sig, ok := obj.Type().(*types.Signature); ok && isHTTPHandlerSig(sig) {
				var recv *types.Named
				if r := sig.Recv(); r != nil {
					rt := types.Unalias(r.Type())
					if p, ok := rt.(*types.Pointer); ok {
						rt = types.Unalias(p.Elem())
					}
					recv, _ = rt.(*types.Named)
				}
				return httpTarget{fn: x, recv: recv, obj: obj, pkg: obj.Pkg()}, true
			}
		}
		return httpTarget{}, false
	case *ssa.Call:
		// Middleware call wrapping a handler argument, e.g. admin(http.HandlerFunc(h.Foo)).
		for _, arg := range x.Call.Args {
			if tgt, ok := a.unwrapHTTPHandler(arg, depth+1); ok {
				return tgt, true
			}
		}
	}
	return httpTarget{}, false
}

func isJSONDecodeCall(c *ssa.CallCommon) (argIdx int, ok bool) {
	if c.IsInvoke() {
		return -1, false
	}
	callee := c.StaticCallee()
	if callee == nil || callee.Pkg == nil || callee.Pkg.Pkg.Path() != "encoding/json" {
		return -1, false
	}
	switch callee.Name() {
	case "Decode":
		// (*json.Decoder).Decode(v any) error -> Args[0]=receiver, Args[1]=v
		if len(c.Args) == 2 {
			return 1, true
		}
	case "Unmarshal":
		// json.Unmarshal(data []byte, v any) error -> Args[1]=v
		if len(c.Args) == 2 {
			return 1, true
		}
	}
	return -1, false
}

func unwrapInterfaceArg(v ssa.Value) ssa.Value {
	for v != nil {
		switch x := v.(type) {
		case *ssa.MakeInterface:
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		default:
			return v
		}
	}
	return nil
}

func structFromDecodeArg(v ssa.Value) types.Type {
	u := unwrapInterfaceArg(v)
	if u == nil {
		return nil
	}
	t := types.Unalias(u.Type())
	if p, ok := t.(*types.Pointer); ok {
		elem := types.Unalias(p.Elem())
		if _, isStruct := elem.Underlying().(*types.Struct); isStruct {
			return elem
		}
	}
	return nil
}

// findJSONDecodeHelpers finds module helper functions (like decode(w, r, &in)) that forward a
// parameter directly into encoding/json.(*Decoder).Decode or encoding/json.Unmarshal.
func (a *Analysis) findJSONDecodeHelpers() map[*ssa.Function][]int {
	helpers := map[*ssa.Function][]int{}
	add := func(fn *ssa.Function, idx int) {
		for _, existing := range helpers[fn] {
			if existing == idx {
				return
			}
		}
		helpers[fn] = append(helpers[fn], idx)
	}
	var modFns []*ssa.Function
	for fn := range ssautil.AllFunctions(a.Prog) {
		if a.isModFn(fn) && fn.Blocks != nil {
			modFns = append(modFns, fn)
		}
	}
	// Fixed-point propagation (up to 3 hops through local wrappers).
	for pass := 0; pass < 3; pass++ {
		changed := false
		for _, fn := range modFns {
			paramIdx := map[*ssa.Parameter]int{}
			for i, p := range fn.Params {
				paramIdx[p] = i
			}
			for _, b := range fn.Blocks {
				for _, ins := range b.Instrs {
					ci, ok := ins.(ssa.CallInstruction)
					if !ok {
						continue
					}
					c := ci.Common()
					if idx, ok := isJSONDecodeCall(c); ok && idx < len(c.Args) {
						if p, ok := unwrapInterfaceArg(c.Args[idx]).(*ssa.Parameter); ok {
							if pi, ok := paramIdx[p]; ok {
								before := len(helpers[fn])
								add(fn, pi)
								if len(helpers[fn]) > before {
									changed = true
								}
							}
						}
						continue
					}
					if callee := c.StaticCallee(); callee != nil {
						for _, hIdx := range helpers[callee] {
							if hIdx < len(c.Args) {
								if p, ok := unwrapInterfaceArg(c.Args[hIdx]).(*ssa.Parameter); ok {
									if pi, ok := paramIdx[p]; ok {
										before := len(helpers[fn])
										add(fn, pi)
										if len(helpers[fn]) > before {
											changed = true
										}
									}
								}
							}
						}
					}
				}
			}
		}
		if !changed {
			break
		}
	}
	return helpers
}

func (a *Analysis) inspectHTTPMeta(e *Entry, baseMethod, basePattern string, basePathParams []string, jsonHelpers map[*ssa.Function][]int) *HTTPMeta {
	meta := &HTTPMeta{
		Method:  baseMethod,
		Pattern: basePattern,
	}
	if meta.Method == "" {
		meta.Method = "POST"
	}
	if meta.Pattern == "" {
		meta.Pattern = "/"
	}
	pathSeen := map[string]bool{}
	querySeen := map[string]bool{}
	addPath := func(s string) {
		if s != "" && !pathSeen[s] {
			pathSeen[s] = true
			meta.PathParams = append(meta.PathParams, s)
		}
	}
	addQuery := func(s string) {
		if s != "" && !querySeen[s] {
			querySeen[s] = true
			meta.QueryParams = append(meta.QueryParams, s)
		}
	}
	for _, p := range basePathParams {
		addPath(p)
	}
	for _, fn := range e.Reach {
		if fn == nil || fn.Blocks == nil {
			continue
		}
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				ci, ok := ins.(ssa.CallInstruction)
				if !ok {
					continue
				}
				c := ci.Common()
				callee := c.StaticCallee()
				if callee == nil {
					continue
				}
				// r.PathValue("param")
				if callee.Name() == "PathValue" && callee.Pkg != nil && callee.Pkg.Pkg.Path() == "net/http" && len(c.Args) >= 2 {
					if k, ok := c.Args[1].(*ssa.Const); ok && k.Value != nil && k.Value.Kind() == constant.String {
						name := constant.StringVal(k.Value)
						addPath(name)
						if v, isVal := ins.(ssa.Value); isVal {
							for _, cv := range comparedStringConsts(v) {
								if meta.PathConsts == nil {
									meta.PathConsts = map[string][]string{}
								}
								if !slices.Contains(meta.PathConsts[name], cv) {
									meta.PathConsts[name] = append(meta.PathConsts[name], cv)
								}
							}
						}
					}
					continue
				}
				// r.FormValue("param") / r.PostFormValue("param")
				if (callee.Name() == "FormValue" || callee.Name() == "PostFormValue") && callee.Pkg != nil && callee.Pkg.Pkg.Path() == "net/http" && len(c.Args) >= 2 {
					if k, ok := c.Args[1].(*ssa.Const); ok && k.Value != nil && k.Value.Kind() == constant.String {
						addQuery(constant.StringVal(k.Value))
					}
					continue
				}
				// url.Values.Get("param")
				if callee.Name() == "Get" && callee.Pkg != nil && callee.Pkg.Pkg.Path() == "net/url" && len(c.Args) >= 2 {
					if k, ok := c.Args[1].(*ssa.Const); ok && k.Value != nil && k.Value.Kind() == constant.String {
						addQuery(constant.StringVal(k.Value))
					}
					continue
				}
				// Direct json.Decoder.Decode(&in) / json.Unmarshal(_, &in)
				if meta.BodyType == nil {
					if idx, ok := isJSONDecodeCall(c); ok && idx < len(c.Args) {
						if st := structFromDecodeArg(c.Args[idx]); st != nil {
							meta.BodyType = st
							continue
						}
					}
					// Indirect helper decode(w, r, &in)
					for _, hIdx := range jsonHelpers[callee] {
						if hIdx < len(c.Args) {
							if st := structFromDecodeArg(c.Args[hIdx]); st != nil {
								meta.BodyType = st
								break
							}
						}
					}
				}
			}
		}
	}
	sort.Strings(meta.PathParams)
	sort.Strings(meta.QueryParams)
	for _, cs := range meta.PathConsts {
		sort.Strings(cs)
	}
	return meta
}

func (a *Analysis) findHTTPEntries() {
	type routeInfo struct {
		tgt        httpTarget
		method     string
		pattern    string
		pathParams []string
	}
	byKey := map[string]routeInfo{}
	keyOf := func(t httpTarget) string {
		if t.recv != nil {
			return t.pkg.Name() + "." + t.recv.Obj().Name() + "." + t.obj.Name()
		}
		return t.pkg.Name() + "." + t.obj.Name()
	}

	// 1. Scan ServeMux.HandleFunc / ServeMux.Handle / http.HandleFunc / http.Handle calls
	// in deterministic order so route selection is reproducible across runs.
	var scanFns []*ssa.Function
	for fn := range ssautil.AllFunctions(a.Prog) {
		if a.isModFn(fn) && fn.Blocks != nil {
			scanFns = append(scanFns, fn)
		}
	}
	sort.Slice(scanFns, func(i, j int) bool { return scanFns[i].String() < scanFns[j].String() })
	for _, fn := range scanFns {
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				ci, ok := ins.(ssa.CallInstruction)
				if !ok {
					continue
				}
				c := ci.Common()
				callee := c.StaticCallee()
				if callee == nil || callee.Pkg == nil || callee.Pkg.Pkg.Path() != "net/http" {
					continue
				}
				name := callee.Name()
				if name != "HandleFunc" && name != "Handle" {
					continue
				}
				var patArg, handlerArg ssa.Value
				switch len(c.Args) {
				case 2: // http.HandleFunc(pattern, handler)
					patArg, handlerArg = c.Args[0], c.Args[1]
				case 3: // (*http.ServeMux).HandleFunc(pattern, handler)
					patArg, handlerArg = c.Args[1], c.Args[2]
				default:
					continue
				}
				pk, ok := patArg.(*ssa.Const)
				if !ok || pk.Value == nil || pk.Value.Kind() != constant.String {
					continue
				}
				tgt, ok := a.unwrapHTTPHandler(handlerArg, 0)
				if !ok || tgt.recv == nil {
					continue
				}
				method, pattern, pathParams := parseServeMuxPattern(constant.StringVal(pk.Value))
				k := keyOf(tgt)
				if _, exists := byKey[k]; !exists {
					byKey[k] = routeInfo{tgt: tgt, method: method, pattern: pattern, pathParams: pathParams}
				}
			}
		}
	}

	// 2. Also scan exported HTTP handler methods on module structs (even if mux is elsewhere).
	for _, sp := range a.ModPkgs {
		for _, name := range sp.Pkg.Scope().Names() {
			tn, ok := sp.Pkg.Scope().Lookup(name).(*types.TypeName)
			if !ok || tn.IsAlias() {
				continue
			}
			named, ok := tn.Type().(*types.Named)
			if !ok {
				continue
			}
			if _, isIface := named.Underlying().(*types.Interface); isIface {
				continue
			}
			ms := a.Prog.MethodSets.MethodSet(types.NewPointer(named))
			for i := 0; i < ms.Len(); i++ {
				m := ms.At(i).Obj().(*types.Func)
				if !m.Exported() || m.Pkg() != sp.Pkg || m.Name() == "ServeHTTP" {
					continue
				}
				sig, _ := m.Type().(*types.Signature)
				if !isHTTPHandlerSig(sig) {
					continue
				}
				fn := a.Prog.FuncValue(m)
				if fn == nil || fn.Blocks == nil {
					continue
				}
				tgt := httpTarget{fn: fn, recv: named, obj: m, pkg: sp.Pkg}
				k := keyOf(tgt)
				if _, exists := byKey[k]; !exists {
					byKey[k] = routeInfo{tgt: tgt, method: "POST", pattern: "/"}
				}
			}
		}
	}

	if len(byKey) == 0 {
		return
	}
	jsonHelpers := a.findJSONDecodeHelpers()
	existing := map[string]bool{}
	for _, e := range a.Entries {
		existing[e.Key] = true
	}
	keys := make([]string, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if existing[k] {
			continue
		}
		ri := byKey[k]
		e := &Entry{
			Key:    k,
			Fn:     ri.tgt.fn,
			Recv:   ri.tgt.recv,
			Method: ri.tgt.obj,
			Pkg:    ri.tgt.pkg,
		}
		a.reach(e)
		if len(e.Writes) == 0 {
			continue
		}
		e.HTTP = a.inspectHTTPMeta(e, ri.method, ri.pattern, ri.pathParams, jsonHelpers)
		a.Entries = append(a.Entries, e)
		existing[k] = true
	}
}

// comparedStringConsts returns the non-empty string constants v is compared with (==, !=).
func comparedStringConsts(v ssa.Value) []string {
	var out []string
	refs := v.Referrers()
	if refs == nil {
		return nil
	}
	for _, r := range *refs {
		bo, ok := r.(*ssa.BinOp)
		if !ok || (bo.Op != token.EQL && bo.Op != token.NEQ) {
			continue
		}
		other := bo.X
		if other == v {
			other = bo.Y
		}
		if k, ok := other.(*ssa.Const); ok && k.Value != nil && k.Value.Kind() == constant.String {
			if s := constant.StringVal(k.Value); s != "" {
				out = append(out, s)
			}
		}
	}
	sort.Strings(out)
	return out
}
