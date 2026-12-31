package plothole

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/types"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/tools/go/packages"
)

type CheckOpts struct {
	Engine         string
	Postgres       PostgresCfg
	InvFile        string
	Only           string
	MaxRuns        int
	MaxSeeds       int
	Workers        int
	Keep           bool
	Verbose        bool
	Out            string
	Timeout        time.Duration
	Reach          int                  // reachability search depth from initial states (0 = off)
	ReachMax       int                  // max states expanded by the search
	Entries        string               // regexp: only entrypoints whose key matches
	EntriesExclude string               // regexp: exclude entrypoints whose key matches
	Race           int                  // reachable states used for the interleaving search (0 = off)
	ArgVariants    int                  // max argument lists per entrypoint
	NoLegal        bool                 // skip phase 2 (one step from unreached legal pre-states)
	Checks         ChecksCfg            // opt-in checks (idempotency, clock)
	Policy         PolicyCfg            // fail_on and ignore rules
	ColumnValues   map[string][]string  // "table.col" -> override domain/default values
	SeedFiles      []string             // SQL seed files (each file or -- name: block becomes an initial seed)
	OnlySeedFiles  bool                 // skip synthetic SeedGen seeds; use only SeedFiles and/or PlotholeSeed hooks
	Guards         bool                 // switch off the rules of the code one by one; the report has only Guards
	ArgsOnly       bool                 // stop after learning arguments; the report has only Arguments and Unwired
	Faults         bool                 // repeat working calls with one statement failing
	Synthesize     bool                 // learn arguments from what the code answers (synth.go)
	ExplicitInputs map[string][][]any   // entry key -> explicit argument lists
	LogTables      []string             // tables tracked by row existence in abstract state
	NumericBuckets map[string][]float64 // "table.col" -> sorted bucket thresholds
	Stderr         io.Writer            // verbose progress destination (default: os.Stderr)
}

const AdvanceClockEntry = "plothole.AdvanceClock"

type plan struct {
	Engine           string                          `json:"engine,omitempty"`
	PGTemplateDB     string                          `json:"pg_template_db,omitempty"`
	PGPrefix         string                          `json:"pg_prefix,omitempty"`
	TopoTables       []string                        `json:"topo_tables,omitempty"`
	TablePKs         map[string][]string             `json:"table_pks,omitempty"`
	TableFKs         map[string]map[string]string    `json:"table_fks,omitempty"`
	IntraTxRaces     bool                            `json:"intra_tx_races,omitempty"`
	DisableRacePrune bool                            `json:"disable_race_prune,omitempty"`
	LockTimeout      string                          `json:"lock_timeout,omitempty"`
	Schema           []string                        `json:"schema"`
	Invariants       []planInv                       `json:"invariants"`
	Covers           []planCover                     `json:"covers,omitempty"`
	Leaves           []planLeave                     `json:"leaves,omitempty"`
	StateTables      map[string][]string             `json:"state_tables"`
	FocusTables      map[string][]string             `json:"focus_tables"`
	PreTables        []string                        `json:"pre_tables"`
	RootTables       map[string][]string             `json:"root_tables"`
	LogTables        []string                        `json:"log_tables"`
	NumericBuckets   map[string]map[string][]float64 `json:"numeric_buckets,omitempty"`
	Seeds            []Seed                          `json:"seeds"`
	Session          bool                            `json:"session,omitempty"`
	Judged           []string                        `json:"judged,omitempty"`
	Faults           bool                            `json:"faults,omitempty"`
	Guards           bool                            `json:"guards,omitempty"`
	Actions          []planAction                    `json:"actions"`
	Depth            int                             `json:"depth"`
	MaxStates        int                             `json:"max_states"`
	ReachDepth       int                             `json:"reach_depth"`
	ReachStates      int                             `json:"reach_states"`
	RaceStates       int                             `json:"race_states"`
	NoLegal          bool                            `json:"no_legal"`
	ClockBase        string                          `json:"clock_base,omitempty"`
	ClockStepMS      int64                           `json:"clock_step_ms,omitempty"`
	ClockStepLabel   string                          `json:"clock_step_label,omitempty"`
	ClockMaxSteps    int                             `json:"clock_max_steps,omitempty"`
	ClockActionIdx   int                             `json:"clock_action_idx"`
	DeadlineMS       int64                           `json:"deadline_ms"`
	MaxRows          map[string]int                  `json:"max_rows"`
	Workers          int                             `json:"workers"`
	TimeoutMS        int                             `json:"timeout_ms"`
	Out              string                          `json:"out"`
	TmpDir           string                          `json:"tmpdir"`
	MaxViolEx        int                             `json:"max_viol_examples"`
}

type planInv struct {
	Name string `json:"name"`
	SQL  string `json:"sql"`
}

type planLeave struct {
	Name    string   `json:"name"`
	SQL     string   `json:"sql"`
	Actions []int    `json:"actions"`
	Tables  []string `json:"tables"`
}

type planCover struct {
	Name string `json:"name"`
	SQL  string `json:"sql"`
}

type planAction struct {
	Entry       string                     `json:"entry"`
	Args        []json.RawMessage          `json:"args"`
	Ctx         map[string]json.RawMessage `json:"ctx,omitempty"`
	Idempotent  bool                       `json:"idempotent,omitempty"`
	WriteTables []string                   `json:"write_tables,omitempty"`
	ReadTables  []string                   `json:"read_tables,omitempty"`
	Extra       bool                       `json:"extra,omitempty"` // learned, not asked for: may be dropped once it proves redundant
	Lead        bool                       `json:"lead,omitempty"`  // known to work: a large search tries it first
	Label       string                     `json:"-"`               // how the arguments were derived, for the report
}

// harness is everything generated for one check.
type harness struct {
	dir      string
	overlay  map[string]string // target path -> generated file
	entries  []*Entry
	unwired  map[string]string // entry key -> reason
	ctxNotes []string
	ctxArgs  []ctxArg // context values actions can set through an explicit Ctx field
	// unwiredEntries are the entries behind unwired, for the coverage verdicts
	unwiredEntries []*Entry
	guards         []*guardSite
	learnCut       string              // why learning arguments stopped early
	standIns       map[string][]string // entry key -> interfaces it uses through a zero-value stub
	hasSeedHooks   bool
	seedHooks      []string
	seedHookPos    map[string]string // seed hook -> file:line of its PlotholeSeed
}

func (a *Analysis) pkgDirs() map[string]string {
	out := map[string]string{}
	packages.Visit(a.Pkgs, nil, func(p *packages.Package) {
		if len(p.GoFiles) > 0 {
			out[p.PkgPath] = filepath.Dir(p.GoFiles[0])
		}
	})
	return out
}

