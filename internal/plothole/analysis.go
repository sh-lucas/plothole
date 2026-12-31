package plothole

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"

	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

type Analysis struct {
	P       *Project
	Prog    *ssa.Program
	Pkgs    []*packages.Package
	ModPkgs []*ssa.Package
	GenPkgs map[string]bool
	// genFiles holds the files of sqlc output packages that sqlc wrote (or that mimic it).
	// Anything else in those packages (a hand-written Store with TransferTx, say) is module code.
	genFiles map[string]bool
	QueryFns map[*ssa.Function]*Query
	Entries  []*Entry
	modNamed []*types.Named
	genNamed []*types.Named
	rawQ     map[string]*Query
	consts   []*types.Const // module package-level untyped/basic string constants
	// fieldConsts: Go struct field (*types.Var) -> string constants module code compares it with
	// (d.Version == "A", switch d.Kind { case "x": }); keyed by *types.Var so unrelated structs
	// (including stdlib types like http.Request.Method) never collide on bare field names.
	fieldConsts map[*types.Var][]string
	textSets    [][]string          // the lists of texts kept in package variables, smallest first
	fieldBlank  map[*types.Var]bool // fields the code compares with "": leaving them out is a choice
	// boxed records which module types the program itself turns into each interface
	boxed map[string]bool
}

// Site is a call of a query from module code.
type Site struct {
	Query *Query
	Pos   string
	Fn    string
}

type Entry struct {
	Key       string // pkg.Type.Method; the package's path in the module comes first when that is not unique
	Pos       string // file:line of its declaration
	Fn        *ssa.Function
	Recv      *types.Named
	Method    *types.Func
	Pkg       *types.Package
	HTTP      *HTTPMeta
	Writes    map[string]*Query
	Reads     map[string]*Query
	Sites     []Site
	StrConsts map[string]bool
	Reach     []*ssa.Function
	side      map[string]bool // tables written through triggers and cascades
}

func pinGoToolchain() {
	if gr := runtime.GOROOT(); gr != "" {
		goBin := filepath.Join(gr, "bin")
		if _, err := os.Stat(filepath.Join(goBin, "go")); err == nil {
			_ = os.Setenv("GOROOT", gr)
			_ = os.Setenv("PATH", goBin+string(os.PathListSeparator)+os.Getenv("PATH"))
		}
	}
}

