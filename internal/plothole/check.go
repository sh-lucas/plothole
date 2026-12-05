package plothole

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/tools/go/packages"
)

type CheckOpts struct {
	InvFile     string
	Only        string
	MaxRuns     int
	MaxSeeds    int
	Workers     int
	Keep        bool
	Verbose     bool
	Out         string
	Timeout     time.Duration
	Reach       int       // reachability search depth from initial states (0 = off)
	ReachMax    int       // max states expanded by the search
	Entries     string    // regexp: only entrypoints whose key matches
	Race        int       // reachable states used for the interleaving search (0 = off)
	ArgVariants int       // max argument lists per entrypoint
	NoLegal     bool      // skip phase 2 (one step from unreached legal pre-states)
	Stdout      io.Writer // report destination (default: os.Stdout)
	Stderr      io.Writer // verbose progress destination (default: os.Stderr)
}

//go:embed templates/harness_runtime.go.txt
var runtimeSrc string

//go:embed templates/registry.go.txt
var registrySrc string

type plan struct {
	Schema      []string            `json:"schema"`
	Invariants  []planInv           `json:"invariants"`
	StateTables map[string][]string `json:"state_tables"`
	FocusTables map[string][]string `json:"focus_tables"`
	PreTables   []string            `json:"pre_tables"`
	RootTables  map[string][]string `json:"root_tables"`
	LogTables   []string            `json:"log_tables"`
	Seeds       []Seed              `json:"seeds"`
	Actions     []planAction        `json:"actions"`
	Depth       int                 `json:"depth"`
	MaxStates   int                 `json:"max_states"`
	ReachDepth  int                 `json:"reach_depth"`
	ReachStates int                 `json:"reach_states"`
	RaceStates  int                 `json:"race_states"`
	NoLegal     bool                `json:"no_legal"`
	DeadlineMS  int64               `json:"deadline_ms"`
	MaxRows     map[string]int      `json:"max_rows"`
	Workers     int                 `json:"workers"`
	TimeoutMS   int                 `json:"timeout_ms"`
	Out         string              `json:"out"`
	TmpDir      string              `json:"tmpdir"`
	MaxViolEx   int                 `json:"max_viol_examples"`
}

type planInv struct {
	Name string `json:"name"`
	SQL  string `json:"sql"`
}

type planAction struct {
	Entry string            `json:"entry"`
	Args  []json.RawMessage `json:"args"`
}