func (a *Analysis) generate(work string, entries []*Entry, engine string, guards bool) (*harness, error) {
	h := &harness{dir: work, overlay: map[string]string{}, unwired: map[string]string{}, standIns: map[string][]string{}, seedHookPos: map[string]string{}}
	maps.Copy(h.overlay, a.P.Hooks)
	dirs := a.pkgDirs()
	gens := map[*types.Package]*codeGen{}
	bodies := map[*types.Package]*strings.Builder{}
	var genFor func(*types.Package) *codeGen
	wireFor := func(p *types.Package) *codeGen {
		if p == nil || p.Name() == "main" || dirs[p.Path()] == "" {
			return nil
		}
		if p.Path() != a.P.ModulePath && !strings.HasPrefix(p.Path(), a.P.ModulePath+"/") {
			return nil
		}
		return genFor(p)
	}
	genFor = func(p *types.Package) *codeGen {
		if gens[p] == nil {
			g := newCodeGen(a, p)
			g.wirePkg = wireFor
			gens[p] = g
			bodies[p] = &strings.Builder{}
		}
		return gens[p]
	}
	for _, e := range entries {
		g := genFor(e.Pkg)
		src, err := g.entryWrapper(e)
		if err != nil {
			h.unwired[e.Key] = err.Error()
			h.unwiredEntries = append(h.unwiredEntries, e)
			continue
		}
		bodies[e.Pkg].WriteString(src)
		h.entries = append(h.entries, e)
		h.standIns[e.Key] = g.standIns[e.Key]
	}
	keyNames := map[string]int{}
	for _, k := range a.ctxKeys() {
		g := genFor(k.Pkg)
		ke, ok1 := g.keyExpr(k)
		ve, ok2 := g.value(k.T, 0)
		if !ok1 || !ok2 {
			h.ctxNotes = append(h.ctxNotes, fmt.Sprintf("context value %s at %s: not expressible", types.TypeString(k.T, nil), k.Pos))
			continue
		}
		reg := g.alias(g.regPath(), "plothole")
		ctxPkg := g.alias("context", "context")
		vars := ctxVariants(k.T)
		if len(vars) < 2 {
			fmt.Fprintf(bodies[k.Pkg], "\t%s.RegisterCtx(%q, func(ctx %s.Context, db *%s.DB, pg any) %s.Context {\n\t\t_, _ = db, pg\n\t\treturn %s.WithValue(ctx, %s, %s)\n\t})\n",
				reg, types.TypeString(k.Key, nil)+"="+k.Pos, ctxPkg, g.alias("database/sql", "sql"), ctxPkg, ctxPkg, ke, ve)
			h.ctxNotes = append(h.ctxNotes, fmt.Sprintf("context %s = %s (read at %s)", types.TypeString(k.Key, nil), ve, k.Pos))
			continue
		}
		// a varied key: the action's explicit Ctx map, when it names this key, replaces the default
		name := types.TypeString(k.Key, func(p *types.Package) string { return p.Name() })
		if n := keyNames[name]; n > 0 {
			keyNames[name] = n + 1
			name = fmt.Sprintf("%s#%d", name, n+1)
		} else {
			keyNames[name] = 1
		}
		ts := g.typeStr(k.T)
		fmt.Fprintf(bodies[k.Pkg], "\t%s.RegisterCtx(%q, func(ctx %s.Context, db *%s.DB, pg any) %s.Context {\n\t\t_, _ = db, pg\n\t\tvar v %s = %s\n\t\tif raw, ok := %s.CtxArg(ctx, %q); ok {\n\t\t\tvar x %s\n\t\t\tif %s.Decode([]%s.RawMessage{raw}, 0, &x) == nil {\n\t\t\t\tv = x\n\t\t\t}\n\t\t}\n\t\treturn %s.WithValue(ctx, %s, v)\n\t})\n",
			reg, types.TypeString(k.Key, nil)+"="+k.Pos, ctxPkg, g.alias("database/sql", "sql"), ctxPkg,
			ts, ve, reg, name, ts, reg, g.alias("encoding/json", "json"), ctxPkg, ke)
		h.ctxArgs = append(h.ctxArgs, ctxArg{Name: name, T: k.T, Fns: k.Fns, Vars: vars})
		h.ctxNotes = append(h.ctxNotes, fmt.Sprintf("context %s = %s (read at %s), varied over %d values as ctx %q", types.TypeString(k.Key, nil), ve, k.Pos, len(vars), name))
	}
	for _, sp := range a.ModPkgs {
		if sp.Pkg.Name() == "main" || dirs[sp.Pkg.Path()] == "" {
			continue
		}
		fn, ok := sp.Pkg.Scope().Lookup("PlotholeContext").(*types.Func)
		if !ok {
			continue
		}
		sig, ok := fn.Type().(*types.Signature)
		if !ok || sig.TypeParams() != nil || sig.Results().Len() != 1 || !isContext(sig.Results().At(0).Type()) {
			continue
		}
		switch {
		case sig.Params().Len() == 2 && isContext(sig.Params().At(0).Type()) && isSQLDB(sig.Params().At(1).Type()):
			g := genFor(sp.Pkg)
			reg := g.alias(g.regPath(), "plothole")
			ctxPkg := g.alias("context", "context")
			sqlPkg := g.alias("database/sql", "sql")
			fmt.Fprintf(bodies[sp.Pkg], "\t%s.RegisterCtx(%q, func(ctx %s.Context, db *%s.DB, _ any) %s.Context {\n\t\treturn PlotholeContext(ctx, db)\n\t})\n",
				reg, "zz_hook:"+sp.Pkg.Path(), ctxPkg, sqlPkg, ctxPkg)
			h.ctxNotes = append(h.ctxNotes, fmt.Sprintf("context hook %s.PlotholeContext(ctx, db)", sp.Pkg.Path()))
		case sig.Params().Len() == 2 && isContext(sig.Params().At(0).Type()) && isPgxPool(sig.Params().At(1).Type()):
			g := genFor(sp.Pkg)
			reg := g.alias(g.regPath(), "plothole")
			ctxPkg := g.alias("context", "context")
			sqlPkg := g.alias("database/sql", "sql")
			pgPkg := g.alias(pgxPoolPkg, "pgxpool")
			fmt.Fprintf(bodies[sp.Pkg], "\t%s.RegisterCtx(%q, func(ctx %s.Context, _ *%s.DB, pg any) %s.Context {\n\t\treturn PlotholeContext(ctx, pg.(*%s.Pool))\n\t})\n",
				reg, "zz_hook:"+sp.Pkg.Path(), ctxPkg, sqlPkg, ctxPkg, pgPkg)
			h.ctxNotes = append(h.ctxNotes, fmt.Sprintf("context hook %s.PlotholeContext(ctx, pool)", sp.Pkg.Path()))
		case sig.Params().Len() == 1 && isContext(sig.Params().At(0).Type()):
			g := genFor(sp.Pkg)
			reg := g.alias(g.regPath(), "plothole")
			ctxPkg := g.alias("context", "context")
			sqlPkg := g.alias("database/sql", "sql")
			fmt.Fprintf(bodies[sp.Pkg], "\t%s.RegisterCtx(%q, func(ctx %s.Context, _ *%s.DB, _ any) %s.Context {\n\t\treturn PlotholeContext(ctx)\n\t})\n",
				reg, "zz_hook:"+sp.Pkg.Path(), ctxPkg, sqlPkg, ctxPkg)
			h.ctxNotes = append(h.ctxNotes, fmt.Sprintf("context hook %s.PlotholeContext(ctx)", sp.Pkg.Path()))
		}
	}
	for _, sp := range a.ModPkgs {
		if sp.Pkg.Name() == "main" || dirs[sp.Pkg.Path()] == "" {
			continue
		}
		fn, ok := sp.Pkg.Scope().Lookup("PlotholeRequest").(*types.Func)
		if !ok {
			continue
		}
		sig, ok := fn.Type().(*types.Signature)
		if !ok || sig.TypeParams() != nil || sig.Results().Len() != 1 || !isHTTPRequest(sig.Results().At(0).Type()) {
			continue
		}
		var call, note string
		var needDB, needPG bool
		switch {
		case sig.Params().Len() == 2 && isHTTPRequest(sig.Params().At(0).Type()) && isSQLDB(sig.Params().At(1).Type()):
			needDB, call, note = true, "PlotholeRequest(r, db)", "PlotholeRequest(r, db)"
		case sig.Params().Len() == 2 && isHTTPRequest(sig.Params().At(0).Type()) && isPgxPool(sig.Params().At(1).Type()):
			needPG, note = true, "PlotholeRequest(r, pool)"
		case sig.Params().Len() == 1 && isHTTPRequest(sig.Params().At(0).Type()):
			call, note = "PlotholeRequest(r)", "PlotholeRequest(r)"
		default:
			continue
		}
		g := genFor(sp.Pkg)
		reg := g.alias(g.regPath(), "plothole")
		httpPkg := g.alias("net/http", "http")
		sqlPkg := g.alias("database/sql", "sql")
		dbParam, pgParam := "_", "_"
		if needDB {
			dbParam = "db"
		} else if needPG {
			pgPkg := g.alias(pgxPoolPkg, "pgxpool")
			pgParam = "pg"
			call = fmt.Sprintf("PlotholeRequest(r, pg.(*%s.Pool))", pgPkg)
		}
		fmt.Fprintf(bodies[sp.Pkg], "\t%s.RegisterReq(%q, func(r *%s.Request, %s *%s.DB, %s any) *%s.Request {\n\t\treturn %s\n\t})\n",
			reg, "zz_req:"+sp.Pkg.Path(), httpPkg, dbParam, sqlPkg, pgParam, httpPkg, call)
		h.ctxNotes = append(h.ctxNotes, fmt.Sprintf("request hook %s.%s", sp.Pkg.Path(), note))
	}
	for _, sp := range a.ModPkgs {
		if sp.Pkg.Name() == "main" || dirs[sp.Pkg.Path()] == "" {
			continue
		}
		fn, ok := sp.Pkg.Scope().Lookup("PlotholeSeed").(*types.Func)
		if !ok {
			continue
		}
		sig, ok := fn.Type().(*types.Signature)
		if !ok || sig.TypeParams() != nil || sig.Results().Len() != 1 || !isError(sig.Results().At(0).Type()) {
			continue
		}
		var call, note string
		var needCtx, needDB, needPG bool
		switch {
		case sig.Params().Len() == 1 && isSQLDB(sig.Params().At(0).Type()):
			needDB, call, note = true, "PlotholeSeed(db)", "PlotholeSeed(db)"
		case sig.Params().Len() == 2 && isContext(sig.Params().At(0).Type()) && isSQLDB(sig.Params().At(1).Type()):
			needCtx, needDB, call, note = true, true, "PlotholeSeed(ctx, db)", "PlotholeSeed(ctx, db)"
		case sig.Params().Len() == 1 && isPgxPool(sig.Params().At(0).Type()):
			needPG, note = true, "PlotholeSeed(pool)"
		case sig.Params().Len() == 2 && isContext(sig.Params().At(0).Type()) && isPgxPool(sig.Params().At(1).Type()):
			needCtx, needPG, note = true, true, "PlotholeSeed(ctx, pool)"
		default:
			continue
		}
		g := genFor(sp.Pkg)
		reg := g.alias(g.regPath(), "plothole")
		ctxPkg := g.alias("context", "context")
		sqlPkg := g.alias("database/sql", "sql")
		ctxParam, dbParam, pgParam := "_", "_", "_"
		if needCtx {
			ctxParam = "ctx"
		}
		if needDB {
			dbParam = "db"
		} else if needPG {
			pgPkg := g.alias(pgxPoolPkg, "pgxpool")
			pgParam = "pg"
			if needCtx {
				call = fmt.Sprintf("PlotholeSeed(ctx, pg.(*%s.Pool))", pgPkg)
			} else {
				call = fmt.Sprintf("PlotholeSeed(pg.(*%s.Pool))", pgPkg)
			}
		}
		seedName := strings.TrimPrefix(sp.Pkg.Path(), a.P.ModulePath+"/")
		if seedName == "" || seedName == a.P.ModulePath {
			seedName = sp.Pkg.Name()
		}
		fmt.Fprintf(bodies[sp.Pkg], "\t%s.RegisterSeed(%q, func(%s %s.Context, %s *%s.DB, %s any) error {\n\t\treturn %s\n\t})\n",
			reg, seedName, ctxParam, ctxPkg, dbParam, sqlPkg, pgParam, call)
		h.hasSeedHooks = true
		h.seedHooks = append(h.seedHooks, seedName)
		h.seedHookPos[seedName] = a.pos(fn.Pos())
		h.ctxNotes = append(h.ctxNotes, fmt.Sprintf("seed hook %s.%s", sp.Pkg.Path(), note))
	}
	if err := os.MkdirAll(work, 0o755); err != nil {
		return nil, err
	}
	for p, g := range gens {
		h.ctxNotes = append(h.ctxNotes, g.notes...)
		keys := make([]string, 0, len(g.provides))
		for k := range g.provides {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(bodies[p], "\t%s.RegisterProvider(%q, func(ctx %s.Context, db *%s.DB, pg any) any {\n\t\treturn %s(ctx, db, pg)\n\t})\n",
				g.alias(g.regPath(), "plothole"), k, g.alias("context", "context"), g.alias("database/sql", "sql"), g.provides[k])
		}
	}
	sort.Strings(h.ctxNotes)
	var pkgPaths []string
	for p, g := range gens {
		if bodies[p].Len() == 0 && len(g.helpers) == 0 {
			continue
		}
		dir := dirs[p.Path()]
		if dir == "" {
			return nil, fmt.Errorf("no directory for %s", p.Path())
		}
		src := g.file(bodies[p].String())
		local := filepath.Join(work, "pkgs", strings.TrimPrefix(p.Path(), a.P.ModulePath+"/"), "gen.go")
		if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(local, []byte(src), 0o644); err != nil {
			return nil, err
		}
		h.overlay[filepath.Join(dir, "zz_plothole_gen.go")] = local
		if bodies[p].Len() > 0 {
			pkgPaths = append(pkgPaths, p.Path())
		}
	}
	sort.Strings(pkgPaths)
	regDir := filepath.Join(a.P.Dir, "zzplothole")
	regSrc, err := renderRegistryTemplate()
	if err != nil {
		return nil, err
	}
	regLocal := filepath.Join(work, "registry.go")
	if err := os.WriteFile(regLocal, regSrc, 0o644); err != nil {
		return nil, err
	}
	h.overlay[filepath.Join(regDir, "registry.go")] = regLocal
	if a.importsValidator() {
		src, err := renderValidateTemplate()
		if err != nil {
			return nil, err
		}
		local := filepath.Join(work, "validate.go")
		if err := os.WriteFile(local, src, 0o644); err != nil {
			return nil, err
		}
		h.overlay[filepath.Join(regDir, "validate.go")] = local
	}

	runWorkDir := filepath.Join(work, "run")
	written, err := writeRuntimeFiles(runWorkDir, a.P.ModulePath, engine)
	if err != nil {
		return nil, err
	}
	for testName, local := range written {
		h.overlay[filepath.Join(regDir, "run", testName)] = local
	}
	planGenLocal := filepath.Join(runWorkDir, "plan_gen_test.go")
	if err := os.WriteFile(planGenLocal, renderPlanGenFile(filepath.Join(work, "plan.json"), pkgPaths), 0o644); err != nil {
		return nil, err
	}
	h.overlay[filepath.Join(regDir, "run", "plan_gen_test.go")] = planGenLocal
	if h.guards, err = a.instrument(entries, guards, work, a.P.ModulePath+"/zzplothole", h.overlay); err != nil {
		return nil, err
	}
	ov, err := json.MarshalIndent(map[string]any{"Replace": h.overlay}, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(work, "overlay.json"), ov, 0o644); err != nil {
		return nil, err
	}
	return h, nil
}