func Analyze(p *Project) (*Analysis, error) {
	pinGoToolchain()
	overlay, err := p.hookOverlay()
	if err != nil {
		return nil, err
	}
	cfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles | packages.NeedImports |
			packages.NeedDeps | packages.NeedTypes | packages.NeedSyntax | packages.NeedTypesInfo | packages.NeedModule,
		Dir:        p.Dir,
		BuildFlags: []string{"-tags=plothole"},
		Tests:      false,
		Overlay:    overlay,
	}
	pkgs, err := packages.Load(cfg, "./...")
	if err != nil {
		return nil, err
	}
	var errs []string
	packages.Visit(pkgs, nil, func(pk *packages.Package) {
		for _, e := range pk.Errors {
			errs = append(errs, p.hookPaths(e.Error()))
		}
	})
	if len(errs) > 0 {
		return nil, fmt.Errorf("package errors: %s", strings.Join(errs[:min(5, len(errs))], "; "))
	}
	if err := p.hooksCompiled(pkgs); err != nil {
		return nil, err
	}
	prog, ssaPkgs := ssautil.AllPackages(pkgs, ssa.InstantiateGenerics)
	prog.Build()
	a := &Analysis{P: p, Prog: prog, Pkgs: pkgs, GenPkgs: map[string]bool{}, QueryFns: map[*ssa.Function]*Query{}, rawQ: map[string]*Query{}}
	for _, s := range p.Sets {
		a.GenPkgs[s.PkgPath] = true
	}
	a.genFiles = map[string]bool{}
	packages.Visit(pkgs, nil, func(pk *packages.Package) {
		if !a.GenPkgs[pk.PkgPath] {
			return
		}
		for _, f := range pk.Syntax {
			if isGeneratedFile(f) || declaresQueryMethod(f, pk.PkgPath, p.Queries) {
				a.genFiles[pk.Fset.File(f.Pos()).Name()] = true
			}
		}
	})
	for _, sp := range ssaPkgs {
		if sp == nil {
			continue
		}
		path := sp.Pkg.Path()
		if a.GenPkgs[path] {
			// map generated methods to queries
			for _, m := range sp.Members {
				t, ok := m.(*ssa.Type)
				if !ok {
					continue
				}
				named, ok := t.Type().(*types.Named)
				if !ok {
					continue
				}
				ms := prog.MethodSets.MethodSet(types.NewPointer(named))
				matchedQuery := false
				for i := 0; i < ms.Len(); i++ {
					fn := prog.MethodValue(ms.At(i))
					if fn == nil {
						continue
					}
					if q := p.Queries[path+"."+fn.Name()]; q != nil {
						a.QueryFns[fn] = q
						matchedQuery = true
					}
				}
				_, isIface := named.Underlying().(*types.Interface)
				switch {
				case isIface:
				case !a.inGenFile(named.Obj().Pos()):
					a.modNamed = append(a.modNamed, named)
				case matchedQuery:
					a.genNamed = append(a.genNamed, named)
				}
			}
			if a.hasHandWritten(sp.Pkg) {
				a.ModPkgs = append(a.ModPkgs, sp)
			}
			continue
		}
		if path == p.ModulePath || strings.HasPrefix(path, p.ModulePath+"/") {
			a.ModPkgs = append(a.ModPkgs, sp)
			for _, m := range sp.Members {
				if t, ok := m.(*ssa.Type); ok {
					if n, ok := t.Type().(*types.Named); ok {
						if _, isIface := n.Underlying().(*types.Interface); !isIface {
							a.modNamed = append(a.modNamed, n)
						}
					}
				}
			}
		}
	}
	sort.Slice(a.ModPkgs, func(i, j int) bool { return a.ModPkgs[i].Pkg.Path() < a.ModPkgs[j].Pkg.Path() })
	for _, l := range [][]*types.Named{a.modNamed, a.genNamed} { // collected from maps
		sort.Slice(l, func(i, j int) bool { return types.TypeString(l[i], nil) < types.TypeString(l[j], nil) })
	}
	for _, sp := range a.ModPkgs {
		sc := sp.Pkg.Scope()
		for _, n := range sc.Names() {
			if c, ok := sc.Lookup(n).(*types.Const); ok && c.Val().Kind() == constant.String && !a.inGenFile(c.Pos()) {
				if _, named := types.Unalias(c.Type()).(*types.Named); !named {
					a.consts = append(a.consts, c)
				}
			}
		}
	}
	a.fieldConsts, a.fieldBlank = a.collectFieldConsts()
	a.findEntries()
	return a, nil
}

// usedAs reports whether the module's own code passes an n where iface is expected: of several
// implementations, the one the program wires is the one to check.
func (a *Analysis) usedAs(n *types.Named, iface *types.Interface) bool {
	if a.boxed == nil {
		a.boxed = map[string]bool{}
		for fn := range ssautil.AllFunctions(a.Prog) {
			if !a.isModFn(fn) {
				continue
			}
			for _, b := range fn.Blocks {
				for _, in := range b.Instrs {
					mi, ok := in.(*ssa.MakeInterface)
					if !ok {
						continue
					}
					t := mi.X.Type()
					if p, ok := types.Unalias(t).(*types.Pointer); ok {
						t = p.Elem()
					}
					a.boxed[types.TypeString(t, nil)+" as "+types.TypeString(mi.Type().Underlying(), nil)] = true
				}
			}
		}
	}
	return a.boxed[types.TypeString(n, nil)+" as "+types.TypeString(iface, nil)]
}

func (a *Analysis) isModFn(fn *ssa.Function) bool {
	if fn == nil {
		return false
	}
	if fn.Pkg == nil {
		if fn.Origin() != nil {
			return a.isModFn(fn.Origin())
		}
		if fn.Parent() != nil {
			return a.isModFn(fn.Parent())
		}
		return false
	}
	path := fn.Pkg.Pkg.Path()
	if a.GenPkgs[path] {
		return fn.Pos().IsValid() && !a.inGenFile(fn.Pos())
	}
	return path == a.P.ModulePath || strings.HasPrefix(path, a.P.ModulePath+"/")
}

// inGenFile reports whether pos lies in a generated file of an sqlc output package.
func (a *Analysis) inGenFile(pos token.Pos) bool {
	if !pos.IsValid() {
		return false
	}
	return a.genFiles[a.Prog.Fset.Position(pos).Filename]
}

