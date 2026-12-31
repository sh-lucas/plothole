package plothole

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/tools/go/packages"
)

// Guards.
//
// A guard is a rule of the code that stops a call: `if order.Paid { return ErrPaid }`, or a
// condition of a query, `UPDATE ... WHERE id = ? AND status = 'open'`. Invariants exist to notice
// when such a rule is missing, so each one is switched off in turn, with everything else in place,
// and the calls it used to stop run again. If the database ends up different and no invariant
// objects, the rule is protected by nobody: the day somebody deletes it, the check stays green.

// guardSite is a guard found in Go code.
type guardSite struct {
	id      int
	pos     string
	cond    string
	exit    string
	entries []string
}

// ReportGuard is what happened when one guard was switched off.
type ReportGuard struct {
	Pos  string `json:"pos,omitempty"`
	Cond string `json:"cond"`
	Exit string `json:"exit,omitempty"`  // what the guard returns
	Stmt string `json:"query,omitempty"` // the query the condition belongs to
	// Kind: caught (an invariant broke), unwatched (the database ended up different and no
	// invariant objected), backed (something else refused the call), same (no visible difference),
	// untested (the time ran out), idle (the search never tripped it)
	Kind       string   `json:"kind"`
	Entry      string   `json:"entry,omitempty"`
	Args       string   `json:"args,omitempty"`
	Seed       string   `json:"seed,omitempty"`
	Trace      []string `json:"trace,omitempty"`
	Violations []string `json:"violations,omitempty"`
	Known      bool     `json:"known,omitempty"` // other calls of the entrypoint break it with every rule in place
	Then       string   `json:"then,omitempty"`  // the later call that broke the invariant
	Err        string   `json:"err,omitempty"`   // backed: what refused it
	Pre        string   `json:"pre,omitempty"`
	Post       string   `json:"post,omitempty"`
}

// slowHashes are slow on purpose. A login with a wrong password spends 50 ms of CPU on one, and a
// search makes thousands of those with the same few passwords.
var slowHashes = map[string]bool{
	"golang.org/x/crypto/bcrypt.CompareHashAndPassword": true,
	"golang.org/x/crypto/bcrypt.GenerateFromPassword":   true,
	"golang.org/x/crypto/argon2.IDKey":                  true,
	"golang.org/x/crypto/argon2.Key":                    true,
	"golang.org/x/crypto/scrypt.Key":                    true,
}