func (a *Analysis) usesModernc() bool {
	b, err := os.ReadFile(filepath.Join(a.P.Dir, "go.mod"))
	return err == nil && strings.Contains(string(b), "modernc.org/sqlite")
}

// importsValidator reports whether module code imports go-playground/validator, the library behind
// `validate:"..."` struct tags.
func (a *Analysis) importsValidator() bool {
	for _, sp := range a.ModPkgs {
		for _, imp := range sp.Pkg.Imports() {
			if imp.Path() == "github.com/go-playground/validator/v10" {
				return true
			}
		}
	}
	return false
}

func (a *Analysis) usesPgx() bool {
	b, err := os.ReadFile(filepath.Join(a.P.Dir, "go.mod"))
	return err == nil && strings.Contains(string(b), "github.com/jackc/pgx/v5")
}

// sanitizedChildEnv strips all PG* variables, DATABASE_URL, and optional stripKey from os.Environ
// so target code inside the harness cannot accidentally connect to an external Postgres instance.
func sanitizedChildEnv(stripKey string, extra ...string) []string {
	var out []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "PG") || k == "DATABASE_URL" || (stripKey != "" && k == stripKey) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, extra...)
}

// RunCheck checks each invariant against every relevant entrypoint from small legal pre-states
// and returns the structured Report.
func RunCheck(a *Analysis, o CheckOpts) (*Report, error) {
	t0 := time.Now()
	stderr := o.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	if ResolveEngine(o.Engine, a.P) == "postgres" {
		if !a.usesPgx() {
			return nil, fmt.Errorf("postgres engine requires github.com/jackc/pgx/v5 in target go.mod")
		}
	} else if !a.usesModernc() {
		return nil, fmt.Errorf("sqlite engine requires modernc.org/sqlite in target go.mod")
	}
	spec, err := ParseSpec(o.InvFile)
	if err != nil {
		return nil, err
	}
	if err := ambiguousInputs(a.Entries, o.ExplicitInputs); err != nil {
		return nil, err
	}
	invs, covers := spec.Invariants, spec.Covers
	// The state space (cone, root, legal pre-states) always comes from every invariant: -only
	// narrows what is checked and reported, not what the search can see. A table that gates an
	// entrypoint is often referenced by another invariant only; dropping it from the abstract
	// state would freeze it and hide paths the full run finds.
	st, err := a.openStates(o, spec)
	if err != nil {
		return nil, err
	}
	defer st.close()
	engine, schema, space, seeds, files, now, colValues := st.engine, st.schema, st.space, st.seeds, st.files, st.now, st.colValues
	if o.Only != "" {
		keep := map[string]bool{}
		for _, n := range strings.Split(o.Only, ",") {
			keep[strings.TrimSpace(n)] = true
		}
		var f []*Invariant
		for _, inv := range invs {
			if keep[inv.Name] {
				f = append(f, inv)
			}
		}
		invs = f
		if len(invs) == 0 {
			return nil, fmt.Errorf("no invariants matched -only=%q", o.Only)
		}
		var fc []*Cover
		for _, c := range covers {
			for _, inv := range invs {
				if coverAppliesTo(c, inv, invariantReadTables(inv)) {
					fc = append(fc, c)
					break
				}
			}
		}
		covers = fc
	}
	_, stateTables, focusTables := buildStateTables(space, colValues)
	parents := trackParents(schema, stateTables, st.inserted)
	numBuckets := map[string]map[string][]float64{}
	if len(o.NumericBuckets) > 0 {
		bkeys := make([]string, 0, len(o.NumericBuckets))
		for k := range o.NumericBuckets {
			bkeys = append(bkeys, k)
		}
		sort.Strings(bkeys)
		for _, k := range bkeys {
			ts := o.NumericBuckets[k]
			if len(ts) == 0 {
				continue
			}
			tab, col, ok := strings.Cut(strings.ToLower(k), ".")
			if !ok || tab == "" || col == "" {
				continue
			}
			cp := append([]float64(nil), ts...)
			sort.Float64s(cp)
			dedup := cp[:0]
			for _, v := range cp {
				if len(dedup) == 0 || dedup[len(dedup)-1] != v {
					dedup = append(dedup, v)
				}
			}
			if numBuckets[tab] == nil {
				numBuckets[tab] = map[string][]float64{}
			}
			numBuckets[tab][col] = dedup
			// Ensure bucketed columns are observed in abstract state keys.
			found := false
			for _, existing := range stateTables[tab] {
				if existing == col {
					found = true
					break
				}
			}
			if !found {
				stateTables[tab] = append(stateTables[tab], col)
			}
		}
	}
	work := o.Out
	keepWork := o.Keep || work != ""
	if work == "" {
		work, err = os.MkdirTemp("", "plothole-")
		if err != nil {
			return nil, err
		}
		defer func() {
			if !keepWork {
				os.RemoveAll(work)
			}
		}()
	}
	h, err := a.generate(work, st.entries, engine, o.Guards)
	if err != nil {
		return nil, err
	}
	if o.OnlySeedFiles && len(seeds) == 0 && !h.hasSeedHooks {
		return nil, fmt.Errorf("seeds.only_files is true, but no seeds.files or PlotholeSeed hooks were found")
	}
	// idempotency matchers & clock configuration
	var idemRes []*regexp.Regexp
	for _, pat := range o.Checks.Idempotency {
		pat = strings.TrimSpace(pat)
		if pat == "" {
			continue
		}
		re, err := regexp.Compile(pat)
		if err != nil {
			return nil, fmt.Errorf("checks.idempotency (%q): %w", pat, err)
		}
		idemRes = append(idemRes, re)
	}
	isIdempotent := func(key string) bool {
		for _, re := range idemRes {
			if re.MatchString(key) {
				return true
			}
		}
		return false
	}

	clockStepDur := o.Checks.Clock.StepDuration
	clockStepLabel := strings.TrimSpace(o.Checks.Clock.Step)
	if clockStepDur == 0 && clockStepLabel != "" {
		d, err := time.ParseDuration(clockStepLabel)
		if err != nil {
			return nil, fmt.Errorf("checks.clock.step: %w", err)
		}
		if d <= 0 {
			return nil, fmt.Errorf("checks.clock.step must be > 0")
		}
		clockStepDur = d
	}
	if clockStepLabel == "" && clockStepDur > 0 {
		clockStepLabel = clockStepDur.String()
	}
	clockMaxSteps := 0
	if clockStepDur > 0 {
		clockMaxSteps = 2
		if o.Checks.Clock.MaxSteps != nil {
			if *o.Checks.Clock.MaxSteps < 0 {
				return nil, fmt.Errorf("checks.clock.max_steps must be >= 0")
			}
			clockMaxSteps = *o.Checks.Clock.MaxSteps
		}
	}

	if o.NoLegal {
		var initSeeds []Seed
		for _, s := range seeds {
			if s.Initial {
				initSeeds = append(initSeeds, s)
			}
		}
		seeds = initSeeds
	}
	// actions
	var actions []planAction
	var synths []*synthEntry
	var sqlDBT, pgxPoolT types.Type
	if len(h.entries) > 0 {
		cg := newCodeGen(a, h.entries[0].Pkg)
		sqlDBT = cg.sqlDBType()
		pgxPoolT = cg.pgxPoolType()
	}
	clockEnabled := clockStepDur > 0 && clockMaxSteps > 0
	for _, e := range h.entries {
		ig := newInputGen(schema, e, a.consts, colValues, o.ExplicitInputs, space.Root)
		ig.clockEnabled = clockEnabled
		ig.guards = o.Guards
		ig.genNamed = a.genNamed
		ig.fieldConsts, ig.fieldBlank, ig.textSets = a.fieldConsts, a.fieldBlank, a.textSets
		ig.sqlDBT = sqlDBT
		ig.pgxPoolT = pgxPoolT
		rawActs := ig.actions(e, o.ArgVariants)
		payloads := ctxPayloads(h.ctxArgs, e)
		static := withCtx(rawActs, ig.corrBase, payloads)
		for _, act := range static {
			actions = append(actions, planAction{
				Entry:       e.Key,
				Args:        act.Args,
				Ctx:         act.Ctx,
				WriteTables: e.WriteTableList(),
				ReadTables:  e.ReadTableList(),
			})
		}
		se := newSynthEntry(ig, e, static, payloads)
		se.given = len(o.ExplicitInputs[e.Key]) > 0
		synths = append(synths, se)
	}
	bin := filepath.Join(work, "plothole.test")
	build := exec.Command("go", "test", "-c", "-tags", "plothole", "-vet=off", "-overlay", filepath.Join(work, "overlay.json"), "-o", bin, "./zzplothole/run")
	build.Dir = a.P.Dir
	if out, err := build.CombinedOutput(); err != nil {
		keepWork = true
		return nil, fmt.Errorf("harness build failed (kept in %s):\n%s", work, a.P.hookPaths(string(out)))
	}
	runCtx, stopSig := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSig()
	// newRun prepares one run of the harness binary on a plan.
	newRun := func(pl plan, kill time.Duration) (*exec.Cmd, context.CancelFunc, error) {
		pb, err := json.Marshal(pl)
		if err != nil {
			return nil, nil, err
		}
		if err := os.WriteFile(filepath.Join(work, "plan.json"), pb, 0o644); err != nil {
			return nil, nil, err
		}
		ctx, cancel := context.WithCancel(runCtx)
		if kill > 0 {
			ctx, cancel = context.WithTimeout(runCtx, kill)
		}
		run := exec.CommandContext(ctx, bin, "-test.run", "^TestPlothole$", "-test.v", "-test.timeout", "0")
		run.Dir = work
		if engine == "postgres" {
			run.Env = sanitizedChildEnv(st.dsnEnv, "PLOTHOLE_PG_ADMIN_DSN="+st.pg.ResolvedAdminDSN())
		} else {
			run.Env = sanitizedChildEnv("")
		}
		buf := &syncBuffer{}
		run.Stdout, run.Stderr = buf, buf
		if o.Verbose {
			run.Stderr = io.MultiWriter(buf, stderr)
		}
		return run, cancel, nil
	}
	runPlan := func(pl plan, kill time.Duration) (*results, error) {
		run, cancel, err := newRun(pl, kill)
		if err != nil {
			return nil, err
		}
		defer cancel()
		if err := run.Run(); err != nil {
			keepWork = true
			runOut := run.Stdout.(*syncBuffer).Bytes()
			os.WriteFile(filepath.Join(work, "run.log"), runOut, 0o644)
			return nil, fmt.Errorf("harness run failed (%v); log in %s/run.log:\n%s", err, work, tail(string(runOut), 30))
		}
		return loadResults(pl.Out)
	}
	workers := o.Workers
	if workers <= 0 {
		workers = runtime.NumCPU()
	}
	if engine == "postgres" {
		pgMax := o.Postgres.MaxWorkers
		if pgMax <= 0 {
			pgMax = 4
		}
		if workers > pgMax {
			workers = pgMax
		}
	}
	maxRows := map[string]int{}
	for _, ct := range space.Tables {
		switch {
		case ct.T.Name == space.Root:
			maxRows[ct.T.Name] = 2
		case ct.Depth >= 1:
			maxRows[ct.T.Name] = 4
		}
	}
	for _, t := range parents {
		maxRows[t] = 3
	}
	// a history gets a row with every step: with room for four rows no order gets past its fourth
	for t := range maxRows {
		if t != space.Root && a.P.onlyInserts(t) {
			maxRows[t] = 12
		}
	}
	tablePKs, tableFKs := map[string][]string{}, map[string]map[string]string{}
	for _, tname := range schema.Order {
		if tb := schema.Tables[tname]; tb != nil && !tb.View {
			for _, pkc := range tb.PKCols() {
				tablePKs[tname] = append(tablePKs[tname], pkc.Name)
			}
			for _, fk := range tb.FKs {
				if len(fk.Cols) == 1 {
					if tableFKs[tname] == nil {
						tableFKs[tname] = map[string]string{}
					}
					tableFKs[tname][fk.Cols[0]] = fk.RefTable
				}
			}
		}
	}
	pl := plan{
		Engine:           engine,
		TablePKs:         tablePKs,
		TableFKs:         tableFKs,
		DisableRacePrune: hasImplicitSideEffects(files),
		Faults:           o.Faults,
		Guards:           o.Guards,
		MaxRows:          maxRows,
		Schema:           files,
		StateTables:      stateTables,
		Judged:           st.judged(),
		FocusTables:      focusTables,
		RootTables:       map[string][]string{space.Root: focusTables[space.Root]},
		LogTables:        o.LogTables,
		NumericBuckets:   numBuckets,
		Depth:            1,
		MaxStates:        1 << 30,
		ReachDepth:       o.Reach,
		ReachStates:      o.ReachMax,
		RaceStates:       o.Race,
		NoLegal:          o.NoLegal,
		ClockBase:        now.Format(time.RFC3339),
		ClockStepMS:      clockStepDur.Milliseconds(),
		ClockStepLabel:   clockStepLabel,
		ClockMaxSteps:    clockMaxSteps,
		Workers:          workers,
		TimeoutMS:        5000,
		Out:              filepath.Join(work, "results.jsonl"),
		TmpDir:           work,
		MaxViolEx:        3,
	}
	if engine == "postgres" {
		pl.PGTemplateDB = st.pg.TemplateDB
		pl.PGPrefix = st.pg.Prefix
		pl.TopoTables = schema.TopoOrder()
		intraTx := true
		if o.Postgres.IntraTxRaces != nil {
			intraTx = *o.Postgres.IntraTxRaces
		}
		pl.IntraTxRaces = intraTx
		ltStr := o.Postgres.LockTimeout
		if ltStr == "" {
			ltStr = "2s"
		}
		if d, err := time.ParseDuration(ltStr); err == nil && d > 0 {
			pl.LockTimeout = fmt.Sprintf("%dms", d.Milliseconds())
		} else {
			pl.LockTimeout = "2000ms"
		}
	}
	preSeen := map[string]bool{}
	for _, inv := range invs {
		pl.Invariants = append(pl.Invariants, planInv{inv.Name, inv.SQL})
		for _, t := range inv.Refs.Pre {
			if !preSeen[t] {
				preSeen[t] = true
				pl.PreTables = append(pl.PreTables, t)
			}
		}
	}
	for _, c := range covers {
		pl.Covers = append(pl.Covers, planCover{Name: c.Name, SQL: c.SQL})
	}
	var learned []ReportArguments
	keep := st.fileSeeds                            // how many of the first seeds max_runs cannot cut
	more, had := &refill{st: st}, map[string]bool{} // had: the judged tables that got a row
	if (o.Synthesize || o.ArgsOnly) && len(synths) > 0 {
		budget := 5 * time.Minute
		if o.Timeout > 0 {
			budget = min(budget, o.Timeout*2/5)
		}
		y := &synthesizer{entries: synths, limit: o.ArgVariants, until: time.Now().Add(budget), keep: budget / 4, slow: engine == "postgres", log: func(f string, args ...any) {
			if o.Verbose {
				fmt.Fprintf(stderr, "plothole: "+f+"\n", args...)
			}
		}}
		pp := pl
		pp.Session, pp.Actions, pp.Seeds = true, nil, nil
		for _, s := range seeds {
			if s.Initial {
				pp.Seeds = append(pp.Seeds, s)
			}
		}
		pp.Covers, pp.NoLegal, pp.RaceStates, pp.ClockActionIdx = nil, true, 0, -1
		pp.TimeoutMS = 1500
		pp.Out = filepath.Join(work, "probe.jsonl")
		sess, err := startSession(newRun, pp, budget+time.Minute)
		if err != nil {
			return nil, err
		}
		y.probe = sess.ask
		if o.Reach > 0 && !o.OnlySeedFiles {
			y.refill = func() (bool, error) {
				maps.Copy(had, sess.tables)
				changed, err := more.next(had)
				if err != nil {
					h.ctxNotes = append(h.ctxNotes, "no initial state for the tables that stayed empty: "+oneLine(err.Error()))
				}
				if !changed || y.until.Add(-y.keep).Before(time.Now()) {
					return false, nil
				}
				if err := sess.close(); err != nil {
					sess = nil
					return false, err
				}
				again := pp
				again.Seeds = append(slices.Clone(pp.Seeds), *more.seed)
				if sess, err = startSession(newRun, again, time.Until(y.until)+time.Minute); err != nil {
					return false, err
				}
				y.probe = sess.ask
				return true, nil
			}
		}
		err = y.run()
		if sess != nil {
			maps.Copy(had, sess.tables)
			if cerr := sess.close(); err == nil {
				err = cerr
			}
		}
		if more.seed != nil {
			at := 0
			for at < len(seeds) && seeds[at].Initial {
				at++
			}
			seeds = slices.Insert(slices.Clone(seeds), at, *more.seed)
			keep = max(keep, at) + 1
			space.Initial++
			space.Kept++
		}
		if err != nil {
			// what was learned so far still stands; the check itself will show a broken harness
			y.cut = "learning arguments stopped early: " + err.Error()
			if o.ArgsOnly {
				return nil, errors.New(y.cut)
			}
			for _, s := range synths {
				s.choose(nil, o.ArgVariants)
			}
		}
		if h.learnCut = y.cut; y.cut != "" {
			h.ctxNotes = append(h.ctxNotes, y.cut)
		}
		actions = nil
		for _, s := range synths {
			actions = append(actions, s.actions()...)
			learned = append(learned, s.report())
		}
	}
	if o.ArgsOnly {
		rep := &Report{SchemaVersion: ReportSchemaVersion, Arguments: learned, ContextNotes: append(h.ctxNotes, more.notes(had)...)}
		if space.Fallback {
			rep.ContextNotes = append(rep.ContextNotes, space.bootstrapNote())
		}
		rep.addUnwired(h)
		return rep, nil
	}
	for i := range actions {
		actions[i].Idempotent = isIdempotent(actions[i].Entry)
	}
	if len(seeds)*len(actions) > o.MaxRuns && len(actions) > 0 {
		n := o.MaxRuns / len(actions)
		if n < 1 {
			n = 1
		}
		if n < keep {
			n = keep
		}
		if n < len(seeds) {
			seeds = seeds[:n] // file seeds and what refill added are first and preserved; synthetic prefix stays stratified
		}
	}
	clockActionIdx := -1
	var clockStepMS int64
	if clockStepDur > 0 && clockMaxSteps > 0 {
		clockActionIdx = len(actions)
		actions = append(actions, planAction{Entry: AdvanceClockEntry})
		clockStepMS = clockStepDur.Milliseconds()
		if clockStepMS <= 0 {
			clockStepMS = 1
		}
	}
	entryOf := map[string]*Entry{}
	for _, e := range h.entries {
		entryOf[e.Key] = e
	}
	for _, l := range spec.Leaves {
		if o.Only != "" || o.Guards {
			break
		}
		p := planLeave{Name: l.Name, SQL: l.SQL, Tables: slices.Clone(l.Refs.Tables)}
		// what makes a job move on is often a row of the job: its accepted offer
		for _, tn := range schema.Order {
			if t := schema.Tables[tn]; !slices.Contains(p.Tables, tn) && slices.ContainsFunc(t.FKs, func(fk *FK) bool { return slices.Contains(l.Refs.Tables, fk.RefTable) }) {
				p.Tables = append(p.Tables, tn)
			}
		}
		var writers []int
		for i, act := range actions {
			e := entryOf[act.Entry] // the clock is no entrypoint
			writes := e != nil && slices.ContainsFunc(l.Refs.Tables, e.WritesTable)
			if writes {
				writers = append(writers, i)
			}
			if len(l.By) == 0 && act.Lead && writes || slices.ContainsFunc(l.By, func(by string) bool { return namesEntry(by, act.Entry) }) {
				p.Actions = append(p.Actions, i)
			}
		}
		if len(p.Actions) == 0 && len(l.By) > 0 {
			return nil, fmt.Errorf("leaves %q: no checked entrypoint is named %s", l.Name, strings.Join(l.By, ", "))
		}
		if len(p.Actions) == 0 { // no call is known to work: try what there is
			p.Actions = writers
		}
		pl.Leaves = append(pl.Leaves, p)
	}
	pl.Seeds, pl.Actions, pl.ClockActionIdx, pl.ClockStepMS = seeds, actions, clockActionIdx, clockStepMS
	if o.Timeout > 0 {
		// the harness stops starting runs at the deadline and reports what it did; the
		// process is killed only if it overruns that by a lot
		pl.DeadlineMS = t0.Add(o.Timeout).UnixMilli()
	}
	if o.Verbose {
		fmt.Fprintf(stderr, "generated harness in %s: %d wired entrypoints (%d unwired), %d actions, %d pre-states\n", work, len(h.entries), len(h.unwired), len(actions), len(seeds))
	}
	tb := time.Now()
	kill := time.Duration(0)
	if o.Timeout > 0 {
		kill = o.Timeout + 5*time.Minute
	}
	res, err := runPlan(pl, kill)
	if err != nil {
		return nil, err
	}
	maps.Copy(had, res.tables)
	h.ctxNotes = append(h.ctxNotes, more.notes(had)...)
	if o.Guards {
		rep := &Report{SchemaVersion: ReportSchemaVersion, ContextNotes: h.ctxNotes, Entrypoints: len(h.entries)}
		rep.Guards = res.reportGuards(h.guards, a.P.Queries, actions, focusColumns(space), a)
		for _, inv := range invs {
			if msg := res.unjudged[inv.Name]; msg != "" {
				rep.ContextNotes = append(rep.ContextNotes, fmt.Sprintf("the query of %s failed in some state, so a rule it watches may show as unwatched: %s", inv.Name, oneLine(msg)))
			}
		}
		if res.partial {
			rep.ContextNotes = append(rep.ContextNotes, "the time budget ran out: more time trips more rules (-timeout)")
		}
		return rep, nil
	}
	rep := buildReportWithCovers(invs, covers, space, seeds, actions, h, res, time.Since(t0), time.Since(tb), o.Policy)
	rep.RaceStats.IntraTx = pl.IntraTxRaces
	rep.addLeaves(spec.Leaves, res, actions, h.entries, focusColumns(space), o.Policy)
	rep.addInitialStates(seeds, h, a.P.Dir)
	rep.Arguments = learned
	if space.Fallback {
		rep.ContextNotes = append(rep.ContextNotes, space.bootstrapNote())
	}
	if !o.Synthesize && o.Reach > 0 && !o.OnlySeedFiles {
		rep.Warnings = append(rep.Warnings, st.emptyWarnings(res.tables)...)
	}
	rep.Warnings = append(rep.Warnings, validateOptsAgainstSchema(schema, a.Entries, o)...)
	return rep, nil
}