// inHook reports whether pos lies in an external hook file. What those files declare is wiring, not
// the code under check.
func (a *Analysis) inHook(pos token.Pos) bool {
	return len(a.P.Hooks) > 0 && pos.IsValid() && a.P.Hooks[a.Prog.Fset.Position(pos).Filename] != ""
}

// hasHandWritten reports whether an sqlc output package declares anything outside its
// generated files.
func (a *Analysis) hasHandWritten(pkg *types.Package) bool {
	sc := pkg.Scope()
	for _, n := range sc.Names() {
		if !a.inGenFile(sc.Lookup(n).Pos()) {
			return true
		}
	}
	return false
}

// isGeneratedFile reports whether f starts with a "// Code generated" comment before its
// package clause (the Go convention, also used by hand-written sqlc-shaped fixtures).
func isGeneratedFile(f *ast.File) bool {
	for _, cg := range f.Comments {
		if cg.Pos() >= f.Package {
			break
		}
		for _, c := range cg.List {
			if strings.HasPrefix(c.Text, "// Code generated") {
				return true
			}
		}
	}
	return false
}

// declaresQueryMethod reports whether f declares a method named after one of the package's
// sqlc queries, i.e. it is (a copy of) sqlc output.
func declaresQueryMethod(f *ast.File, pkgPath string, queries map[string]*Query) bool {
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv != nil && queries[pkgPath+"."+fd.Name.Name] != nil {
			return true
		}
	}
	return false
}

func isContext(t types.Type) bool {
	n, ok := t.(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == "context" && n.Obj().Name() == "Context"
}

func (a *Analysis) findEntries() {
	for _, sp := range a.ModPkgs {
		names := sp.Pkg.Scope().Names()
		for _, name := range names {
			obj := sp.Pkg.Scope().Lookup(name)
			if a.GenPkgs[sp.Pkg.Path()] && a.inGenFile(obj.Pos()) || a.inHook(obj.Pos()) {
				continue
			}
			if f, ok := obj.(*types.Func); ok {
				if !f.Exported() || f.Pkg() != sp.Pkg || strings.HasPrefix(f.Name(), "Plothole") {
					continue
				}
				sig, ok := f.Type().(*types.Signature)
				if !ok || sig.Recv() != nil || sig.TypeParams() != nil {
					continue
				}
				if sig.Params().Len() == 0 || !isContext(sig.Params().At(0).Type()) {
					continue
				}
				fn := a.Prog.FuncValue(f)
				if fn == nil || fn.Blocks == nil {
					continue
				}
				e := &Entry{Fn: fn, Method: f, Pkg: sp.Pkg}
				a.reach(e)
				if len(e.Writes) > 0 {
					a.Entries = append(a.Entries, e)
				}
				continue
			}
			tn, ok := obj.(*types.TypeName)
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
				sel := ms.At(i)
				m := sel.Obj().(*types.Func)
				if !m.Exported() || m.Pkg() != sp.Pkg || a.inHook(m.Pos()) {
					continue
				}
				if a.GenPkgs[sp.Pkg.Path()] && a.inGenFile(m.Pos()) {
					continue // e.g. query methods promoted from an embedded *Queries
				}
				sig := m.Type().(*types.Signature)
				if sig.Params().Len() == 0 || !isContext(sig.Params().At(0).Type()) {
					continue
				}
				fn := a.Prog.FuncValue(m)
				if fn == nil || fn.Blocks == nil {
					continue
				}
				e := &Entry{Fn: fn, Recv: named, Method: m, Pkg: sp.Pkg}
				a.reach(e)
				if len(e.Writes) > 0 {
					a.Entries = append(a.Entries, e)
				}
			}
		}
	}
	a.findHTTPEntries()
	a.assignKeys()
}

// assignKeys names the entrypoints once all are known: pkg.Type.Method, or, for every one of
// those that share that name, internal/admin/pkg.Type.Method.
func (a *Analysis) assignKeys() {
	n := map[string]int{}
	for _, e := range a.Entries {
		e.Pos = a.pos(e.Method.Pos())
		n[e.shortKey()]++
	}
	for _, e := range a.Entries {
		if e.Key = e.shortKey(); n[e.Key] > 1 {
			e.Key = strings.TrimPrefix(e.Pkg.Path(), a.P.ModulePath+"/") + "." + e.name()
		}
	}
	sort.Slice(a.Entries, func(i, j int) bool { return a.Entries[i].Key < a.Entries[j].Key })
}