// instrument writes copies of the module's files in which password hashes are remembered. With
// guards, every guard reachable from the entrypoints can also be switched off, and every query text
// goes through the registry.
func (a *Analysis) instrument(entries []*Entry, guards bool, work, reg string, overlay map[string]string) ([]*guardSite, error) {
	reachedBy := map[token.Pos]map[string]bool{} // declaration -> entrypoints
	for _, e := range entries {
		for _, fn := range e.Reach {
			for fn.Parent() != nil {
				fn = fn.Parent()
			}
			if o := fn.Origin(); o != nil {
				fn = o
			}
			if d, ok := fn.Syntax().(*ast.FuncDecl); ok {
				if reachedBy[d.Pos()] == nil {
					reachedBy[d.Pos()] = map[string]bool{}
				}
				reachedBy[d.Pos()][e.Key] = true
			}
		}
	}
	var pkgs []*packages.Package
	packages.Visit(a.Pkgs, nil, func(p *packages.Package) {
		if p.PkgPath == a.P.ModulePath || strings.HasPrefix(p.PkgPath, a.P.ModulePath+"/") {
			pkgs = append(pkgs, p)
		}
	})
	sort.Slice(pkgs, func(i, j int) bool { return pkgs[i].PkgPath < pkgs[j].PkgPath })
	var sites []*guardSite
	for _, p := range pkgs {
		for _, f := range p.Syntax {
			name := p.Fset.File(f.Pos()).Name()
			if a.P.Hooks[name] != "" {
				continue // compiled as it is: the rules of the hooks are not the code's
			}
			src, err := os.ReadFile(name)
			if err != nil {
				continue // cgo output
			}
			off := func(pos token.Pos) int { return p.Fset.Position(pos).Offset }
			type edit struct {
				at   int
				text string
			}
			var edits []edit
			if !guards {
			} else if a.inGenFile(f.Pos()) {
				ast.Inspect(f, func(n ast.Node) bool {
					// the text of a query is a constant; the ones with a list of parameters copy it first
					id, ok := n.(*ast.Ident)
					if !ok {
						return true
					}
					if c, ok := p.TypesInfo.Uses[id].(*types.Const); ok && strings.Contains(c.Val().ExactString(), "-- name: ") {
						edits = append(edits, edit{off(id.Pos()), "zzguard.SQL("}, edit{off(id.End()), ")"})
					}
					return true
				})
			} else {
				for _, d := range f.Decls {
					fd, ok := d.(*ast.FuncDecl)
					if !ok || fd.Body == nil || reachedBy[fd.Pos()] == nil {
						continue
					}
					var by []string
					for e := range reachedBy[fd.Pos()] {
						by = append(by, e)
					}
					sort.Strings(by)
					var visit func(ft *ast.FuncType) func(n ast.Node) bool
					visit = func(ft *ast.FuncType) func(n ast.Node) bool {
						return func(n ast.Node) bool {
							if lit, ok := n.(*ast.FuncLit); ok {
								ast.Inspect(lit.Body, visit(lit.Type))
								return false
							}
							s, ok := n.(*ast.IfStmt)
							if !ok || !canRefuse(p.TypesInfo, ft) || !isGuard(p.TypesInfo, s) {
								return true
							}
							ret := s.Body.List[len(s.Body.List)-1]
							g := &guardSite{id: len(sites) + 1, pos: a.pos(s.If), entries: by,
								cond: oneLine(string(src[off(s.Cond.Pos()):off(s.Cond.End())])),
								exit: oneLine(string(src[off(ret.Pos()):off(ret.End())]))}
							sites = append(sites, g)
							edits = append(edits, edit{off(s.Cond.Pos()), "zzguard.Guard(" + strconv.Itoa(g.id) + ", "}, edit{off(s.Cond.End()), ")"})
							return true
						}
					}
					ast.Inspect(fd.Body, visit(fd.Type))
				}
			}
			// Run after guards so equal-offset wrappers nest as Guard(..., Remember(...)...).
			ast.Inspect(f, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
						if fn, ok := p.TypesInfo.Uses[sel.Sel].(*types.Func); ok && slowHashes[fn.FullName()] {
							edits = append(edits, edit{off(sel.Pos()), "zzguard.Remember("}, edit{off(sel.End()), ")"})
						}
					}
				}
				return true
			})
			if len(edits) == 0 {
				continue
			}
			edits = append(edits, edit{off(f.Name.End()), "; import zzguard " + strconv.Quote(reg)})
			sort.SliceStable(edits, func(i, j int) bool { return edits[i].at < edits[j].at })
			var b strings.Builder
			last := 0
			for _, e := range edits {
				b.Write(src[last:e.at])
				b.WriteString(e.text)
				last = e.at
			}
			b.Write(src[last:])
			local := filepath.Join(work, "guards", strings.TrimPrefix(name, a.P.Dir+"/"))
			if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
				return nil, err
			}
			if err := os.WriteFile(local, []byte(b.String()), 0o644); err != nil {
				return nil, err
			}
			overlay[name] = local
		}
	}
	return sites, nil
}

// canRefuse reports whether a function can stop a call: it returns an error, or nothing (an HTTP
// handler).
// A function that only computes a value has branches, not rules.
func canRefuse(info *types.Info, ft *ast.FuncType) bool {
	if ft.Results == nil || len(ft.Results.List) == 0 {
		return true
	}
	last := ft.Results.List[len(ft.Results.List)-1]
	t := info.TypeOf(last.Type)
	return t != nil && isError(t)
}

// isGuard reports whether s stops its function because of a rule: the body ends in a return, there
// is no else, and the condition is not about an error or a missing pointer.
func isGuard(info *types.Info, s *ast.IfStmt) bool {
	if s.Else != nil || len(s.Body.List) == 0 {
		return false
	}
	if _, ok := s.Body.List[len(s.Body.List)-1].(*ast.ReturnStmt); !ok {
		return false
	}
	ok := true
	ast.Inspect(s.Cond, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			ok = false
		case ast.Expr:
			if t := info.TypeOf(n); t != nil && isError(t) {
				ok = false
			}
			if id, is := n.(*ast.Ident); is && id.Name == "nil" {
				ok = false
			}
		}
		return ok
	})
	return ok
}

func oneLine(s string) string { return clip(strings.Join(strings.Fields(s), " "), 120) }