// harness is everything generated for one check.
type harness struct {
	dir      string
	overlay  map[string]string // target path -> generated file
	entries  []*Entry
	unwired  map[string]string // entry key -> reason
	ctxNotes []string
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

func (a *Analysis) generate(work string, entries []*Entry) (*harness, error) {
	h := &harness{dir: work, overlay: map[string]string{}, unwired: map[string]string{}}
	dirs := a.pkgDirs()
	gens := map[*types.Package]*codeGen{}
	bodies := map[*types.Package]*strings.Builder{}
	genFor := func(p *types.Package) *codeGen {
		if gens[p] == nil {
			gens[p] = newCodeGen(a, p)
			bodies[p] = &strings.Builder{}
		}
		return gens[p]
	}
	for _, e := range entries {
		g := genFor(e.Pkg)
		save := map[string]string{}
		for k, v := range g.imports {
			save[k] = v
		}
		src, err := g.entryWrapper(e)
		if err != nil {
			g.imports = save
			h.unwired[e.Key] = err.Error()
			continue
		}
		bodies[e.Pkg].WriteString(src)
		h.entries = append(h.entries, e)
	}
	for _, k := range a.ctxKeys() {
		g := genFor(k.Pkg)
		save := map[string]string{}
		for kk, v := range g.imports {
			save[kk] = v
		}
		ke, ok1 := g.keyExpr(k)
		ve, ok2 := g.value(k.T, 0)
		if !ok1 || !ok2 {
			g.imports = save
			h.ctxNotes = append(h.ctxNotes, fmt.Sprintf("context value %s at %s: not expressible", types.TypeString(k.T, nil), k.Pos))
			continue
		}
		reg := g.alias(g.regPath(), "plothole")
		fmt.Fprintf(bodies[k.Pkg], "\t%s.RegisterCtx(%q, func(ctx %s.Context, db *%s.DB) %s.Context {\n\t\treturn %s.WithValue(ctx, %s, %s)\n\t})\n",
			reg, types.TypeString(k.Key, nil)+"="+k.Pos, g.alias("context", "context"), g.alias("database/sql", "sql"), g.alias("context", "context"), g.alias("context", "context"), ke, ve)
		h.ctxNotes = append(h.ctxNotes, fmt.Sprintf("context %s = %s (read at %s)", types.TypeString(k.Key, nil), ve, k.Pos))
	}
	if err := os.MkdirAll(work, 0o755); err != nil {
		return nil, err
	}
	var pkgPaths []string
	for p, g := range gens {
		if bodies[p].Len() == 0 {
			continue
		}
		dir := dirs[p.Path()]
		if dir == "" {
			return nil, fmt.Errorf("no directory for %s", p.Path())
		}
		src := g.file(bodies[p].String())
		name := strings.ReplaceAll(strings.TrimPrefix(p.Path(), a.P.ModulePath+"/"), "/", "_") + ".go"
		local := filepath.Join(work, "pkgs", name)
		if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(local, []byte(src), 0o644); err != nil {
			return nil, err
		}
		h.overlay[filepath.Join(dir, "zz_plothole_gen.go")] = local
		pkgPaths = append(pkgPaths, p.Path())
	}
	sort.Strings(pkgPaths)
	regDir := filepath.Join(a.P.Dir, "zzplothole")
	regLocal := filepath.Join(work, "registry.go")
	if err := os.WriteFile(regLocal, []byte(registrySrc), 0o644); err != nil {
		return nil, err
	}
	h.overlay[filepath.Join(regDir, "registry.go")] = regLocal
	var rb strings.Builder
	rb.WriteString("// Code generated by plothole. DO NOT EDIT.\n\npackage run\n\nimport (\n")
	for _, imp := range []string{"context", "database/sql", "database/sql/driver", "encoding/json", "fmt", "io", "log", "log/slog", "os", "path/filepath", "regexp", "sort", "strings", "sync", "sync/atomic", "testing", "time"} {
		fmt.Fprintf(&rb, "\t%q\n", imp)
	}
	fmt.Fprintf(&rb, "\n\tzzplothole %q\n\t_ \"modernc.org/sqlite\"\n", a.P.ModulePath+"/zzplothole")
	for _, p := range pkgPaths {
		fmt.Fprintf(&rb, "\t_ %q\n", p)
	}
	fmt.Fprintf(&rb, ")\n\nconst plotholePlanFile = %q\n", filepath.Join(work, "plan.json"))
	rb.WriteString(runtimeSrc)
	runLocal := filepath.Join(work, "run_test.go")
	if err := os.WriteFile(runLocal, []byte(rb.String()), 0o644); err != nil {
		return nil, err
	}
	h.overlay[filepath.Join(regDir, "run", "run_test.go")] = runLocal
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

// RunCheck checks each invariant against every relevant entrypoint from small legal pre-states.
func RunCheck(a *Analysis, o CheckOpts) error {
	t0 := time.Now()
	stdout := o.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	stderr := o.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	if !a.usesModernc() {
		return fmt.Errorf("POC limitation: the target must use modernc.org/sqlite")
	}
	invs, err := ParseInvariants(o.InvFile)
	if err != nil {
		return err
	}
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
			return fmt.Errorf("no invariants matched -only=%q", o.Only)
		}
	}
	files, err := a.P.SchemaSQLText()
	if err != nil {
		return err
	}
	schema, sdb, err := LoadSchema(files)
	if err != nil {
		return err
	}
	defer sdb.Close()
	now := time.Now().UTC().Truncate(time.Second)
	sg := &SeedGen{S: schema, Invs: invs, Now: now.Format("2006-01-02 15:04:05"), MaxChildren: 2, MaxSeeds: o.MaxSeeds, MaxCand: 2000000, Pref: CodePrefs(a.P), Inserts: a.P.inserts()}
	seeds, space, err := sg.Generate(sdb)
	if err != nil {
		return err
	}
	cone := map[string]bool{}
	stateTables := map[string][]string{}
	focusTables := map[string][]string{}
	for _, ct := range space.Tables {
		cone[ct.T.Name] = true
		var cols []string
		for _, c := range ct.Vars {
			cols = append(cols, c.Name)
		}
		if ct.FKCol != nil {
			cols = append(cols, ct.FKCol.Name)
		}
		focusTables[ct.T.Name] = append([]string(nil), cols...)
		// the abstract state also tracks the other enumerated columns and whether
		// timestamps/references are set, so stale fields survive deduplication
		have := map[string]bool{}
		for _, c := range cols {
			have[c] = true
		}
		for _, c := range ct.T.Columns {
			if have[c.Name] || c.PK {
				continue
			}
			switch {
			case len(c.Domain) > 0:
				cols = append(cols, c.Name)
			case !c.NotNull && (c.FKTable != "" || reTimeCol.MatchString(c.Name)):
				cols = append(cols, "set:"+c.Name)
			}
		}
		stateTables[ct.T.Name] = cols
	}
	var entryRe *regexp.Regexp
	if o.Entries != "" {
		if entryRe, err = regexp.Compile(o.Entries); err != nil {
			return fmt.Errorf("-entries: %w", err)
		}
	}
	var relevant []*Entry
	for _, e := range a.Entries {
		if entryRe != nil && !entryRe.MatchString(e.Key) {
			continue
		}
		for _, q := range e.Writes {
			if cone[q.DML.Table] {
				relevant = append(relevant, e)
				break
			}
		}
	}
	work := o.Out
	keepWork := o.Keep || work != ""
	if work == "" {
		work, err = os.MkdirTemp("", "plothole-")
		if err != nil {
			return err
		}
		defer func() {
			if !keepWork {
				os.RemoveAll(work)
			}
		}()
	}
	h, err := a.generate(work, relevant)
	if err != nil {
		return err
	}
	// actions
	var actions []planAction
	actEntry := map[int]*Entry{}
	for _, e := range h.entries {
		ig := newInputGen(schema, e, a.consts)
		for _, args := range ig.actions(e, o.ArgVariants) {
			actEntry[len(actions)] = e
			actions = append(actions, planAction{Entry: e.Key, Args: args})
		}
	}
	if len(seeds)*len(actions) > o.MaxRuns && len(actions) > 0 {
		n := o.MaxRuns / len(actions)
		if n < 1 {
			n = 1
		}
		if n < len(seeds) {
			seeds = seeds[:n] // seeds are interleaved by root state: a prefix stays stratified
		}
	}
	workers := o.Workers
	if workers <= 0 {
		workers = runtime.NumCPU()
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
	pl := plan{MaxRows: maxRows, Schema: files, StateTables: stateTables, FocusTables: focusTables, RootTables: map[string][]string{space.Root: focusTables[space.Root]}, Seeds: seeds, Actions: actions, Depth: 1, MaxStates: 1 << 30, ReachDepth: o.Reach, ReachStates: o.ReachMax, RaceStates: o.Race, NoLegal: o.NoLegal,
		Workers: workers, TimeoutMS: 5000, Out: filepath.Join(work, "results.jsonl"), TmpDir: work, MaxViolEx: 3}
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
	if o.Timeout > 0 {
		// the harness stops starting runs at the deadline and reports what it did; the
		// process is killed only if it overruns that by a lot
		pl.DeadlineMS = time.Now().Add(o.Timeout).UnixMilli()
	}
	pb, err := json.Marshal(pl)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(work, "plan.json"), pb, 0o644); err != nil {
		return err
	}
	if o.Verbose {
		fmt.Fprintf(stderr, "generated harness in %s: %d wired entrypoints (%d unwired), %d actions, %d pre-states\n", work, len(h.entries), len(h.unwired), len(actions), len(seeds))
	}
	bin := filepath.Join(work, "plothole.test")
	build := exec.Command("go", "test", "-c", "-vet=off", "-overlay", filepath.Join(work, "overlay.json"), "-o", bin, "./zzplothole/run")
	build.Dir = a.P.Dir
	if out, err := build.CombinedOutput(); err != nil {
		keepWork = true
		return fmt.Errorf("harness build failed (kept in %s):\n%s", work, out)
	}
	tb := time.Now()
	ctx := context.Background()
	if o.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, o.Timeout+5*time.Minute)
		defer cancel()
	}
	run := exec.CommandContext(ctx, bin, "-test.run", "^TestPlothole$", "-test.v", "-test.timeout", "0")
	run.Dir = work
	var runBuf syncBuffer
	run.Stdout = &runBuf
	run.Stderr = &runBuf
	if o.Verbose {
		run.Stderr = io.MultiWriter(&runBuf, stderr)
	}
	err = run.Run()
	runOut := runBuf.Bytes()
	if err != nil {
		keepWork = true
		os.WriteFile(filepath.Join(work, "run.log"), runOut, 0o644)
		return fmt.Errorf("harness run failed (%v); log in %s/run.log:\n%s", err, work, tail(string(runOut), 30))
	}
	rep, err := loadResults(pl.Out)
	if err != nil {
		return err
	}
	return report(stdout, a, invs, space, seeds, actions, actEntry, h, rep, time.Since(t0), time.Since(tb))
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