func (e *Entry) shortKey() string { return e.Pkg.Name() + "." + e.name() }

func (e *Entry) name() string {
	if e.Recv != nil {
		return e.Recv.Obj().Name() + "." + e.Method.Name()
	}
	return e.Method.Name()
}

// implementations returns module and sqlc-generated methods named `name` on types implementing iface.
func (a *Analysis) implementations(iface *types.Interface, name string) []*ssa.Function {
	var out []*ssa.Function
	scan := func(list []*types.Named) {
		for _, n := range list {
			for _, t := range []types.Type{n, types.NewPointer(n)} {
				if types.Implements(t, iface) {
					ms := a.Prog.MethodSets.MethodSet(t)
					if sel := ms.Lookup(n.Obj().Pkg(), name); sel != nil {
						if fn := a.Prog.MethodValue(sel); fn != nil {
							out = append(out, fn)
						}
					} else {
						for i := 0; i < ms.Len(); i++ {
							if ms.At(i).Obj().Name() == name {
								if fn := a.Prog.MethodValue(ms.At(i)); fn != nil {
									out = append(out, fn)
								}
							}
						}
					}
					break
				}
			}
		}
	}
	scan(a.modNamed)
	scan(a.genNamed)
	return out
}

func (a *Analysis) pos(p token.Pos) string {
	ps := a.Prog.Fset.Position(p)
	if !ps.IsValid() {
		return "?"
	}
	if src := a.P.Hooks[ps.Filename]; src != "" {
		ps.Filename = src
	}
	rel, err := filepath.Rel(a.P.Dir, ps.Filename)
	if err != nil {
		rel = ps.Filename
	}
	return fmt.Sprintf("%s:%d", rel, ps.Line)
}

var sqlExecMethods = map[string]bool{
	"Exec":            true,
	"ExecContext":     true,
	"Query":           true,
	"QueryRow":        true,
	"QueryContext":    true,
	"QueryRowContext": true,
}

func isRawSQLPkg(pkgPath string) bool {
	return pkgPath == "database/sql" ||
		pkgPath == "github.com/jackc/pgx/v5" ||
		pkgPath == "github.com/jackc/pgx/v5/pgxpool"
}

// isRawSQLCall reports whether calling m on a t runs SQL text: t is an interface of a database
// package, or one the module declares over it, like the DBTX sqlc generates, whose methods return
// what the database package returns.
func isRawSQLCall(t types.Type, m *types.Func) bool {
	if !sqlExecMethods[m.Name()] {
		return false
	}
	fromDB := func(t types.Type) bool {
		t = types.Unalias(t)
		if p, ok := t.(*types.Pointer); ok {
			t = types.Unalias(p.Elem())
		}
		n, ok := t.(*types.Named)
		return ok && n.Obj().Pkg() != nil && (isRawSQLPkg(n.Obj().Pkg().Path()) || n.Obj().Pkg().Path() == "github.com/jackc/pgx/v5/pgconn")
	}
	if fromDB(t) {
		return true
	}
	sig, ok := m.Type().(*types.Signature)
	return ok && sig.Results().Len() > 0 && fromDB(sig.Results().At(0).Type())
}

// pkgPath is the package fn was written in: an instance of a generic function has none itself.
func pkgPath(fn *ssa.Function) string {
	for fn.Pkg == nil {
		switch {
		case fn.Origin() != nil:
			fn = fn.Origin()
		case fn.Parent() != nil:
			fn = fn.Parent()
		default:
			return ""
		}
	}
	return fn.Pkg.Pkg.Path()
}