func expandSpecViews(s *Schema, invs []*Invariant, covers []*Cover, leaves []*Leave) {
	for _, inv := range invs {
		s.resolveBare(inv.Refs)
		s.expandViews(inv.Refs)
	}
	for _, c := range covers {
		s.resolveBare(c.Refs)
		s.expandViews(c.Refs)
	}
	for _, l := range leaves {
		s.resolveBare(l.Refs)
		s.expandViews(l.Refs)
	}
}

// trackParents adds to the abstract state how many rows the tables referenced by the tracked ones
// have, when a checked entrypoint creates them: a booking needs a staff member first, and a state
// where one exists is a different state even if no invariant mentions staff.
func trackParents(s *Schema, stateTables map[string][]string, inserted map[string]bool) []string {
	var out, queue []string
	for t := range stateTables {
		queue = append(queue, t)
	}
	sort.Strings(queue)
	for len(queue) > 0 {
		t := s.Tables[queue[0]]
		queue = queue[1:]
		if t == nil {
			continue
		}
		for _, fk := range t.FKs {
			rt := s.Tables[fk.RefTable]
			if rt == nil || stateTables[rt.Name] != nil || !inserted[rt.Name] || len(rt.PKCols()) == 0 {
				continue
			}
			stateTables[rt.Name] = []string{"set:" + rt.PKCols()[0].Name}
			out = append(out, rt.Name)
			queue = append(queue, rt.Name)
		}
	}
	return out
}

