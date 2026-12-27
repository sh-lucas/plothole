package plothole

import (
	"fmt"
	"go/constant"
	"go/token"
	"go/types"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"

	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

// codeGen writes Go source that lives inside one target package (pkg) and builds
// receivers, context values and arguments for its entrypoints.
type codeGen struct {
	a              *Analysis
	pkg            *types.Package
	imports        map[string]string // path -> alias
	stack          map[string]bool
	notes          []string
	helpers        map[string]string // exported helper name -> func decl
	helperDB       map[string]bool   // helper returns a DB-wired value
	helperOverride map[string]bool   // helper used a PlotholeNew<Type> hook
	wirePkg        func(*types.Package) *codeGen
	importsSelf    map[*types.Package]bool // memoized pkgImports(p, g.pkg)
	helperNils     map[string][]string     // helper name -> dependencies left nil inside it
	helperStandIns map[string][]string     // helper name -> stubs that answer with zero values inside it
	stubs          map[string]string       // interface -> its generated stub
	standIns       map[string][]string     // entry key -> stubs behind its receiver
	provides       map[string]string       // provider key -> helper that builds it in this package
	full           bool                    // settings get plausible values instead of zero ones
}

func newCodeGen(a *Analysis, pkg *types.Package) *codeGen {
	return &codeGen{
		a:              a,
		pkg:            pkg,
		imports:        map[string]string{},
		stack:          map[string]bool{},
		helpers:        map[string]string{},
		helperDB:       map[string]bool{},
		helperOverride: map[string]bool{},
		importsSelf:    map[*types.Package]bool{},
		helperNils:     map[string][]string{},
		helperStandIns: map[string][]string{},
		stubs:          map[string]string{},
		standIns:       map[string][]string{},
		provides:       map[string]string{},
	}
}

func (g *codeGen) alias(path, name string) string {
	if a, ok := g.imports[path]; ok {
		return a
	}
	used := map[string]bool{}
	for _, a := range g.imports {
		used[a] = true
	}
	a := "zz" + name
	for i := 2; used[a]; i++ {
		a = fmt.Sprintf("zz%s%d", name, i)
	}
	g.imports[path] = a
	return a
}

func (g *codeGen) qual(p *types.Package) string {
	if p == nil || p == g.pkg {
		return ""
	}
	return g.alias(p.Path(), p.Name())
}

func (g *codeGen) typeStr(t types.Type) string { return types.TypeString(t, g.qual) }

// canImport applies Go's internal-package rule (from may import to).
func canImport(from, to string) bool {
	segs := strings.Split(to, "/")
	for i := len(segs) - 1; i >= 0; i-- {
		if segs[i] == "internal" {
			parent := strings.Join(segs[:i], "/")
			return from == parent || strings.HasPrefix(from, parent+"/")
		}
	}
	return true
}

// pkgImports reports whether from directly or transitively imports target.
func pkgImports(from, target *types.Package) bool {
	if from == nil || target == nil {
		return false
	}
	seen := map[*types.Package]bool{}
	var walk func(*types.Package) bool
	walk = func(p *types.Package) bool {
		for _, imp := range p.Imports() {
			if imp == target {
				return true
			}
			if !seen[imp] {
				seen[imp] = true
				if walk(imp) {
					return true
				}
			}
		}
		return false
	}
	return walk(from)
}

func (g *codeGen) pkgOK(p *types.Package) bool {
	if p == nil || p == g.pkg {
		return true
	}
	if p.Name() == "main" || !canImport(g.pkg.Path(), p.Path()) {
		return false
	}
	if imp, ok := g.importsSelf[p]; ok {
		return !imp
	}
	imp := pkgImports(p, g.pkg)
	g.importsSelf[p] = imp
	return !imp
}

func (g *codeGen) objOK(o types.Object) bool {
	if o.Pkg() == nil || o.Pkg() == g.pkg {
		return true
	}
	return o.Exported() && g.pkgOK(o.Pkg())
}

// typeOK says whether t can be written in g.pkg.
func (g *codeGen) typeOK(t types.Type) bool {
	switch t := t.(type) {
	case *types.Basic:
		return t.Kind() != types.UnsafePointer && t.Info()&types.IsUntyped == 0
	case *types.Alias:
		return g.typeOK(types.Unalias(t))
	case *types.Named:
		if !g.objOK(t.Obj()) {
			return false
		}
		if ta := t.TypeArgs(); ta != nil {
			for i := 0; i < ta.Len(); i++ {
				if !g.typeOK(ta.At(i)) {
					return false
				}
			}
		}
		return true
	case *types.Pointer:
		return g.typeOK(t.Elem())
	case *types.Slice:
		return g.typeOK(t.Elem())
	case *types.Array:
		return g.typeOK(t.Elem())
	case *types.Map:
		return g.typeOK(t.Key()) && g.typeOK(t.Elem())
	case *types.Chan:
		return g.typeOK(t.Elem())
	case *types.Signature:
		for _, tp := range []*types.Tuple{t.Params(), t.Results()} {
			for i := 0; i < tp.Len(); i++ {
				if !g.typeOK(tp.At(i).Type()) {
					return false
				}
			}
		}
		return t.TypeParams() == nil
	case *types.Struct:
		for i := 0; i < t.NumFields(); i++ {
			f := t.Field(i)
			if (!f.Exported() && f.Pkg() != g.pkg) || !g.typeOK(f.Type()) {
				return false
			}
		}
		return true
	case *types.Interface:
		for i := 0; i < t.NumMethods(); i++ {
			m := t.Method(i)
			if !m.Exported() && m.Pkg() != g.pkg {
				return false
			}
		}
		return true
	}
	return false
}

func isNamedT(t types.Type, pkg, name string) bool {
	n, ok := types.Unalias(t).(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == pkg && n.Obj().Name() == name
}

const pgxPoolPkg = "github.com/jackc/pgx/v5/pgxpool"

func isSQLDB(t types.Type) bool {
	p, ok := types.Unalias(t).(*types.Pointer)
	return ok && isNamedT(p.Elem(), "database/sql", "DB")
}

func isPgxPool(t types.Type) bool {
	p, ok := types.Unalias(t).(*types.Pointer)
	return ok && isNamedT(p.Elem(), pgxPoolPkg, "Pool")
}

func isError(t types.Type) bool { return types.Identical(t, types.Universe.Lookup("error").Type()) }

// res is a generated expression.
type res struct {
	expr     string
	db       bool // the value holds the database
	nonzero  bool // something meaningful was built (not a zero value)
	override bool // created by an explicit PlotholeNew<Type> hook
	// nils are interfaces inside the value that hold the database in production but could not be
	// built here: calling through them panics, so the entrypoint must not count as wired
	nils []string
	// standIns are generated stubs inside the value that answer with zero values
	standIns []string
}

var safeImpl = regexp.MustCompile(`(?i)(log|noop|nop|fake|mem|stub|null|discard|dummy|test)`)

func (g *codeGen) sqlDBType() types.Type {
	for _, pk := range g.a.Prog.AllPackages() {
		if pk.Pkg.Path() == "database/sql" {
			if o := pk.Pkg.Scope().Lookup("DB"); o != nil {
				return types.NewPointer(o.Type())
			}
		}
	}
	return nil
}

func (g *codeGen) pgxPoolType() types.Type {
	for _, pk := range g.a.Prog.AllPackages() {
		if pk.Pkg.Path() == pgxPoolPkg {
			if o := pk.Pkg.Scope().Lookup("Pool"); o != nil {
				return types.NewPointer(o.Type())
			}
		}
	}
	return nil
}

func isPgxHandle(t types.Type) bool {
	t = types.Unalias(t)
	if isNamedT(t, "github.com/jackc/pgx/v5", "Tx") {
		return true
	}
	if p, ok := t.(*types.Pointer); ok {
		return isNamedT(p.Elem(), pgxPoolPkg, "Pool") ||
			isNamedT(p.Elem(), pgxPoolPkg, "Conn") ||
			isNamedT(p.Elem(), "github.com/jackc/pgx/v5", "Conn")
	}
	return false
}

func (g *codeGen) isDBParamType(t types.Type) bool {
	t = types.Unalias(t)
	if isSQLDB(t) || isPgxHandle(t) {
		return true
	}
	if u, ok := t.Underlying().(*types.Interface); ok && u.NumMethods() > 0 {
		if dbT := g.sqlDBType(); dbT != nil && types.Implements(dbT, u) {
			return true
		}
		if pgT := g.pgxPoolType(); pgT != nil && types.Implements(pgT, u) {
			return true
		}
	}
	return false
}

// typeHasDB reports whether t is a database handle, DB interface, or struct (or pointer to struct)
// that directly or transitively holds a database field.
func (g *codeGen) typeHasDB(t types.Type, seen map[string]bool) bool {
	t = types.Unalias(t)
	if g.isDBParamType(t) {
		return true
	}
	if u, ok := t.Underlying().(*types.Interface); ok && u.NumMethods() > 0 {
		for _, gn := range g.a.genNamed {
			if types.Implements(gn, u) || types.Implements(types.NewPointer(gn), u) {
				return true
			}
		}
	}
	if p, ok := t.(*types.Pointer); ok {
		return g.typeHasDB(p.Elem(), seen)
	}
	if n, ok := t.(*types.Named); ok {
		key := types.TypeString(n, nil)
		if seen[key] {
			return false
		}
		seen[key] = true
		if st, ok := n.Underlying().(*types.Struct); ok {
			for i := 0; i < st.NumFields(); i++ {
				if g.typeHasDB(st.Field(i).Type(), seen) {
					return true
				}
			}
		}
		return false
	}
	if st, ok := t.(*types.Struct); ok {
		for i := 0; i < st.NumFields(); i++ {
			if g.typeHasDB(st.Field(i).Type(), seen) {
				return true
			}
		}
	}
	return false
}

// resolve builds a value of type t for service wiring (receivers and their collaborators).
func (g *codeGen) resolve(t types.Type, depth int) (res, bool) {
	t = types.Unalias(t)
	if isSQLDB(t) {
		return res{expr: "db", db: true, nonzero: true}, true
	}
	if isPgxPool(t) {
		return res{expr: "pg.(*" + g.alias(pgxPoolPkg, "pgxpool") + ".Pool)", db: true, nonzero: true}, true
	}
	if isContext(t) {
		return res{expr: "ctx", nonzero: true}, true
	}
	if p, ok := t.(*types.Pointer); ok && isNamedT(p.Elem(), "time", "Location") {
		return res{expr: g.alias("time", "time") + ".Local", nonzero: true}, true
	}
	if depth > 6 || !g.typeOK(t) {
		return res{}, false
	}
	key := types.TypeString(t, nil)
	if g.stack[key] {
		return res{}, false
	}
	g.stack[key] = true
	defer delete(g.stack, key)
	if s := g.setting(t); g.full && s != "" {
		return res{expr: s, nonzero: true}, true
	}
	switch u := t.Underlying().(type) {
	case *types.Interface:
		if isError(t) {
			return res{expr: "nil"}, true
		}
		if isNamedT(t, "io", "Reader") { // a source of random bytes, or a body to read to its end
			return res{expr: g.alias("io", "io") + ".LimitReader(" + g.alias("crypto/rand", "rand") + ".Reader, 1<<16)", nonzero: true}, true
		}
		if dbT := g.sqlDBType(); dbT != nil && types.Implements(dbT, u) && u.NumMethods() > 0 {
			return res{expr: "db", db: true, nonzero: true}, true
		}
		if pgT := g.pgxPoolType(); pgT != nil && types.Implements(pgT, u) && u.NumMethods() > 0 {
			return res{expr: "pg.(*" + g.alias(pgxPoolPkg, "pgxpool") + ".Pool)", db: true, nonzero: true}, true
		}
		if u.NumMethods() == 0 {
			return res{expr: "nil"}, true
		}
		// an implementation that needs no error-returning constructor, safest names first
		for _, c := range g.implementers(u) {
			if r, ok := g.resolve(c, depth+1); ok && r.expr != "nil" && !strings.Contains(r.expr, ".First(") {
				r.nonzero = true
				return r, true
			}
		}
		for _, c := range g.implementers(u) {
			if r, ok := g.resolve(c, depth+1); ok && r.nonzero {
				return r, true
			}
		}
		if r, ok := g.provided(t, u, depth); ok {
			return r, true
		}
		if other := g.beingBuilt(u); other != "" {
			// two services that hold each other are joined after construction in production
			short := types.TypeString(t, func(p *types.Package) string { return p.Name() })
			note := fmt.Sprintf("while building %s, a dependency that needs it back gets a nil %s (define PlotholeNew%s to join them)", other, short, other)
			if !slices.Contains(g.notes, note) {
				g.notes = append(g.notes, note)
			}
			return res{expr: "nil", standIns: []string{"nil " + short}}, true
		}
		if g.implementedWithDB(u) {
			return res{expr: "nil", nils: []string{types.TypeString(t, func(p *types.Package) string { return p.Name() })}}, true
		}
		if r, ok := g.stub(t, u); ok {
			return r, true
		}
		return res{expr: "nil"}, true
	case *types.Signature:
		return g.funcStub(u), true
	case *types.Map:
		return res{expr: g.typeStr(t) + "{}", nonzero: true}, true
	case *types.Pointer:
		if n, ok := types.Unalias(u.Elem()).(*types.Named); ok {
			if _, isStruct := n.Underlying().(*types.Struct); isStruct {
				if r, ok := g.construct(n, true, depth); ok {
					return r, true
				}
				if g.hasUnexportedDBField(n) {
					if r, ok := g.wireCrossPkg(n, true, depth); ok {
						return r, true
					}
					return res{}, false
				}
				if r, ok := g.literal(n, depth); ok {
					r.expr = "&" + r.expr
					return r, true
				}
				if g.typeHasDB(n, map[string]bool{}) {
					return res{}, false
				}
			}
		}
		return res{expr: "nil"}, true
	case *types.Struct:
		if n, ok := t.(*types.Named); ok {
			if r, ok := g.construct(n, false, depth); ok {
				return r, true
			}
			if g.hasUnexportedDBField(n) {
				if r, ok := g.wireCrossPkg(n, false, depth); ok {
					return r, true
				}
				return res{}, false
			}
			return g.literal(n, depth)
		}
		return res{expr: g.typeStr(t) + "{}"}, true
	}
	return res{expr: "*new(" + g.typeStr(t) + ")"}, true
}

// setting is a plausible value for something a constructor may insist on: a secret long enough, a
// limit above zero. Empty when t is not that kind of thing.
func (g *codeGen) setting(t types.Type) string {
	if isNamedT(t, "time", "Duration") {
		return g.alias("time", "time") + ".Hour"
	}
	switch u := t.Underlying().(type) {
	case *types.Basic:
		switch {
		case u.Info()&types.IsString != 0:
			return g.typeStr(t) + `("plothole-plothole-plothole-plothole")`
		case u.Info()&types.IsNumeric != 0 && u.Info()&types.IsComplex == 0:
			return g.typeStr(t) + "(100)"
		}
	case *types.Slice:
		if b, ok := u.Elem().Underlying().(*types.Basic); ok && b.Kind() == types.Byte {
			return g.typeStr(t) + `("plothole-plothole-plothole-plothole")`
		}
	}
	return ""
}

// built is a component of the module made by its own constructor, for a field the literal of its
// owner would leave nil: a rate limiter, a clock, a cache.
func (g *codeGen) built(t types.Type, depth int) (res, bool) {
	p, ok := types.Unalias(t).(*types.Pointer)
	if !ok {
		return res{}, false
	}
	n, ok := types.Unalias(p.Elem()).(*types.Named)
	if !ok || n.Obj().Pkg() == nil || !strings.HasPrefix(n.Obj().Pkg().Path()+"/", g.a.P.ModulePath+"/") {
		return res{}, false
	}
	key := types.TypeString(t, nil)
	if g.stack[key] {
		return res{}, false
	}
	g.stack[key] = true
	defer delete(g.stack, key)
	was := g.full
	g.full = true
	defer func() { g.full = was }()
	r, ok := g.construct(n, true, depth)
	return r, ok && len(r.nils) == 0
}

// implementers lists module and sqlc-generated types (value or pointer) implementing iface, safest first.
func (g *codeGen) implementers(iface *types.Interface) []types.Type {
	type cand struct {
		t    types.Type
		safe bool
		gen  bool
		used bool // holds the database and the program itself uses it as iface
		name string
	}
	var cs []cand
	add := func(list []*types.Named, isGen bool) {
		for _, n := range list {
			if n.TypeParams() != nil || !g.objOK(n.Obj()) {
				continue
			}
			for _, t := range []types.Type{n, types.NewPointer(n)} {
				if types.Implements(t, iface) {
					cs = append(cs, cand{t, safeImpl.MatchString(n.Obj().Name()), isGen, g.a.usedAs(n, iface) && g.typeHasDB(n, map[string]bool{}), n.Obj().Pkg().Path() + "." + n.Obj().Name()})
					break
				}
			}
		}
	}
	add(g.a.genNamed, true)
	add(g.a.modNamed, false)
	sort.SliceStable(cs, func(i, j int) bool {
		if cs[i].gen != cs[j].gen {
			return !cs[i].gen // prefer module implementations over sqlc-generated types
		}
		if cs[i].used != cs[j].used {
			return cs[i].used
		}
		if cs[i].safe != cs[j].safe {
			return cs[i].safe
		}
		return cs[i].name < cs[j].name
	})
	out := make([]types.Type, len(cs))
	for i, c := range cs {
		out[i] = c.t
	}
	return out
}

func (g *codeGen) funcStub(sig *types.Signature) res {
	if sig.Params().Len() == 0 && sig.Results().Len() == 1 && isNamedT(sig.Results().At(0).Type(), "time", "Time") {
		timePkg := g.alias("time", "time")
		reg := g.alias(g.regPath(), "plothole")
		return res{expr: fmt.Sprintf("func() %s.Time { return %s.Now(ctx) }", timePkg, reg), nonzero: true}
	}
	var ps, rs, zs []string
	for i := 0; i < sig.Params().Len(); i++ {
		pt := sig.Params().At(i).Type()
		s := g.typeStr(pt)
		if sig.Variadic() && i == sig.Params().Len()-1 {
			s = "..." + g.typeStr(pt.(*types.Slice).Elem())
		}
		ps = append(ps, "_ "+s)
	}
	for i := 0; i < sig.Results().Len(); i++ {
		s := g.typeStr(sig.Results().At(i).Type())
		rs = append(rs, s)
		zs = append(zs, "*new("+s+")")
	}
	out := "func(" + strings.Join(ps, ", ") + ")"
	switch len(rs) {
	case 0:
		out += " {}"
	case 1:
		out += " " + rs[0] + " { return " + zs[0] + " }"
	default:
		out += " (" + strings.Join(rs, ", ") + ") { return " + strings.Join(zs, ", ") + " }"
	}
	return res{expr: out, nonzero: true}
}

// construct calls a constructor of n from its package: results (n|*n) or (n|*n, error).
func (g *codeGen) construct(n *types.Named, wantPtr bool, depth int) (res, bool) {
	pkg := n.Obj().Pkg()
	if pkg == nil || !g.pkgOK(pkg) {
		return res{}, false
	}
	type cand struct {
		f          *types.Func
		ptr        bool
		hasErr     bool
		hasDB      bool
		isOverride bool
	}
	overrideName := "PlotholeNew" + n.Obj().Name()
	var cs []cand
	for _, name := range pkg.Scope().Names() {
		f, ok := pkg.Scope().Lookup(name).(*types.Func)
		if !ok || !g.objOK(f) {
			continue
		}
		sig := f.Type().(*types.Signature)
		if sig.TypeParams() != nil || sig.Results().Len() == 0 || sig.Results().Len() > 2 {
			continue
		}
		if sig.Results().Len() == 2 && !isError(sig.Results().At(1).Type()) {
			continue
		}
		r0 := types.Unalias(sig.Results().At(0).Type())
		ptr := false
		if p, ok := r0.(*types.Pointer); ok {
			r0, ptr = types.Unalias(p.Elem()), true
		}
		if !types.Identical(r0, n) || (ptr && !wantPtr) {
			continue
		}
		c := cand{f: f, ptr: ptr, hasErr: sig.Results().Len() == 2, isOverride: f.Name() == overrideName}
		for i := 0; i < sig.Params().Len(); i++ {
			if g.isDBParamType(sig.Params().At(i).Type()) {
				c.hasDB = true
			}
		}
		cs = append(cs, c)
	}
	sort.SliceStable(cs, func(i, j int) bool {
		if cs[i].isOverride != cs[j].isOverride {
			return cs[i].isOverride
		}
		if cs[i].hasDB != cs[j].hasDB {
			return cs[i].hasDB
		}
		pi, pj := cs[i].f.Type().(*types.Signature).Params().Len(), cs[j].f.Type().(*types.Signature).Params().Len()
		if pi != pj {
			return pi < pj
		}
		return cs[i].f.Name() < cs[j].f.Name()
	})
	needsDB := g.typeHasDB(n, map[string]bool{})
	for _, c := range cs {
		sig := c.f.Type().(*types.Signature)
		var args []string
		r := res{nonzero: true, override: c.isOverride}
		ok := true
		for i := 0; i < sig.Params().Len(); i++ {
			if sig.Variadic() && i == sig.Params().Len()-1 {
				break
			}
			pr, pok := g.resolve(sig.Params().At(i).Type(), depth+1)
			if !pok {
				ok = false
				break
			}
			r.db = r.db || pr.db
			r.override = r.override || pr.override
			r.nils = append(r.nils, pr.nils...)
			r.standIns = append(r.standIns, pr.standIns...)
			args = append(args, pr.expr)
		}
		if !ok {
			continue
		}
		// Security rule: never call a constructor that does not accept a controlled DB handle
		// (e.g., store.Open(ctx, dsn)) for a struct that owns DB fields, unless it is an
		// explicit PlotholeNew<Type> hook. Falling through lets literal() inject the DB field.
		if !c.isOverride && !r.db && needsDB {
			continue
		}
		name := g.qual(pkg)
		if name != "" {
			name += "."
		}
		name += c.f.Name()
		call := name + "(" + strings.Join(args, ", ") + ")"
		if c.hasErr {
			// it may refuse empty settings: offer it plausible ones then
			tries := []string{call}
			if !g.full {
				g.full = true
				var again []string
				for i := range args {
					pr, pok := g.resolve(sig.Params().At(i).Type(), depth+1)
					if !pok {
						break
					}
					again = append(again, pr.expr)
				}
				g.full = false
				if full := name + "(" + strings.Join(again, ", ") + ")"; len(again) == len(args) && full != call {
					tries = append(tries, full)
				}
			}
			rt := g.typeStr(sig.Results().At(0).Type())
			for i, t := range tries {
				tries[i] = "func() (" + rt + ", error) { return " + t + " }"
			}
			call = fmt.Sprintf("%s.First(%q, %s)", g.alias(g.regPath(), "plothole"), pkg.Name()+"."+c.f.Name(), strings.Join(tries, ", "))
		}
		if wantPtr && !c.ptr {
			call = g.alias(g.regPath(), "plothole") + ".Ptr(" + call + ")"
		}
		r.expr = call
		return r, true
	}
	return res{}, false
}

func (g *codeGen) regPath() string { return g.a.P.ModulePath + "/zzplothole" }

// fieldNeedsDB reports whether a struct field holds a required DB handle (excluding optional
// per-call transaction handles like pgx.Tx that are legitimately nil at construction time).
func (g *codeGen) fieldNeedsDB(t types.Type) bool {
	u := types.Unalias(t)
	if isNamedT(u, "github.com/jackc/pgx/v5", "Tx") {
		return false
	}
	return g.typeHasDB(t, map[string]bool{})
}

func (g *codeGen) hasUnexportedDBField(n *types.Named) bool {
	if n.Obj().Pkg() == nil || n.Obj().Pkg() == g.pkg {
		return false
	}
	st, ok := n.Underlying().(*types.Struct)
	if !ok {
		return false
	}
	for i := 0; i < st.NumFields(); i++ {
		f := st.Field(i)
		if !f.Exported() && g.fieldNeedsDB(f.Type()) {
			return true
		}
	}
	return false
}

// wireCrossPkg generates an exported factory PlotholeWire<Type>(ctx, db, pg) *<Type> in n's own
// package (when n belongs to the target module) so unexported DB fields are wired cleanly from
// inside n's package without creating an import cycle.
func (g *codeGen) wireCrossPkg(n *types.Named, wantPtr bool, depth int) (res, bool) {
	pkg := n.Obj().Pkg()
	if pkg == nil || pkg == g.pkg || !g.objOK(n.Obj()) {
		return res{}, false
	}
	tg, helper, ok := g.wireHelper(n, depth)
	if !ok || (!tg.helperDB[helper] && !tg.helperOverride[helper]) {
		return res{}, false
	}
	call := fmt.Sprintf("%s.%s(ctx, db, pg)", g.qual(pkg), helper)
	if !wantPtr {
		call = "*" + call
	}
	return res{
		expr:     call,
		db:       tg.helperDB[helper],
		nonzero:  true,
		override: tg.helperOverride[helper],
		nils:     tg.helperNils[helper],
		standIns: tg.helperStandIns[helper],
	}, true
}

// wireHelper makes sure n's package has a generated factory for n and returns its name.
func (g *codeGen) wireHelper(n *types.Named, depth int) (*codeGen, string, bool) {
	pkg := n.Obj().Pkg()
	if pkg == nil || g.wirePkg == nil || n.TypeArgs() != nil {
		return nil, "", false
	}
	tg := g.wirePkg(pkg)
	if tg == nil {
		return nil, "", false
	}
	helperName := "PlotholeWire" + n.Obj().Name()
	if pkg.Scope().Lookup(helperName) != nil {
		for i := 1; ; i++ {
			cand := fmt.Sprintf("PlotholeWire%s_%d", n.Obj().Name(), i)
			if pkg.Scope().Lookup(cand) == nil {
				helperName = cand
				break
			}
		}
	}
	if _, ok := tg.helpers[helperName]; ok {
		return tg, helperName, true
	}
	key := types.TypeString(n, nil)
	if tg.stack[key] {
		return nil, "", false
	}
	tg.stack[key] = true
	defer delete(tg.stack, key)

	tr, ok := tg.construct(n, true, depth+1)
	if !ok {
		if _, isStruct := n.Underlying().(*types.Struct); isStruct {
			if lr, lok := tg.literal(n, depth+1); lok {
				lr.expr = "&" + lr.expr
				tr, ok = lr, true
			}
		}
	}
	if !ok || (!tr.db && !tr.override && tg.typeHasDB(n, map[string]bool{})) {
		return nil, "", false
	}
	ctxPkg := tg.alias("context", "context")
	sqlPkg := tg.alias("database/sql", "sql")
	tg.helpers[helperName] = fmt.Sprintf("func %s(ctx %s.Context, db *%s.DB, pg any) *%s {\n\treturn %s\n}\n",
		helperName, ctxPkg, sqlPkg, n.Obj().Name(), tr.expr)
	tg.helperDB[helperName] = tr.db
	tg.helperOverride[helperName] = tr.override
	tg.helperNils[helperName] = tr.nils
	tg.helperStandIns[helperName] = tr.standIns
	return tg, helperName, true
}

// moduleImplementers lists the module's own types that implement iface, importable from g.pkg or
// not, those that need the database first.
func (g *codeGen) moduleImplementers(iface *types.Interface) (withDB, plain []*types.Named) {
	for _, n := range g.a.modNamed {
		if n.TypeParams() != nil || n.Obj().Pkg() == nil {
			continue
		}
		if _, isIface := n.Underlying().(*types.Interface); isIface {
			continue
		}
		if !types.Implements(n, iface) && !types.Implements(types.NewPointer(n), iface) {
			continue
		}
		if g.typeHasDB(n, map[string]bool{}) {
			withDB = append(withDB, n)
		} else {
			plain = append(plain, n)
		}
	}
	// Of the types that hold the database, the one the program itself uses. Of the others, first
	// the ones that look harmless: production's may send mail. modNamed is sorted by name.
	sort.SliceStable(withDB, func(i, j int) bool { return g.a.usedAs(withDB[i], iface) && !g.a.usedAs(withDB[j], iface) })
	sort.SliceStable(plain, func(i, j int) bool {
		return safeImpl.MatchString(plain[i].Obj().Name()) && !safeImpl.MatchString(plain[j].Obj().Name())
	})
	return withDB, plain
}

func (g *codeGen) implementedWithDB(iface *types.Interface) bool {
	withDB, _ := g.moduleImplementers(iface)
	return len(withDB) > 0
}

// beingBuilt names the module type under construction, here or in another package, that
// implements iface.
func (g *codeGen) beingBuilt(iface *types.Interface) string {
	withDB, plain := g.moduleImplementers(iface)
	for _, n := range append(withDB, plain...) {
		gens := []*codeGen{g}
		if g.wirePkg != nil && n.Obj().Pkg() != g.pkg {
			if tg := g.wirePkg(n.Obj().Pkg()); tg != nil {
				gens = append(gens, tg)
			}
		}
		for _, x := range gens {
			if x.stack[types.TypeString(n, nil)] || x.stack[types.TypeString(types.NewPointer(n), nil)] {
				return n.Obj().Name()
			}
		}
	}
	return ""
}

// provided wires an interface whose implementation g.pkg cannot import, usually because the
// implementation's package imports g.pkg (ports and adapters: app declares the store interface,
// postgres implements it with app's types). The implementation registers a factory from its own
// package and g.pkg asks the registry for it at run time, so no import cycle is needed.
func (g *codeGen) provided(t types.Type, iface *types.Interface, depth int) (res, bool) {
	if !g.typeOK(t) {
		return res{}, false
	}
	withDB, plain := g.moduleImplementers(iface)
	for _, n := range append(withDB, plain...) {
		if g.objOK(n.Obj()) {
			continue // importable: resolve already tried it
		}
		tg, helper, ok := g.wireHelper(n, depth)
		if !ok {
			continue
		}
		key := n.Obj().Pkg().Path() + "." + n.Obj().Name()
		tg.provides[key] = helper
		return res{
			expr:     fmt.Sprintf("%s.Provide[%s](ctx, db, pg, %q)", g.alias(g.regPath(), "plothole"), g.typeStr(t), key),
			db:       tg.helperDB[helper],
			nonzero:  true,
			override: tg.helperOverride[helper],
			nils:     tg.helperNils[helper],
			standIns: tg.helperStandIns[helper],
		}, true
	}
	return res{}, false
}

// stub generates a do-nothing implementation of an interface the module only implements outside
// itself (a mail or storage client): calls succeed and return zero values.
func (g *codeGen) stub(t types.Type, iface *types.Interface) (res, bool) {
	n, ok := t.(*types.Named)
	if !ok || n.TypeArgs() != nil || iface.NumMethods() == 0 || !iface.IsMethodSet() || !g.typeOK(t) {
		return res{}, false
	}
	key, short := types.TypeString(t, nil), types.TypeString(t, func(p *types.Package) string { return p.Name() })
	var standIns []string
	for i := 0; i < iface.NumMethods(); i++ {
		m := iface.Method(i)
		if !m.Exported() && m.Pkg() != g.pkg {
			return res{}, false // nobody outside that package can implement it
		}
		if rs := m.Type().(*types.Signature).Results(); rs.Len() > 1 || rs.Len() == 1 && !isError(rs.At(0).Type()) {
			standIns = []string{short} // its answers can change what the code under check does
		}
	}
	if name, ok := g.stubs[key]; ok {
		return res{expr: name + "{}", nonzero: true, standIns: standIns}, true
	}
	var b strings.Builder
	base := "plotholeStub" + n.Obj().Name()
	name := base
	for i := 2; g.helpers[name] != ""; i++ {
		name = fmt.Sprintf("%s%d", base, i)
	}
	fmt.Fprintf(&b, "type %s struct{}\n", name)
	for i := 0; i < iface.NumMethods(); i++ {
		m := iface.Method(i)
		sig := m.Type().(*types.Signature)
		if !g.typeOK(sig) {
			return res{}, false
		}
		var ps, rs, zs []string
		for j := 0; j < sig.Params().Len(); j++ {
			pt := sig.Params().At(j).Type()
			if sig.Variadic() && j == sig.Params().Len()-1 {
				ps = append(ps, "_ ..."+g.typeStr(pt.(*types.Slice).Elem()))
				continue
			}
			ps = append(ps, "_ "+g.typeStr(pt))
		}
		for j := 0; j < sig.Results().Len(); j++ {
			rt := sig.Results().At(j).Type()
			rs = append(rs, g.typeStr(rt))
			zero := "*new(" + g.typeStr(rt) + ")"
			if p, ok := types.Unalias(rt).(*types.Pointer); ok {
				zero = "new(" + g.typeStr(p.Elem()) + ")"
			}
			zs = append(zs, zero)
		}
		if m.Name() == "Read" && len(zs) == 2 && isError(sig.Results().At(1).Type()) {
			zs[1] = g.alias("io", "io") + ".EOF" // (0, nil) would make a reader loop forever
		}
		fmt.Fprintf(&b, "\nfunc (%s) %s(%s)", name, m.Name(), strings.Join(ps, ", "))
		if len(rs) > 0 {
			fmt.Fprintf(&b, " (%s) { return %s }\n", strings.Join(rs, ", "), strings.Join(zs, ", "))
		} else {
			b.WriteString(" {}\n")
		}
	}
	g.helpers[name] = b.String()
	g.stubs[key] = name
	g.notes = append(g.notes, short+" has no implementation in the module: stubbed, its calls succeed and return zero values")
	return res{expr: name + "{}", nonzero: true, standIns: standIns}, true
}

// literal builds n{...} filling the fields that matter for wiring.
func (g *codeGen) literal(n *types.Named, depth int) (res, bool) {
	st := n.Underlying().(*types.Struct)
	r := res{}
	var fields []string
	for i := 0; i < st.NumFields(); i++ {
		f := st.Field(i)
		if g.fieldNeedsDB(f.Type()) {
			if !f.Exported() && n.Obj().Pkg() != g.pkg {
				return res{}, false
			}
			fr, ok := g.resolve(f.Type(), depth+1)
			if !ok || (!fr.db && !fr.override) {
				return res{}, false
			}
			r.db = r.db || fr.db
			r.override = r.override || fr.override
			r.nils = append(r.nils, fr.nils...)
			r.standIns = append(r.standIns, fr.standIns...)
			fields = append(fields, f.Name()+": "+fr.expr)
			continue
		}
		if !f.Exported() && n.Obj().Pkg() != g.pkg {
			continue
		}
		if f.Embedded() && !f.Exported() && n.Obj().Pkg() != g.pkg {
			continue
		}
		made, isMade := g.built(f.Type(), depth+1)
		fr, ok := made, isMade
		if !isMade {
			fr, ok = g.resolve(f.Type(), depth+1)
		}
		if ok {
			r.nils = append(r.nils, fr.nils...)
			r.standIns = append(r.standIns, fr.standIns...)
		}
		if !ok || !fr.nonzero {
			continue
		}
		ft := types.Unalias(f.Type())
		fill := fr.db || isMade || g.full
		switch ft.Underlying().(type) {
		case *types.Interface, *types.Signature, *types.Map:
			fill = true
		case *types.Struct:
			fill = true
		case *types.Pointer:
			if isNamedT(ft.(*types.Pointer).Elem(), "time", "Location") {
				fill = true
			}
		}
		if !fill {
			continue
		}
		r.db = r.db || fr.db
		r.override = r.override || fr.override
		fields = append(fields, f.Name()+": "+fr.expr)
	}
	r.nonzero = len(fields) > 0 || st.NumFields() == 0
	r.expr = g.typeStr(n) + "{" + strings.Join(fields, ", ") + "}"
	return r, true
}

// value builds a plausible non-zero value for context data (who is calling, etc.).
func (g *codeGen) value(t types.Type, depth int) (string, bool) {
	t = types.Unalias(t)
	if depth > 4 || !g.typeOK(t) {
		return "", false
	}
	if n, ok := t.(*types.Named); ok {
		if b, ok := n.Underlying().(*types.Basic); ok && b.Info()&types.IsString != 0 {
			if cs := namedConsts(n); len(cs) > 0 {
				return g.constExpr(cs[0]), true
			}
		}
	}
	switch u := t.Underlying().(type) {
	case *types.Basic:
		switch {
		case u.Info()&types.IsInteger != 0:
			return g.typeStr(t) + "(1)", true
		case u.Info()&types.IsString != 0:
			return "*new(" + g.typeStr(t) + ")", true
		}
		return "*new(" + g.typeStr(t) + ")", true
	case *types.Pointer:
		v, ok := g.value(u.Elem(), depth+1)
		if !ok {
			return "nil", true
		}
		return g.alias(g.regPath(), "plothole") + ".Ptr(" + v + ")", true
	case *types.Struct:
		var fields []string
		for i := 0; i < u.NumFields(); i++ {
			f := u.Field(i)
			if !f.Exported() && f.Pkg() != g.pkg {
				continue
			}
			v, ok := g.value(f.Type(), depth+1)
			if !ok || strings.HasPrefix(v, "*new(") || v == "nil" {
				continue
			}
			fields = append(fields, f.Name()+": "+v)
		}
		return g.typeStr(t) + "{" + strings.Join(fields, ", ") + "}", true
	}
	return "*new(" + g.typeStr(t) + ")", true
}

func (g *codeGen) constExpr(c *types.Const) string {
	q := g.qual(c.Pkg())
	if q != "" {
		return q + "." + c.Name()
	}
	return c.Name()
}

// namedConsts lists the package constants of exactly type n, in declaration order.
func namedConsts(n *types.Named) []*types.Const {
	pkg := n.Obj().Pkg()
	if pkg == nil {
		return nil
	}
	var out []*types.Const
	for _, name := range pkg.Scope().Names() {
		if c, ok := pkg.Scope().Lookup(name).(*types.Const); ok && types.Identical(c.Type(), n) {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Pos() < out[j].Pos() })
	return out
}

// ctxKey is a context key the module reads: ctx.Value(Key).(T).
type ctxKey struct {
	Pkg   *types.Package
	Key   types.Type
	Const constant.Value
	T     types.Type
	Pos   string
	Fns   []*ssa.Function // the functions that read it
}

// ctxKeys finds ctx.Value(k).(T) in module code where k is a constant of a module type.
func (a *Analysis) ctxKeys() []ctxKey {
	seen := map[string]int{} // id -> index in out
	var out []ctxKey
	for fn := range ssautil.AllFunctions(a.Prog) {
		if !a.isModFn(fn) {
			continue
		}
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				call, ok := ins.(*ssa.Call)
				if !ok || !call.Call.IsInvoke() || call.Call.Method.Name() != "Value" || !isContext(call.Call.Value.Type()) || len(call.Call.Args) != 1 {
					continue
				}
				mi, ok := call.Call.Args[0].(*ssa.MakeInterface)
				if !ok {
					continue
				}
				k, ok := mi.X.(*ssa.Const)
				if !ok {
					continue
				}
				kn, ok := types.Unalias(k.Type()).(*types.Named)
				if !ok || kn.Obj().Pkg() == nil {
					continue
				}
				kp := kn.Obj().Pkg().Path()
				if kp != a.P.ModulePath && !strings.HasPrefix(kp, a.P.ModulePath+"/") {
					continue
				}
				refs := call.Referrers()
				if refs == nil {
					continue
				}
				for _, ref := range *refs {
					ta, ok := ref.(*ssa.TypeAssert)
					if !ok {
						continue
					}
					id := types.TypeString(kn, nil) + "|" + k.String() + "|" + types.TypeString(ta.AssertedType, nil)
					if i, ok := seen[id]; ok {
						if !slices.Contains(out[i].Fns, fn) {
							out[i].Fns = append(out[i].Fns, fn)
						}
						if p := a.pos(call.Pos()); p < out[i].Pos {
							out[i].Pos = p
						}
						continue
					}
					seen[id] = len(out)
					out = append(out, ctxKey{Pkg: kn.Obj().Pkg(), Key: kn, Const: k.Value, T: ta.AssertedType, Pos: a.pos(call.Pos()), Fns: []*ssa.Function{fn}})
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Pos < out[j].Pos })
	return out
}

func (g *codeGen) keyExpr(k ctxKey) (string, bool) {
	if !g.typeOK(k.Key) {
		return "", false
	}
	if _, ok := k.Key.Underlying().(*types.Struct); ok {
		return g.typeStr(k.Key) + "{}", true
	}
	if k.Const == nil {
		return "*new(" + g.typeStr(k.Key) + ")", true
	}
	return g.typeStr(k.Key) + "(" + k.Const.ExactString() + ")", true
}

// entryWrapper is the registration of one entrypoint (method on a receiver, package-level function,
// or net/http HandlerFunc).
func (g *codeGen) entryWrapper(e *Entry) (string, error) {
	if e.HTTP != nil {
		return g.httpEntryWrapper(e)
	}
	sig := e.Method.Type().(*types.Signature)
	reg := g.alias(g.regPath(), "plothole")
	var rr res
	if e.Recv != nil {
		var ok bool
		rr, ok = g.resolve(types.NewPointer(e.Recv), 0)
		if !ok || rr.expr == "nil" {
			return "", fmt.Errorf("cannot build receiver %s", e.Recv.Obj().Name())
		}
		if !rr.db && !rr.override && g.typeHasDB(e.Recv, map[string]bool{}) {
			return "", fmt.Errorf("receiver %s wired without database handle (define PlotholeNew%s to override)", e.Recv.Obj().Name(), e.Recv.Obj().Name())
		}
		if err := g.nilDepsErr(e, rr); err != nil {
			return "", err
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\t%s.Register(%q, func(ctx %s.Context, db *%s.DB, pg any, args []%s.RawMessage) error {\n",
		reg, e.Key, g.alias("context", "context"), g.alias("database/sql", "sql"), g.alias("encoding/json", "json"))
	var call []string
	argIdx := 0
	usedDB := false
	for i := 0; i < sig.Params().Len(); i++ {
		pt := sig.Params().At(i).Type()
		if i == 0 && isContext(pt) {
			call = append(call, reg+".Ctx(ctx, db, pg)")
			continue
		}
		if e.Recv == nil && g.isInjectedPkgFuncParam(pt) {
			pr, ok := g.resolve(pt, 0)
			if !ok || !pr.db {
				return "", fmt.Errorf("param %d (%s) cannot be wired with database handle", i, pt)
			}
			usedDB = true
			call = append(call, pr.expr)
			continue
		}
		if !g.typeOK(pt) {
			return "", fmt.Errorf("param %d type %s not expressible", i, pt)
		}
		v := fmt.Sprintf("a%d", i)
		ts := g.typeStr(pt)
		if sig.Variadic() && i == sig.Params().Len()-1 {
			fmt.Fprintf(&b, "\t\tvar %s %s\n", v, ts)
			v += "..."
		} else {
			fmt.Fprintf(&b, "\t\tvar %s %s\n", v, ts)
		}
		fmt.Fprintf(&b, "\t\tif err := %s.Decode(args, %d, &a%d); err != nil {\n\t\t\treturn err\n\t\t}\n", reg, argIdx, i)
		if st, ok := derefStruct(pt); ok && hasValidateTags(st, 0) {
			fmt.Fprintf(&b, "\t\tif err := %s.Validate(&a%d); err != nil {\n\t\t\treturn err\n\t\t}\n", reg, i)
		}
		argIdx++
		call = append(call, v)
	}
	if e.Recv == nil && !usedDB {
		return "", fmt.Errorf("package function %s does not accept a database handle", e.Method.Name())
	}
	var inv string
	if e.Recv != nil {
		fmt.Fprintf(&b, "\t\trecv := %s\n", rr.expr)
		inv = fmt.Sprintf("recv.%s(%s)", e.Method.Name(), strings.Join(call, ", "))
	} else {
		inv = fmt.Sprintf("%s(%s)", e.Method.Name(), strings.Join(call, ", "))
	}
	if sig.Results().Len() == 0 {
		fmt.Fprintf(&b, "\t\t%s\n\t\treturn nil\n", inv)
	} else {
		fmt.Fprintf(&b, "\t\treturn %s.Result(%s)\n", reg, inv)
	}
	b.WriteString("\t})\n")
	return b.String(), nil
}

// nilDepsErr refuses a receiver with a database-backed dependency left nil: its calls would panic
// and the entrypoint would look exercised.
func (g *codeGen) nilDepsErr(e *Entry, r res) error {
	g.standIns[e.Key] = r.standIns
	if len(r.nils) == 0 {
		return nil
	}
	return fmt.Errorf("dependency %s of %s could not be built (define PlotholeNew%s to wire it)", r.nils[0], e.Recv.Obj().Name(), e.Recv.Obj().Name())
}

func derefStruct(t types.Type) (*types.Struct, bool) {
	t = types.Unalias(t)
	if p, ok := t.Underlying().(*types.Pointer); ok {
		t = types.Unalias(p.Elem())
	}
	st, ok := t.Underlying().(*types.Struct)
	return st, ok
}

// hasValidateTags reports whether st, or a struct inside it, carries a validate tag.
func hasValidateTags(st *types.Struct, depth int) bool {
	if depth > 4 {
		return false
	}
	for i := 0; i < st.NumFields(); i++ {
		if _, ok := reflect.StructTag(st.Tag(i)).Lookup("validate"); ok {
			return true
		}
		ft := types.Unalias(st.Field(i).Type())
		if sl, ok := ft.Underlying().(*types.Slice); ok {
			ft = sl.Elem()
		}
		if in, ok := derefStruct(ft); ok && hasValidateTags(in, depth+1) {
			return true
		}
	}
	return false
}

func (g *codeGen) httpEntryWrapper(e *Entry) (string, error) {
	if e.Recv == nil {
		return "", fmt.Errorf("package-level HTTP handler %s has no receiver to wire a controlled database handle", e.Method.Name())
	}
	reg := g.alias(g.regPath(), "plothole")
	rr, ok := g.resolve(types.NewPointer(e.Recv), 0)
	if !ok || rr.expr == "nil" {
		return "", fmt.Errorf("cannot build receiver %s", e.Recv.Obj().Name())
	}
	if !rr.db && !rr.override && g.typeHasDB(e.Recv, map[string]bool{}) {
		return "", fmt.Errorf("receiver %s wired without database handle (define PlotholeNew%s to override)", e.Recv.Obj().Name(), e.Recv.Obj().Name())
	}
	if err := g.nilDepsErr(e, rr); err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\t%s.Register(%q, func(ctx %s.Context, db *%s.DB, pg any, args []%s.RawMessage) error {\n",
		reg, e.Key, g.alias("context", "context"), g.alias("database/sql", "sql"), g.alias("encoding/json", "json"))
	fmt.Fprintf(&b, "\t\treq, err := %s.HTTPRequest(ctx, db, pg, %q, %q, args)\n\t\tif err != nil {\n\t\t\treturn err\n\t\t}\n",
		reg, e.HTTP.Method, e.HTTP.Pattern)
	fmt.Fprintf(&b, "\t\trec := %s.NewRecorder()\n", g.alias("net/http/httptest", "httptest"))
	fmt.Fprintf(&b, "\t\trecv := %s\n\t\trecv.%s(rec, req)\n", rr.expr, e.Method.Name())
	fmt.Fprintf(&b, "\t\treturn %s.HTTPResult(rec)\n\t})\n", reg)
	return b.String(), nil
}

// isInjectedPkgFuncParam reports whether a package-level function parameter should be wired
// automatically from the harness DB handle rather than decoded from JSON arguments.
func (g *codeGen) isInjectedPkgFuncParam(t types.Type) bool {
	return isPkgFuncDBParam(t, g.a.genNamed, g.sqlDBType(), g.pgxPoolType())
}

var dbInterfaceMethods = map[string]bool{
	"Exec": true, "ExecContext": true,
	"Query": true, "QueryContext": true,
	"QueryRow": true, "QueryRowContext": true,
	"Begin": true, "BeginTx": true,
}

func interfaceLooksLikeDB(u *types.Interface) bool {
	for i := 0; i < u.NumMethods(); i++ {
		if dbInterfaceMethods[u.Method(i).Name()] {
			return true
		}
	}
	return false
}

func isPkgFuncDBParam(t types.Type, genNamed []*types.Named, sqlDBT, pgxPoolT types.Type) bool {
	t = types.Unalias(t)
	if isSQLDB(t) || isPgxHandle(t) {
		return true
	}
	if u, ok := t.Underlying().(*types.Interface); ok && u.NumMethods() > 0 {
		if interfaceLooksLikeDB(u) {
			if sqlDBT != nil && types.Implements(sqlDBT, u) {
				return true
			}
			if pgxPoolT != nil && types.Implements(pgxPoolT, u) {
				return true
			}
		}
		for _, gn := range genNamed {
			if types.Implements(gn, u) || types.Implements(types.NewPointer(gn), u) {
				return true
			}
		}
	}
	if p, ok := t.(*types.Pointer); ok {
		if n, ok := types.Unalias(p.Elem()).(*types.Named); ok {
			for _, gn := range genNamed {
				if types.Identical(n, gn) {
					return true
				}
			}
		}
	}
	return false
}

func (g *codeGen) file(body string) string {
	var helperNames []string
	for name := range g.helpers {
		helperNames = append(helperNames, name)
	}
	sort.Strings(helperNames)
	var allHelpers strings.Builder
	for _, name := range helperNames {
		allHelpers.WriteString("\n")
		allHelpers.WriteString(g.helpers[name])
	}
	usedCode := body + allHelpers.String()
	var b strings.Builder
	fmt.Fprintf(&b, "// Code generated by plothole. DO NOT EDIT.\n\npackage %s\n\n", g.pkg.Name())
	paths := make([]string, 0, len(g.imports))
	for p := range g.imports {
		if strings.Contains(usedCode, g.imports[p]+".") {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	if len(paths) > 0 {
		b.WriteString("import (\n")
		for _, p := range paths {
			fmt.Fprintf(&b, "\t%s %q\n", g.imports[p], p)
		}
		b.WriteString(")\n")
	}
	if body != "" {
		b.WriteString("\nfunc init() {\n")
		b.WriteString(body)
		b.WriteString("}\n")
	}
	b.WriteString(allHelpers.String())
	return b.String()
}

var _ = token.NoPos