func (r *results) reportGuards(sites []*guardSite, queries map[string]*Query, actions []planAction, focus map[string]map[string]bool, a *Analysis) []ReportGuard {
	out := []ReportGuard{}
	seen := map[int]bool{}
	for _, x := range r.guards {
		g := ReportGuard{Kind: x.Fault, Cond: x.Cond, Stmt: x.Cover, Then: x.Then}
		if x.K > 0 {
			s := sites[x.K-1]
			seen[x.K] = true
			g.Pos, g.Cond, g.Exit = s.pos, s.cond, s.exit
		} else {
			for _, q := range sortedQueries(queries) {
				if q.Name == x.Cover {
					g.Pos = fmt.Sprintf("%s:%d", strings.TrimPrefix(q.File, a.P.Dir+"/"), q.Line)
					break
				}
			}
		}
		if x.Action >= 0 && x.Action < len(actions) {
			g.Entry, g.Args, g.Err = actions[x.Action].Entry, x.Args, x.Err+x.Panic
			g.Seed, g.Trace = r.trace(x.From, actions)
			g.Pre, g.Post = stateView(x.Before, x.After, focus)
			if len(x.Stays) > 0 {
				g.Post += " and " + strings.Join(x.Stays, " ")
			}
			if len(x.Lacks) > 0 {
				g.Post += " without " + strings.Join(x.Lacks, " ")
			}
			g.Known = x.Known
			for _, v := range x.Viol {
				g.Violations = append(g.Violations, v.Inv)
			}
		}
		out = append(out, g)
	}
	for _, s := range sites {
		if !seen[s.id] {
			out = append(out, ReportGuard{Kind: "idle", Pos: s.pos, Cond: s.cond, Exit: s.exit, Entry: strings.Join(s.entries, ", ")})
		}
	}
	rank := map[string]int{"unwatched": 0, "caught": 1, "backed": 2, "same": 3, "untested": 4, "idle": 5}
	sort.SliceStable(out, func(i, j int) bool {
		if rank[out[i].Kind] != rank[out[j].Kind] {
			return rank[out[i].Kind] < rank[out[j].Kind]
		}
		return out[i].Pos < out[j].Pos
	})
	return out
}

func sortedQueries(m map[string]*Query) []*Query {
	var out []*Query
	for _, q := range m {
		out = append(out, q)
	}
	slices.SortFunc(out, func(a, b *Query) int { return strings.Compare(a.Key(), b.Key()) })
	return out
}

// FormatGuards prints the rules of the code by who would notice if they disappeared.
func FormatGuards(w io.Writer, r *Report, verbose bool) {
	count := map[string]int{}
	for _, g := range r.Guards {
		count[g.Kind]++
	}
	fmt.Fprintf(w, "plothole guards — %d rules in the code of %d entrypoints, each switched off in turn\n", len(r.Guards), r.Entrypoints)
	fmt.Fprintf(w, "  %4d unwatched  without it the database ends up different, and no invariant objects\n", count["unwatched"])
	fmt.Fprintf(w, "  %4d caught     without it an invariant breaks\n", count["caught"])
	fmt.Fprintf(w, "  %4d backed     without it something else refuses the call\n", count["backed"])
	fmt.Fprintf(w, "  %4d same       without it the calls it stopped change nothing\n", count["same"])
	if count["untested"] > 0 {
		fmt.Fprintf(w, "  %4d untested   the time ran out before its turn (-timeout)\n", count["untested"])
	}
	fmt.Fprintf(w, "  %4d idle       the search never tripped it, so nothing is known\n\n", count["idle"])
	name := func(g ReportGuard) string {
		if g.Stmt != "" {
			return fmt.Sprintf("%s  %s: … %s", g.Pos, g.Stmt, g.Cond)
		}
		return fmt.Sprintf("%s  if %s { %s }", g.Pos, g.Cond, g.Exit)
	}
	for _, g := range r.Guards {
		switch {
		case g.Kind == "unwatched":
			reach := "initial state " + g.Seed
			if len(g.Trace) > 0 {
				reach += " → " + strings.Join(g.Trace, " → ")
			}
			fmt.Fprintf(w, "UNWATCHED  %s\n  reach: %s\n  call:  %s\n  pre:   %s\n  post:  %s   (* = changed)\n", name(g), reach, callString(g.Entry, g.Args, nil), g.Pre, g.Post)
		case g.Kind == "caught":
			by := "by " + strings.Join(g.Violations, ", ")
			if g.Known {
				by += ", which " + g.Entry + " also breaks with every rule in place"
			}
			if g.Then != "" {
				by += " once " + g.Then + " follows"
			}
			fmt.Fprintf(w, "caught     %s — %s\n", name(g), by)
		case !verbose:
		case g.Kind == "backed":
			fmt.Fprintf(w, "backed     %s — %s\n", name(g), clip(oneLine(g.Err), 120))
		default:
			fmt.Fprintf(w, "%-10s %s\n", g.Kind, name(g))
		}
	}
	for _, n := range r.ContextNotes {
		fmt.Fprintln(w, "note", n)
	}
}