func buildStateTables(space *SeedSpace, colValues map[string][]string) (map[string]bool, map[string][]string, map[string][]string) {
	cone := map[string]bool{}
	stateTables := map[string][]string{}
	focusTables := map[string][]string{}
	for _, ct := range space.Tables {
		cone[ct.T.Name] = true
		var cols []string
		have := map[string]bool{}
		for _, c := range ct.Vars {
			have[c.Name] = true
			if isTemporalStateCol(c, colValues[ct.T.Name+"."+c.Name]) {
				cols = append(cols, "set:"+c.Name)
			} else {
				cols = append(cols, c.Name)
			}
		}
		if ct.FKCol != nil {
			have[ct.FKCol.Name] = true
			cols = append(cols, ct.FKCol.Name)
		}
		focusTables[ct.T.Name] = append([]string(nil), cols...)
		// the abstract state also tracks the other enumerated columns and whether
		// timestamps/references are set, so stale fields survive deduplication
		for _, c := range ct.T.Columns {
			if have[c.Name] || c.PK {
				continue
			}
			cv := colValues[ct.T.Name+"."+c.Name]
			switch {
			case isTemporalStateCol(c, cv):
				if !c.NotNull {
					cols = append(cols, "set:"+c.Name)
				}
			case len(c.Domain) > 0 || len(cv) > 0:
				cols = append(cols, c.Name)
			case !c.NotNull && c.FKTable != "":
				cols = append(cols, "set:"+c.Name)
			}
		}
		stateTables[ct.T.Name] = cols
	}
	return cone, stateTables, focusTables
}