// reach walks the module code reachable from e.Fn: static calls, closures created on the way,
// function values referenced, and interface calls resolved against module types.
func (a *Analysis) reach(e *Entry) {
	e.Writes = map[string]*Query{}
	e.Reads = map[string]*Query{}
	e.StrConsts = map[string]bool{}
	seen := map[*ssa.Function]bool{}
	var stack []*ssa.Function
	push := func(fn *ssa.Function) {
		if fn != nil && !seen[fn] {
			seen[fn] = true
			stack = append(stack, fn)
		}
	}
	push(e.Fn)
	for len(stack) > 0 {
		fn := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if q := a.QueryFns[fn]; q != nil {
			continue
		}
		if !a.isModFn(fn) && fn.Synthetic == "" {
			continue
		}
		if fn.Synthetic == "" {
			e.Reach = append(e.Reach, fn)
		}
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				for _, op := range ins.Operands(nil) {
					if op == nil || *op == nil {
						continue
					}
					switch v := (*op).(type) {
					case *ssa.Const:
						if v.Value != nil && v.Value.Kind() == constant.String {
							e.StrConsts[constant.StringVal(v.Value)] = true
						}
					case *ssa.Function:
						push(v)
					}
				}
				switch ins := ins.(type) {
				case *ssa.MakeClosure:
					push(ins.Fn.(*ssa.Function))
				case ssa.CallInstruction:
					c := ins.Common()
					recordRawSQL := func() {
						for _, arg := range c.Args {
							if k, ok := arg.(*ssa.Const); ok && k.Value != nil && k.Value.Kind() == constant.String {
								sqlText := constant.StringVal(k.Value)
								d, reads := ParseStatement(sqlText)
								if len(d) > 0 {
									key := "raw:" + a.pos(ins.Pos())
									q := a.rawQ[key]
									if q == nil {
										q = &Query{Name: key, Cmd: "raw", SQL: sqlText, PkgPath: pkgPath(fn), File: a.pos(ins.Pos()), DML: d, Reads: reads}
										a.rawQ[key] = q
									}
									e.Writes[key] = q
									e.Sites = append(e.Sites, Site{Query: q, Pos: a.pos(ins.Pos()), Fn: fn.String()})
								}
							}
						}
					}
					if c.IsInvoke() {
						if isRawSQLCall(c.Value.Type(), c.Method) {
							recordRawSQL()
							continue
						}
						iface, _ := c.Value.Type().Underlying().(*types.Interface)
						if iface != nil {
							for _, impl := range a.implementations(iface, c.Method.Name()) {
								if q := a.QueryFns[impl]; q != nil {
									site := Site{Query: q, Pos: a.pos(ins.Pos()), Fn: fn.String()}
									e.Sites = append(e.Sites, site)
									if len(q.DML) > 0 {
										e.Writes[q.Key()] = q
									} else {
										e.Reads[q.Key()] = q
									}
									continue
								}
								push(impl)
							}
						}
						continue
					}
					callee := c.StaticCallee()
					if callee == nil {
						continue
					}
					if q := a.QueryFns[callee]; q != nil {
						site := Site{Query: q, Pos: a.pos(ins.Pos()), Fn: fn.String()}
						e.Sites = append(e.Sites, site)
						if len(q.DML) > 0 {
							e.Writes[q.Key()] = q
						} else {
							e.Reads[q.Key()] = q
						}
						continue
					}
					if callee.Pkg != nil && isRawSQLPkg(callee.Pkg.Pkg.Path()) && sqlExecMethods[callee.Name()] {
						recordRawSQL()
						continue
					}
					push(callee)
				}
			}
		}
	}
}

// WritesTable reports whether e can write table (insert/update/delete), itself or through a
// trigger or cascade.
func (e *Entry) WritesTable(table string) bool {
	for _, q := range e.Writes {
		if slices.ContainsFunc(q.DML, func(d *DML) bool { return d.Table == table }) {
			return true
		}
	}
	return e.side[table]
}

// WriteTableList returns the sorted unique table names written by e.
func (e *Entry) WriteTableList() []string {
	seen := map[string]bool{}
	var out []string
	for _, q := range e.Writes {
		for _, d := range q.DML {
			if !seen[d.Table] {
				seen[d.Table] = true
				out = append(out, d.Table)
			}
		}
	}
	sort.Strings(out)
	return out
}

// ReadTableList returns the sorted unique table names read by e (including tables read inside write queries).
func (e *Entry) ReadTableList() []string {
	seen := map[string]bool{}
	var out []string
	add := func(t string) {
		if t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	for _, q := range e.Reads {
		for _, t := range q.Reads {
			add(t)
		}
	}
	for _, q := range e.Writes {
		for _, t := range q.Reads {
			add(t)
		}
	}
	sort.Strings(out)
	return out
}