// InspectSeeds enumerates the pre-state space for invFile and prints a summary to w.
func InspectSeeds(w io.Writer, a *Analysis, invFile string) error {
	if w == nil {
		w = os.Stdout
	}
	invs, err := ParseInvariants(invFile)
	if err != nil {
		return err
	}
	files, err := a.P.SchemaSQLText()
	if err != nil {
		return err
	}
	s, db, err := LoadSchema(files)
	if err != nil {
		return err
	}
	defer db.Close()
	g := &SeedGen{S: s, Invs: invs, Now: time.Now().UTC().Format("2006-01-02 15:04:05"), MaxChildren: 2, MaxSeeds: 100000, MaxCand: 2000000, Inserts: a.P.inserts()}
	t0 := time.Now()
	seeds, sp, err := g.Generate(db)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "root %s; catalog %v; completion %v\n", sp.Root, sp.Catalog, sp.Completion)
	for _, ct := range sp.Tables {
		var vs []string
		for _, c := range ct.Vars {
			vs = append(vs, c.Name)
		}
		fmt.Fprintf(w, "  %-22s parent=%-12s depth=%d vars=%v tuples=%d\n", ct.T.Name, ct.Parent, ct.Depth, vs, len(ct.Tuples))
	}
	fmt.Fprintf(w, "candidates %d legal %d kept %d initial %d truncated %v sampled %v in %s\n", sp.Candidates, sp.Legal, sp.Kept, sp.Initial, sp.Truncated, sp.Sampled, time.Since(t0).Round(time.Millisecond))
	if len(seeds) > 0 && os.Getenv("PLOTHOLE_SHOW") != "" {
		for _, st := range seeds[len(seeds)/2].Stmts {
			fmt.Fprintln(w, "   ", st)
		}
	}
	return nil
}

func (p *Project) inserts() []*DML {
	var out []*DML
	for _, q := range p.Queries {
		if q.DML != nil && q.DML.Kind == "INSERT" {
			out = append(out, q.DML)
		}
	}
	return out
}