// ambiguousInputs refuses an inputs: key that several entrypoints share: guessing one would leave
// the others without the arguments the person thinks they gave.
func ambiguousInputs(entries []*Entry, inputs map[string][][]any) error {
	keys := make([]string, 0, len(inputs))
	for k := range inputs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		var options []string
		for _, e := range entries {
			if e.Key == k {
				options = nil
				break
			}
			if e.shortKey() == k {
				options = append(options, e.Key)
			}
		}
		if len(options) > 0 {
			return fmt.Errorf("inputs: %q names more than one entrypoint; use one of: %s", k, strings.Join(options, ", "))
		}
	}
	return nil
}

func validateOptsAgainstSchema(schema *Schema, entries []*Entry, o CheckOpts) []string {
	var warnings []string
	entrySet := map[string]bool{}
	for _, e := range entries {
		entrySet[e.Key] = true
	}
	checkTableCol := func(section, key string) {
		tbl, col, ok := strings.Cut(strings.ToLower(strings.TrimSpace(key)), ".")
		if !ok {
			return
		}
		t := schema.Tables[tbl]
		if t == nil {
			warnings = append(warnings, fmt.Sprintf("%s references unknown table %q", section, tbl))
			return
		}
		if t.ByName[col] == nil {
			warnings = append(warnings, fmt.Sprintf("%s references unknown column %q.%q", section, tbl, col))
		}
	}
	for k := range o.ColumnValues {
		checkTableCol("seeds.column_values", k)
	}
	for k := range o.NumericBuckets {
		checkTableCol("state.numeric_buckets", k)
	}
	for _, t := range o.LogTables {
		lt := strings.ToLower(strings.TrimSpace(t))
		if schema.Tables[lt] == nil {
			warnings = append(warnings, fmt.Sprintf("state.log_tables references unknown table %q", lt))
		}
	}
	for k := range o.ExplicitInputs {
		if !entrySet[k] {
			warnings = append(warnings, fmt.Sprintf("inputs references unknown entrypoint %q", k))
		}
	}
	for _, pat := range o.Checks.Idempotency {
		pat = strings.TrimSpace(pat)
		if pat == "" {
			continue
		}
		re, err := regexp.Compile(pat)
		if err != nil {
			continue
		}
		matched := false
		for _, e := range entries {
			if re.MatchString(e.Key) {
				matched = true
				break
			}
		}
		if !matched {
			warnings = append(warnings, fmt.Sprintf("checks.idempotency pattern %q matched no entrypoints", pat))
		}
	}
	sort.Strings(warnings)
	return warnings
}

func tail(s string, n int) string {
	ls := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(ls) > n {
		ls = ls[len(ls)-n:]
	}
	return strings.Join(ls, "\n")
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf.Bytes()...)
}

var (
	reSchemaTrigger = regexp.MustCompile(`(?i)\bCREATE\s+(?:OR\s+REPLACE\s+)?(?:TEMP(?:ORARY)?\s+)?(?:CONSTRAINT\s+)?TRIGGER\b`)
	reSchemaCascade = regexp.MustCompile(`(?i)\bON\s+(?:DELETE|UPDATE)\s+(?:CASCADE|SET\s+(?:NULL|DEFAULT))\b`)
)

// hasImplicitSideEffects reports whether the schema defines triggers or cascading FK actions
// that can modify tables not listed in an entrypoint's static WriteTables/ReadTables.
func hasImplicitSideEffects(schemaFiles []string) bool {
	for _, sql := range schemaFiles {
		if reSchemaTrigger.MatchString(sql) || reSchemaCascade.MatchString(sql) {
			return true
		}
	}
	return false
}

// onlyInserts reports whether the queries add rows to table and never change or remove one.
func (p *Project) onlyInserts(table string) bool {
	found := false
	for _, q := range p.Queries {
		for _, d := range q.DML {
			if !strings.EqualFold(d.Table, table) {
				continue
			}
			if d.Kind != "INSERT" || d.Upsert {
				return false
			}
			found = true
		}
	}
	return found
}

func (p *Project) inserts() []*DML {
	var out []*DML
	for _, q := range p.Queries {
		for _, d := range q.DML {
			if d.Kind == "INSERT" {
				out = append(out, d)
			}
		}
	}
	return out
}
