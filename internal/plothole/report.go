package plothole

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

const ReportSchemaVersion = 1

type rViol struct {
	Inv  string   `json:"inv"`
	Rows []string `json:"rows"`
	At   int      `json:"at"`
}

type rNode struct {
	ID     int                        `json:"id"`
	Key    string                     `json:"key"`
	Seed   string                     `json:"seed"`
	Parent int                        `json:"parent"`
	Action int                        `json:"action"`
	Args   string                     `json:"args"`
	Ctx    map[string]json.RawMessage `json:"ctx,omitempty"`
	Depth  int                        `json:"depth"`
	Reach  bool                       `json:"reach"`
}

type rOut struct {
	Type    string                     `json:"type"`
	Node    *rNode                     `json:"node"`
	From    int                        `json:"from"`
	Action  int                        `json:"action"`
	Args    string                     `json:"args"`
	Ctx     map[string]json.RawMessage `json:"ctx,omitempty"`
	Viol    []rViol                    `json:"viol"`
	Log     []string                   `json:"log"`
	Before  []string                   `json:"before"`
	After   []string                   `json:"after"`
	Err     string                     `json:"err"`
	Panic   string                     `json:"panic"`
	Stats   map[string]any             `json:"stats"`
	B       int                        `json:"b"`
	ArgsB   string                     `json:"args_b"`
	CtxB    map[string]json.RawMessage `json:"ctx_b,omitempty"`
	K       int                        `json:"k"`
	Paused  string                     `json:"paused"`
	Changed bool                       `json:"changed"`
	Cover   string                     `json:"cover"`
	Rows    []string                   `json:"rows"`
	Fault   string                     `json:"fault"`
	Cond    string                     `json:"cond"`
	Known   bool                       `json:"known"`
	Then    string                     `json:"then"`
	Expect  []string                   `json:"expect"`
	Lacks   []string                   `json:"lacks"`
	Stays   []string                   `json:"stays"`
}

type results struct {
	nodes     map[int]*rNode
	viols     []*rOut
	stats     map[int]map[string]any
	violCount map[invAction]int
	reachViol map[invAction]int // from reachable states
	tables    map[string]bool   // plan.Judged tables that had rows in some reached state
	reachExp  int
	reachQ    int // reachable states left unexpanded when the search budget ran out
	reachCut  int // reachable states not expanded because they were at the depth limit
	races     []*rOut
	idems     []*rOut
	faults    []*rOut
	guards    []*rOut
	leaves    []*rOut
	faultRuns int
	covers    map[string]*rOut
	coverErrs map[string]string
	unjudged  map[string]string // invariant -> why its query failed
	raceRuns  int
	raceSt    int
	partial   bool
	locked    int // invariant checks that met a lock
	seedErrs  []string
}

// Report is the structured outcome of a plothole check run.
type Report struct {
	SchemaVersion int                  `json:"schema_version"`
	Summary       ReportSummary        `json:"summary"`
	Scope         ReportScope          `json:"scope"`
	Reachability  ReportReachability   `json:"reachability"`
	Violations    []ReportViolation    `json:"violations"`
	RaceStats     ReportRaceStats      `json:"race_stats"`
	Races         []ReportRace         `json:"races"`
	Idempotency   []ReportIdempotency  `json:"idempotency,omitempty"`
	Faults        []ReportFault        `json:"faults,omitempty"`
	Leaves        []ReportLeave        `json:"leaves,omitempty"`
	FaultRuns     int                  `json:"fault_runs,omitempty"`
	Guards        []ReportGuard        `json:"guards,omitempty"`
	Entrypoints   int                  `json:"entrypoints,omitempty"`    // checked, in the guards report
	InitialStates []ReportInitialState `json:"initial_states,omitempty"` // the ones the findings above start from
	Holds         []ReportHold         `json:"holds"`
	Unjudged      []ReportUnjudged     `json:"unjudged,omitempty"`
	Covers        []ReportCover        `json:"covers,omitempty"`
	Coverage      []ReportCoverage     `json:"coverage"`
	Arguments     []ReportArguments    `json:"arguments,omitempty"`
	Unwired       []ReportUnwired      `json:"unwired,omitempty"`
	ContextNotes  []string             `json:"context_notes,omitempty"`
	SeedErrors    []string             `json:"seed_errors,omitempty"`
	HarnessErrors []ReportHarnessError `json:"harness_errors,omitempty"`
	Warnings      []string             `json:"warnings,omitempty"`
	Partial       bool                 `json:"partial"`
	Failed        bool                 `json:"failed"`
	FailReasons   []string             `json:"fail_reasons,omitempty"`
}

type ReportSummary struct {
	Invariants  int   `json:"invariants"`
	Entrypoints int   `json:"entrypoints"`
	Actions     int   `json:"actions"`
	PreStates   int   `json:"pre_states"`
	Runs        int   `json:"runs"`
	TotalMS     int64 `json:"total_ms"`
	RunMS       int64 `json:"run_ms"`
}

type ReportScopeTable struct {
	Name   string   `json:"name"`
	Vars   []string `json:"vars,omitempty"`
	Rows   string   `json:"rows"`
	Depth  int      `json:"depth"`
	Parent string   `json:"parent,omitempty"`
}

type ReportScope struct {
	Tables     []ReportScopeTable `json:"tables"`
	Legal      int                `json:"legal"`
	Candidates int                `json:"candidates"`
	Used       int                `json:"used"`
}

type ReportReachability struct {
	Initial  int `json:"initial"`
	Reached  int `json:"reached"`
	Expanded int `json:"expanded"`
	// Queued reachable states were never expanded because search.reach_states ran out; DepthCut
	// ones because they sat at search.reach_depth. Either way the search stopped before the end.
	Queued   int `json:"queued,omitempty"`
	DepthCut int `json:"depth_cut,omitempty"`
}

type ReportViolation struct {
	Invariant string              `json:"invariant"`
	Doc       string              `json:"doc,omitempty"`
	Reachable bool                `json:"reachable"`
	Ignored   bool                `json:"ignored,omitempty"`
	By        []ReportViolationBy `json:"by"`
}

type ReportViolationBy struct {
	Entry          string          `json:"entry"`
	EntryPos       string          `json:"entry_pos,omitempty"` // file:line of its declaration
	Count          int             `json:"count"`
	TotalRuns      int             `json:"total_runs"`
	ReachableCount int             `json:"reachable_count"`
	Examples       []ReportExample `json:"examples"`
}

type ReportExample struct {
	Reachable    bool                       `json:"reachable"`
	Seed         string                     `json:"seed"`
	Trace        []string                   `json:"trace,omitempty"`
	Pre          string                     `json:"pre"`
	Call         string                     `json:"call"`
	Args         string                     `json:"args"`
	Ctx          map[string]json.RawMessage `json:"ctx,omitempty"`
	Ran          []string                   `json:"ran"`
	FailAt       int                        `json:"fail_at"`
	Err          string                     `json:"err,omitempty"`
	Panic        string                     `json:"panic,omitempty"`
	Post         string                     `json:"post"`
	Rows         []string                   `json:"rows"`
	Derived      string                     `json:"derived,omitempty"` // how synthesis reached these arguments
	WritesBefore []string                   `json:"writes_before,omitempty"`
}

type ReportRaceStats struct {
	Runs    int  `json:"runs"`
	States  int  `json:"states"`
	IntraTx bool `json:"intra_tx,omitempty"` // A could also pause inside an open transaction (Postgres intra_tx_races)
}

type ReportRace struct {
	Invariant  string                     `json:"invariant"`
	Doc        string                     `json:"doc,omitempty"`
	Ignored    bool                       `json:"ignored,omitempty"`
	EntryA     string                     `json:"entry_a"`
	EntryAPos  string                     `json:"entry_a_pos,omitempty"`
	EntryB     string                     `json:"entry_b"`
	EntryBPos  string                     `json:"entry_b_pos,omitempty"`
	Seed       string                     `json:"seed"`
	Trace      []string                   `json:"trace,omitempty"`
	Pre        string                     `json:"pre,omitempty"`
	ArgsA      string                     `json:"args_a"`
	CtxA       map[string]json.RawMessage `json:"ctx_a,omitempty"`
	ArgsB      string                     `json:"args_b"`
	CtxB       map[string]json.RawMessage `json:"ctx_b,omitempty"`
	YieldPoint int                        `json:"yield_point"`
	Paused     string                     `json:"paused_before,omitempty"` // the statement A was about to run
	Ran        []string                   `json:"ran"`
	Errs       string                     `json:"errs,omitempty"`
	Post       string                     `json:"post,omitempty"`
	Rows       []string                   `json:"rows"`
}

// ReportFault is a call that works, repeated with one statement failing.
type ReportFault struct {
	Entry    string `json:"entry"`
	EntryPos string `json:"entry_pos,omitempty"`
	// Kind: invariant (a rule is broken only then), partial (returns an error, but part of the
	// writes stayed), saved (returns an error although everything was saved), swallowed (returns
	// success although the result is not the one it reaches when nothing fails), other (returns an
	// error, and wrote something of its own after the failure: maybe on purpose)
	Kind         string                     `json:"kind"`
	Violations   []string                   `json:"violations,omitempty"`
	Statement    string                     `json:"statement"`
	StatementPos []string                   `json:"statement_pos,omitempty"` // where the entrypoint runs it
	Also         []string                   `json:"also,omitempty"`          // other statements whose failure ends the same way
	At           int                        `json:"at"`
	Seed         string                     `json:"seed"`
	Trace        []string                   `json:"trace,omitempty"`
	Args         string                     `json:"args"`
	Ctx          map[string]json.RawMessage `json:"ctx,omitempty"`
	Ran          []string                   `json:"ran,omitempty"`
	Err          string                     `json:"err,omitempty"`
	Pre          string                     `json:"pre"`
	Post         string                     `json:"post"`
	Missing      []string                   `json:"missing,omitempty"` // rows the call leaves when nothing fails
	Stays        []string                   `json:"stays,omitempty"`   // rows it leaves in tables pre and post do not show
}

type ReportIdempotency struct {
	Entry        string                     `json:"entry"`
	EntryPos     string                     `json:"entry_pos,omitempty"`
	Seed         string                     `json:"seed"`
	Trace        []string                   `json:"trace,omitempty"`
	Args         string                     `json:"args"`
	Ctx          map[string]json.RawMessage `json:"ctx,omitempty"`
	Pre          string                     `json:"pre"`
	Post         string                     `json:"post"`
	Ran          []string                   `json:"ran,omitempty"`
	Violations   []string                   `json:"violations,omitempty"`
	Err          string                     `json:"err,omitempty"`
	Panic        string                     `json:"panic,omitempty"`
	StateChanged bool                       `json:"state_changed"`
}

type ReportUnwired struct {
	Entry  string `json:"entry"`
	Reason string `json:"reason"`
}

// ReportUnjudged is an invariant whose query failed on some state. Nothing can be said about it,
// unless another state broke it.
type ReportUnjudged struct {
	Invariant string `json:"invariant"`
	Err       string `json:"err"`
}

type ReportHarnessError struct {
	Message string `json:"message"`
	Count   int    `json:"count"`
}

// HasInfraError reports whether any harness infrastructure, seed loading, or invariant or cover query error occurred.
func (r *Report) HasInfraError() bool {
	if len(r.HarnessErrors) > 0 || len(r.SeedErrors) > 0 || len(r.Unjudged) > 0 {
		return true
	}
	for _, c := range r.Covers {
		if c.Err != "" {
			return true
		}
	}
	return false
}

// EvaluatePolicy applies ignore rules and sets Failed / FailReasons according to fail_on.
func (r *Report) EvaluatePolicy(p PolicyCfg) {
	ignored := map[string]bool{}
	for _, name := range p.Ignore {
		if name != "" {
			ignored[name] = true
		}
	}
	want := map[string]bool{}
	for _, f := range p.FailOn {
		want[f] = true
	}
	r.Failed = false
	r.FailReasons = nil
	reasonSeen := map[string]bool{}
	addReason := func(reason string) {
		if !reasonSeen[reason] {
			reasonSeen[reason] = true
			r.FailReasons = append(r.FailReasons, reason)
			r.Failed = true
		}
	}
	for i := range r.Violations {
		v := &r.Violations[i]
		v.Ignored = ignored[v.Invariant]
		if v.Ignored {
			continue
		}
		if v.Reachable && want["reachable"] {
			addReason("reachable violation: " + v.Invariant)
		}
		if !v.Reachable && want["legal"] {
			addReason("legal pre-state violation: " + v.Invariant)
		}
	}
	for i := range r.Races {
		rc := &r.Races[i]
		rc.Ignored = ignored[rc.Invariant]
		if rc.Ignored {
			continue
		}
		if want["race"] {
			addReason("race: " + rc.Invariant)
		}
	}
	for _, f := range r.Faults {
		for _, v := range f.Violations {
			if want["fault"] && !ignored[v] {
				addReason("violation when a statement fails: " + v)
			}
		}
	}
	for _, l := range r.Leaves {
		if want["stuck"] && (l.Kind == "stuck" || l.Kind == "never") && !ignored[l.Name] {
			addReason("rows that cannot leave: " + l.Name)
		}
	}
	if len(r.Idempotency) > 0 && want["idempotency"] {
		for _, id := range r.Idempotency {
			if !id.StateChanged && len(id.Violations) > 0 {
				allIgnored := true
				for _, v := range id.Violations {
					if !ignored[v] {
						allIgnored = false
						break
					}
				}
				if allIgnored {
					continue
				}
			}
			addReason("non-idempotent entrypoint: " + id.Entry)
		}
	}
	if want["weak"] {
		for _, hd := range r.Holds {
			if hd.Strength == "weak" && !ignored[hd.Invariant] {
				addReason("weak hold: " + hd.Invariant)
			}
		}
	}
	for i := range r.Covers {
		c := &r.Covers[i]
		c.Ignored = ignored[c.Name]
		if c.Ignored || c.Err != "" {
			continue
		}
		if !c.Covered && want["uncovered"] {
			addReason("uncovered property: " + c.Name)
		}
	}
	if r.Partial && want["partial"] {
		addReason("partial run (timeout budget exhausted)")
	}
}

// invAction is an invariant and an action that broke it.
type invAction struct {
	inv    string
	action int
}

func loadResults(path string) (*results, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := &results{
		nodes:     map[int]*rNode{},
		stats:     map[int]map[string]any{},
		violCount: map[invAction]int{},
		reachViol: map[invAction]int{},
		tables:    map[string]bool{},
		covers:    map[string]*rOut{},
		coverErrs: map[string]string{},
		unjudged:  map[string]string{},
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<20), 64<<20)
	for sc.Scan() {
		var o rOut
		if err := json.Unmarshal(sc.Bytes(), &o); err != nil {
			return nil, err
		}
		switch o.Type {
		case "node":
			r.nodes[o.Node.ID] = o.Node
		case "viol":
			oo := o
			r.viols = append(r.viols, &oo)
		case "stat":
			r.stats[o.Action] = o.Stats
		case "race":
			oo := o
			r.races = append(r.races, &oo)
		case "guard":
			oo := o
			r.guards = append(r.guards, &oo)
		case "leave":
			oo := o
			r.leaves = append(r.leaves, &oo)
		case "fault":
			oo := o
			r.faults = append(r.faults, &oo)
		case "idempotency":
			oo := o
			r.idems = append(r.idems, &oo)
		case "cover":
			oo := o
			if oo.Err != "" {
				if r.coverErrs[oo.Cover] == "" {
					r.coverErrs[oo.Cover] = oo.Err
				}
			} else if r.covers[oo.Cover] == nil {
				r.covers[oo.Cover] = &oo
			}
		case "unjudged":
			r.unjudged[o.Cover] = o.Err
		case "seed_error":
			r.seedErrs = append(r.seedErrs, o.Err)
		case "done":
			for name, to := range map[string]map[invAction]int{"viol_count": r.violCount, "reach_viol_count": r.reachViol} {
				vc, _ := o.Stats[name].(map[string]any)
				for k, v := range vc {
					i := strings.LastIndexByte(k, '|') // as noteViolation writes it
					action, err := strconv.Atoi(k[i+1:])
					if i < 0 || err != nil {
						return nil, fmt.Errorf("%s: unexpected key %q", name, k)
					}
					to[invAction{k[:i], action}] = int(v.(float64))
				}
			}
			had, _ := o.Stats["tables"].(map[string]any)
			for t := range had {
				r.tables[t] = true
			}
			r.reachExp = num(o.Stats, "reach_expanded")
			r.reachQ = num(o.Stats, "reach_queued")
			r.reachCut = num(o.Stats, "reach_depth_cut")
			r.faultRuns = num(o.Stats, "fault_runs")
			r.raceRuns = num(o.Stats, "race_runs")
			r.raceSt = num(o.Stats, "race_states")
			r.partial, _ = o.Stats["partial"].(bool)
			r.locked = num(o.Stats, "locked_checks")
		}
	}
	return r, sc.Err()
}

func num(m map[string]any, k string) int {
	if v, ok := m[k].(float64); ok {
		return int(v)
	}
	return 0
}

// callSites maps a statement label (sqlc query name, or the start of a raw statement) to the
// entry's call sites that run it, with writes only the ones that write.
func callSites(e *Entry, label string, writes bool) []string {
	var out []string
	seen := map[string]bool{}
	for _, s := range e.Sites {
		named := s.Query.Name == label || s.Query.Cmd == "raw" && rawLabel(s.Query.SQL) == label
		if named && (!writes || len(s.Query.DML) > 0) && !seen[s.Pos] {
			seen[s.Pos] = true
			out = append(out, s.Pos)
		}
	}
	return out
}

// rawLabel is how the harness names a statement that is not an sqlc query (plotholeStmtKind).
func rawLabel(sql string) string {
	label := strings.Join(strings.Fields(sql), " ")
	if len(label) > 70 {
		label = label[:70] + "…"
	}
	return label
}

// FormatCall renders a call as entry(args) plus any explicit context values as "as name=value".
func FormatCall(entry, args string, ctx map[string]json.RawMessage) string {
	return callString(entry, args, ctx)
}

func formatCtx(ctx map[string]json.RawMessage) string {
	if len(ctx) == 0 {
		return ""
	}
	names := make([]string, 0, len(ctx))
	for k := range ctx {
		names = append(names, k)
	}
	sort.Strings(names)
	as := make([]string, 0, len(names))
	for _, k := range names {
		var compact bytes.Buffer
		val := string(ctx[k])
		if json.Compact(&compact, ctx[k]) == nil {
			val = compact.String()
		}
		as = append(as, k+"="+val)
	}
	return strings.Join(as, " ")
}

// callString renders a call: entry(args), and any explicit context values as "as name=value".
func callString(entry, args string, ctx map[string]json.RawMessage) string {
	s := entry + "(" + args + ")"
	if cs := formatCtx(ctx); cs != "" {
		return s + " as " + cs
	}
	return s
}

func (r *results) trace(id int, actions []planAction) (seed string, steps []string) {
	for n := r.nodes[id]; n != nil; n = r.nodes[n.Parent] {
		if n.Parent < 0 || n.Action < 0 {
			return n.Seed, steps
		}
		ctx := n.Ctx
		if len(ctx) == 0 {
			ctx = actions[n.Action].Ctx
		}
		steps = append([]string{callString(actions[n.Action].Entry, n.Args, ctx)}, steps...)
		if len(steps) > 50 {
			break
		}
	}
	return "?", steps
}

func buildReport(invs []*Invariant, sp *SeedSpace, seeds []Seed, actions []planAction,
	h *harness, r *results, total, runTime time.Duration, policy PolicyCfg) *Report {
	return buildReportWithCovers(invs, nil, sp, seeds, actions, h, r, total, runTime, policy)
}

func buildReportWithCovers(invs []*Invariant, covers []*Cover, sp *SeedSpace, seeds []Seed, actions []planAction,
	h *harness, r *results, total, runTime time.Duration, policy PolicyCfg) *Report {
	runs := 0
	for ai, st := range r.stats {
		if ai >= 0 && ai < len(actions) && actions[ai].Entry == AdvanceClockEntry {
			continue
		}
		runs += num(st, "runs")
	}
	realActions := 0
	for _, a := range actions {
		if a.Entry != AdvanceClockEntry {
			realActions++
		}
	}
	hookCount := len(h.seedHooks)
	rep := &Report{
		SchemaVersion: ReportSchemaVersion,
		Summary: ReportSummary{
			Invariants:  len(invs),
			Entrypoints: len(h.entries),
			Actions:     realActions,
			PreStates:   len(seeds) + hookCount,
			Runs:        runs,
			TotalMS:     total.Milliseconds(),
			RunMS:       runTime.Milliseconds(),
		},
		Scope: ReportScope{
			Legal:      sp.Legal,
			Candidates: sp.Candidates,
			Used:       len(seeds) + hookCount,
		},
		RaceStats: ReportRaceStats{
			Runs:   r.raceRuns,
			States: r.raceSt,
		},
		Partial:      r.partial,
		Violations:   []ReportViolation{},
		Races:        []ReportRace{},
		Holds:        []ReportHold{},
		Coverage:     []ReportCoverage{},
		ContextNotes: append([]string(nil), h.ctxNotes...),
		SeedErrors:   append([]string(nil), r.seedErrs...),
	}

	for _, ct := range sp.Tables {
		var vs []string
		for _, c := range ct.Vars {
			vs = append(vs, c.Name)
		}
		n := "1 row"
		switch {
		case ct.Depth == 1:
			n = "0-2 rows"
		case ct.Depth >= 2:
			n = "0-1 row"
		}
		rep.Scope.Tables = append(rep.Scope.Tables, ReportScopeTable{
			Name:   ct.T.Name,
			Vars:   vs,
			Rows:   n,
			Depth:  ct.Depth,
			Parent: ct.Parent,
		})
	}

	harnessErrs := map[string]int{}
	for _, st := range r.stats {
		if m, ok := st["infra_errs"].(map[string]any); ok {
			for msg, n := range m {
				if f, ok := n.(float64); ok {
					harnessErrs[msg] += int(f)
				}
			}
		}
	}
	ignoredNames := map[string]bool{}
	for _, ig := range policy.Ignore {
		if ig != "" {
			ignoredNames[ig] = true
		}
	}
	coverNames := map[string]bool{}
	for _, c := range covers {
		coverNames[c.Name] = true
		rc := ReportCover{
			Name:    c.Name,
			Doc:     c.Doc,
			For:     append([]string(nil), c.For...),
			Ignored: ignoredNames[c.Name],
		}
		if hit := r.covers[c.Name]; hit != nil {
			rc.Covered = true
			rc.Rows = append([]string(nil), hit.Rows...)
			rc.Seed, rc.Trace = r.trace(hit.From, actions)
			if n := r.nodes[hit.From]; n != nil {
				rc.State = n.Key
			}
		} else if errMsg := r.coverErrs[c.Name]; errMsg != "" {
			rc.Err = errMsg
			harnessErrs["cover "+c.Name+": "+errMsg]++
		}
		rep.Covers = append(rep.Covers, rc)
	}
	var heKeys []string
	for msg := range harnessErrs {
		heKeys = append(heKeys, msg)
	}
	sort.Strings(heKeys)
	for _, msg := range heKeys {
		rep.HarnessErrors = append(rep.HarnessErrors, ReportHarnessError{Message: msg, Count: harnessErrs[msg]})
	}

	nReach := 0
	for _, n := range r.nodes {
		if n.Reach {
			nReach++
		}
	}
	rep.Reachability = ReportReachability{
		Initial:  sp.Initial + hookCount,
		Reached:  nReach,
		Expanded: r.reachExp,
		Queued:   r.reachQ,
		DepthCut: r.reachCut,
	}

	type key struct{ inv, entry string }
	byInvEntry := map[key][]*rOut{}
	countIE := map[key]int{}
	reachIE := map[key]int{}
	for k, n := range r.violCount {
		if k.action >= 0 && k.action < len(actions) {
			ie := key{k.inv, actions[k.action].Entry}
			countIE[ie] += n
			reachIE[ie] += r.reachViol[k]
		}
	}

	focus := focusColumns(sp)
	isReach := func(o *rOut) bool { n := r.nodes[o.From]; return n != nil && n.Reach }
	for _, v := range r.viols {
		for _, vv := range v.Viol {
			if v.Action >= 0 && v.Action < len(actions) {
				k := key{vv.Inv, actions[v.Action].Entry}
				byInvEntry[k] = append(byInvEntry[k], v)
			}
		}
	}
	for k := range byInvEntry {
		sort.SliceStable(byInvEntry[k], func(i, j int) bool {
			ri, rj := isReach(byInvEntry[k][i]), isReach(byInvEntry[k][j])
			if ri != rj {
				return ri
			}
			if ri {
				return r.nodes[byInvEntry[k][i].From].Depth < r.nodes[byInvEntry[k][j].From].Depth
			}
			return false
		})
	}

	entryByKey := map[string]*Entry{}
	for _, e := range h.entries {
		entryByKey[e.Key] = e
	}
	entryPos := func(key string) string {
		if e := entryByKey[key]; e != nil {
			return e.Pos
		}
		return ""
	}
	invDoc := map[string]string{}
	for _, inv := range invs {
		invDoc[inv.Name] = inv.Doc
	}

	es := collectEntryRunStats(actions, r.stats)

	var violated, preserved []*Invariant
	for _, inv := range invs {
		found := false
		for k := range countIE {
			if k.inv == inv.Name {
				found = true
			}
		}
		msg := r.unjudged[inv.Name]
		if msg != "" {
			rep.Unjudged = append(rep.Unjudged, ReportUnjudged{inv.Name, msg})
		}
		if found {
			violated = append(violated, inv)
		} else if msg == "" {
			preserved = append(preserved, inv)
		}
	}
	sort.SliceStable(violated, func(i, j int) bool {
		ri, rj := 0, 0
		for k, n := range reachIE {
			if k.inv == violated[i].Name {
				ri += n
			}
			if k.inv == violated[j].Name {
				rj += n
			}
		}
		return (ri > 0) && (rj == 0)
	})

	for _, inv := range violated {
		isInvReach := false
		for k, n := range reachIE {
			if k.inv == inv.Name && n > 0 {
				isInvReach = true
			}
		}
		rv := ReportViolation{
			Invariant: inv.Name,
			Doc:       inv.Doc,
			Reachable: isInvReach,
		}
		var ks []key
		for k := range countIE {
			if k.inv == inv.Name {
				ks = append(ks, k)
			}
		}
		sort.Slice(ks, func(i, j int) bool {
			if (reachIE[ks[i]] > 0) != (reachIE[ks[j]] > 0) {
				return reachIE[ks[i]] > 0
			}
			return ks[i].entry < ks[j].entry
		})
		for _, k := range ks {
			vby := ReportViolationBy{
				Entry:          k.entry,
				EntryPos:       entryPos(k.entry),
				Count:          countIE[k],
				TotalRuns:      es.allRuns[k.entry],
				ReachableCount: reachIE[k],
			}
			shown := 0
			seenPre := map[string]bool{}
			for _, ex := range byInvEntry[k] {
				if shown == 2 {
					break
				}
				pre := ""
				if n := r.nodes[ex.From]; n != nil {
					pre = n.Key
				}
				exCtx := ex.Ctx
				if len(exCtx) == 0 && ex.Action >= 0 && ex.Action < len(actions) {
					exCtx = actions[ex.Action].Ctx
				}
				exKey := pre + "|" + callString(k.entry, ex.Args, exCtx)
				if seenPre[exKey] {
					continue
				}
				seenPre[exKey] = true
				shown++
				var vv rViol
				for _, x := range ex.Viol {
					if x.Inv == inv.Name {
						vv = x
					}
				}
				rex := ReportExample{
					Reachable: isReach(ex),
					Call:      k.entry,
					Args:      ex.Args,
					Ctx:       exCtx,
					Ran:       append([]string(nil), ex.Log...),
					FailAt:    vv.At,
					Err:       ex.Err,
					Panic:     ex.Panic,
					Rows:      append([]string(nil), vv.Rows...),
				}
				if ex.Action >= 0 && ex.Action < len(actions) {
					rex.Derived = actions[ex.Action].Label
				}
				if rex.Reachable {
					rex.Seed, rex.Trace = r.trace(ex.From, actions)
				} else {
					rex.Seed = "?"
					if n := r.nodes[ex.From]; n != nil && n.Seed != "" {
						rex.Seed = n.Seed
					}
				}
				rex.Pre, rex.Post = stateView(ex.Before, ex.After, focus)
				if e := entryByKey[k.entry]; e != nil {
					seen := map[string]bool{}
					for i, l := range ex.Log {
						if i >= vv.At {
							break
						}
						for _, p := range callSites(e, l, true) {
							if !seen[l+p] {
								seen[l+p] = true
								rex.WritesBefore = append(rex.WritesBefore, l+" @ "+p)
							}
						}
					}
				}
				vby.Examples = append(vby.Examples, rex)
			}
			rv.By = append(rv.By, vby)
		}
		rep.Violations = append(rep.Violations, rv)
	}

	if r.raceRuns > 0 {
		type rk struct{ inv, a, b string }
		groups := map[rk][]*rOut{}
		var order []rk
		for _, x := range r.races {
			if x.Action < 0 || x.Action >= len(actions) || x.B < 0 || x.B >= len(actions) {
				continue
			}
			for _, v := range x.Viol {
				k := rk{v.Inv, actions[x.Action].Entry, actions[x.B].Entry}
				if groups[k] == nil {
					order = append(order, k)
				}
				groups[k] = append(groups[k], x)
			}
		}
		sort.Slice(order, func(i, j int) bool {
			if order[i].inv != order[j].inv {
				return order[i].inv < order[j].inv
			}
			return order[i].a+order[i].b < order[j].a+order[j].b
		})
		for _, k := range order {
			x := groups[k][0]
			seed, steps := r.trace(x.From, actions)
			pre, post := stateView(x.Before, x.After, focus)
			var rows []string
			for _, v := range x.Viol {
				if v.Inv == k.inv {
					rows = append(rows, v.Rows...)
				}
			}
			ctxA := x.Ctx
			if len(ctxA) == 0 {
				ctxA = actions[x.Action].Ctx
			}
			ctxB := x.CtxB
			if len(ctxB) == 0 {
				ctxB = actions[x.B].Ctx
			}
			rep.Races = append(rep.Races, ReportRace{
				Invariant:  k.inv,
				Doc:        invDoc[k.inv],
				EntryA:     k.a,
				EntryAPos:  entryPos(k.a),
				EntryB:     k.b,
				EntryBPos:  entryPos(k.b),
				Seed:       seed,
				Trace:      steps,
				Pre:        pre,
				ArgsA:      x.Args,
				CtxA:       ctxA,
				ArgsB:      x.ArgsB,
				CtxB:       ctxB,
				YieldPoint: x.K,
				Paused:     x.Paused,
				Post:       post,
				Ran:        append([]string(nil), x.Log...),
				Errs:       x.Err,
				Rows:       rows,
			})
		}
	}

	var idemTOKeys []string
	for e, n := range es.idemTimeouts {
		if n > 0 {
			idemTOKeys = append(idemTOKeys, e)
		}
	}
	sort.Strings(idemTOKeys)
	for _, e := range idemTOKeys {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("idempotency: %d retries of %s hit the per-call timeout and were not judged", es.idemTimeouts[e], e))
	}

	if r.locked > 0 {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("%d checks of an invariant were skipped because the code held a lock on what it reads", r.locked))
	}
	rep.Faults = r.reportFaults(actions, entryByKey, focus)
	rep.FaultRuns = r.faultRuns
	if len(r.idems) > 0 {
		for _, x := range r.idems {
			if x.Action < 0 || x.Action >= len(actions) {
				continue
			}
			seed, steps := r.trace(x.From, actions)
			pre, post := stateView(x.Before, x.After, focus)
			var violNames []string
			for _, vv := range x.Viol {
				violNames = append(violNames, vv.Inv)
			}
			idCtx := x.Ctx
			if len(idCtx) == 0 {
				idCtx = actions[x.Action].Ctx
			}
			rep.Idempotency = append(rep.Idempotency, ReportIdempotency{
				Entry:        actions[x.Action].Entry,
				EntryPos:     entryPos(actions[x.Action].Entry),
				Seed:         seed,
				Trace:        steps,
				Args:         x.Args,
				Ctx:          idCtx,
				Pre:          pre,
				Post:         post,
				Ran:          append([]string(nil), x.Log...),
				Violations:   violNames,
				Err:          x.Err,
				Panic:        x.Panic,
				StateChanged: x.Changed,
			})
		}
		sort.SliceStable(rep.Idempotency, func(i, j int) bool {
			a, b := rep.Idempotency[i], rep.Idempotency[j]
			if a.Entry != b.Entry {
				return a.Entry < b.Entry
			}
			if len(a.Trace) != len(b.Trace) {
				return len(a.Trace) < len(b.Trace)
			}
			if a.Args != b.Args {
				return a.Args < b.Args
			}
			if ac, bc := formatCtx(a.Ctx), formatCtx(b.Ctx); ac != bc {
				return ac < bc
			}
			return a.Pre < b.Pre
		})
	}

	uk := rep.addUnwired(h)

	rep.Holds = evaluateHolds(preserved, covers, rep.Covers, h, uk, es, r.partial)
	rep.weakenHolds()
	rep.Coverage = buildCoverage(h.entries, actions, r.stats, es)

	for _, ig := range policy.Ignore {
		if ig != "" {
			if _, ok := invDoc[ig]; !ok && !coverNames[ig] {
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("policy.ignore references unknown invariant %q", ig))
			}
		}
	}
	rep.EvaluatePolicy(policy)
	return rep
}

// weakenHolds: the search found no single call that breaks these rules, but the checks around it
// broke some of them another way.
func (r *Report) weakenHolds() {
	for i := range r.Holds {
		hd := &r.Holds[i]
		weaken := func(broken bool, reason string) {
			if broken {
				hd.Strength = "weak"
				hd.Reasons = append(hd.Reasons, reason)
			}
		}
		weaken(slices.ContainsFunc(r.Faults, func(f ReportFault) bool { return slices.Contains(f.Violations, hd.Invariant) }), "it breaks when a statement fails (see above)")
		weaken(slices.ContainsFunc(r.Idempotency, func(x ReportIdempotency) bool { return slices.Contains(x.Violations, hd.Invariant) }), "it breaks when a call is repeated (see above)")
		weaken(slices.ContainsFunc(r.Races, func(x ReportRace) bool { return x.Invariant == hd.Invariant }), "it breaks when two calls race (see above)")
	}
}

func (r *Report) addUnwired(h *harness) []string {
	var uk []string
	for k := range h.unwired {
		uk = append(uk, k)
	}
	sort.Strings(uk)
	for _, k := range uk {
		r.Unwired = append(r.Unwired, ReportUnwired{Entry: k, Reason: h.unwired[k]})
	}
	return uk
}

// FormatJSON renders r as a single formatted JSON document to w.
func FormatJSON(w io.Writer, r *Report) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}

// FormatText renders r in human-readable text format to w.
func FormatText(w io.Writer, r *Report) error {
	totalDur := time.Duration(r.Summary.TotalMS) * time.Millisecond
	runDur := time.Duration(r.Summary.RunMS) * time.Millisecond
	fmt.Fprintf(w, "plothole check — %d invariants, %d entrypoints, %d actions, %d pre-states, %d runs (%s total, %s running)\n",
		r.Summary.Invariants, r.Summary.Entrypoints, r.Summary.Actions, r.Summary.PreStates, r.Summary.Runs,
		totalDur.Round(time.Second), runDur.Round(time.Second))
	var tdesc []string
	for _, tb := range r.Scope.Tables {
		tdesc = append(tdesc, fmt.Sprintf("%s[%s; %s]", tb.Name, strings.Join(tb.Vars, ","), tb.Rows))
	}
	fmt.Fprintf(w, "scope: %s; %d legal pre-states (all invariants hold) of %d candidates, %d used (pairwise cover)\n",
		strings.Join(tdesc, " "), r.Scope.Legal, r.Scope.Candidates, r.Scope.Used)
	for _, he := range r.HarnessErrors {
		fmt.Fprintf(w, "HARNESS ERROR (%d runs): %s — those runs tested nothing\n", he.Count, he.Message)
	}
	for _, wmsg := range r.Warnings {
		fmt.Fprintf(w, "WARNING: %s\n", wmsg)
	}
	if r.Partial {
		fmt.Fprintf(w, "PARTIAL: the timeout budget ran out; the counts below cover only the runs that were done\n")
	}
	fmt.Fprintf(w, "reachability: %d initial states (root rows without dependents), %d states reached, %d expanded",
		r.Reachability.Initial, r.Reachability.Reached, r.Reachability.Expanded)
	if r.Reachability.Queued > 0 {
		fmt.Fprintf(w, "; budget exhausted with %d reachable states unexpanded (raise search.reach_states)", r.Reachability.Queued)
	}
	if r.Reachability.DepthCut > 0 {
		fmt.Fprintf(w, "; %d states at the depth limit not expanded", r.Reachability.DepthCut)
	}
	fmt.Fprint(w, "\n\n")

	for _, u := range r.Unjudged {
		fmt.Fprintf(w, "NOT CHECKED  %s — its query failed on some state, so nothing can be said about it: %s\n\n", u.Invariant, oneLine(u.Err))
	}
	for _, v := range r.Violations {
		tag := "VIOLATED (only from legal pre-states not reached from an initial state)"
		if v.Reachable {
			tag = "VIOLATED (reachable)"
		}
		if v.Ignored {
			tag = "IGNORED " + tag
		}
		fmt.Fprintf(w, "%s  %s — %s\n", tag, v.Invariant, v.Doc)
		for _, by := range v.By {
			fmt.Fprintln(w, "  "+by.heading())
			for _, ex := range by.Examples {
				printLines(w, "    ", ex.lines(by.EntryPos))
			}
		}
		fmt.Fprintln(w)
	}

	if r.RaceStats.Runs > 0 {
		where := "outside a transaction"
		if r.RaceStats.IntraTx {
			where = "(inside or outside a transaction)"
		}
		fmt.Fprintf(w, "INTERLEAVINGS — %d runs from %d reachable states: A paused before a statement %s, B ran to the end, A resumed\n",
			r.RaceStats.Runs, r.RaceStats.States, where)
		if len(r.Races) == 0 {
			fmt.Fprintln(w, "  no violation that the sequential orders A;B and B;A do not also produce")
		}
		for _, rc := range r.Races {
			prefix := "RACE"
			if rc.Ignored {
				prefix = "IGNORED RACE"
			}
			fmt.Fprintf(w, "  %s  %s — A=%s ‖ B=%s (neither A;B nor B;A breaks it)\n", prefix, rc.Invariant, rc.EntryA, rc.EntryB)
			printLines(w, "    ", rc.lines())
		}
		fmt.Fprintln(w)
	}

	for _, l := range r.Leaves {
		tag, what := l.verdict()
		fmt.Fprintf(w, "%s  %s — %s\n", tag, l.Name, what)
		printLines(w, "  ", l.lines())
	}
	if len(r.Leaves) > 0 {
		fmt.Fprintln(w)
	}
	for _, f := range r.Faults {
		tag, what := f.verdict()
		fmt.Fprintf(w, "%s  %s\n", tag, what)
		printLines(w, "  ", f.lines())
	}
	if len(r.Faults) > 0 {
		fmt.Fprintln(w)
	}
	for _, id := range r.Idempotency {
		fmt.Fprintf(w, "NON-IDEMPOTENT %s\n", id.heading())
		printLines(w, "  ", id.lines())
	}
	if len(r.Idempotency) > 0 {
		fmt.Fprintln(w)
	}
	if len(r.InitialStates) > 0 {
		fmt.Fprintln(w, "STARTING STATES of the findings above")
		for _, st := range r.InitialStates {
			printLines(w, "  ", st.lines())
		}
		fmt.Fprintln(w)
	}

	formatHoldsText(w, r.Holds)
	formatCoversText(w, r.Covers)
	formatCoverageText(w, r)
	return nil
}

type viewRow struct {
	table string
	kv    [][2]string
	mult  string
}

// parseViewRow parses "table(c1=v1 c2=v2×n)".
func parseViewRow(s string) viewRow {
	t, rest, _ := strings.Cut(s, "(")
	rest = strings.TrimSuffix(rest, ")")
	r := viewRow{table: t}
	if i := strings.LastIndex(rest, "×"); i >= 0 {
		r.mult, rest = rest[i:], rest[:i]
	}
	for _, f := range strings.Fields(rest) {
		k, v, _ := strings.Cut(f, "=")
		r.kv = append(r.kv, [2]string{k, v})
	}
	return r
}

// focusColumns are the columns the search tells states apart by, per table.
func focusColumns(sp *SeedSpace) map[string]map[string]bool {
	focus := map[string]map[string]bool{}
	for _, ct := range sp.Tables {
		f := map[string]bool{}
		for _, c := range ct.Vars {
			if isTimeCol(c) {
				f[c.Name+"?"] = true
			} else {
				f[c.Name] = true
			}
		}
		if ct.FKCol != nil {
			f[ct.FKCol.Name] = true
		}
		focus[ct.T.Name] = f
	}
	return focus
}

// stateView prints the focus columns (those the invariants enumerate) of pre, and of post the
// focus columns plus every column that differs from the matching pre row (marked *).
func stateView(pre, post []string, focus map[string]map[string]bool) (string, string) {
	if len(pre) == 0 && len(post) == 0 {
		return "(empty)", "(empty)"
	}
	pre, post, same := dropUntouched(pre, post)
	byTable := map[string][]viewRow{}
	var preOut []string
	for _, s := range pre {
		r := parseViewRow(s)
		byTable[r.table] = append(byTable[r.table], r)
		var kv []string
		for _, p := range r.kv {
			if focus[r.table][p[0]] {
				kv = append(kv, p[0]+"="+p[1])
			}
		}
		preOut = append(preOut, r.table+"("+strings.Join(kv, " ")+r.mult+")")
	}
	var postOut []string
	for _, s := range post {
		r := parseViewRow(s)
		var best *viewRow
		bestN := -1
		for i := range byTable[r.table] {
			c := &byTable[r.table][i]
			n := 0
			for j, p := range r.kv {
				if j < len(c.kv) && c.kv[j] == p {
					n++
				}
			}
			if n > bestN {
				best, bestN = c, n
			}
		}
		var kv []string
		for j, p := range r.kv {
			changed := best == nil || j >= len(best.kv) || best.kv[j] != p
			if changed {
				kv = append(kv, "*"+p[0]+"="+p[1])
			} else if focus[r.table][p[0]] {
				kv = append(kv, p[0]+"="+p[1])
			}
		}
		postOut = append(postOut, r.table+"("+strings.Join(kv, " ")+r.mult+")")
	}
	if same != "" {
		preOut = append(preOut, same)
	}
	return strings.Join(preOut, " "), strings.Join(postOut, " ")
}

// dropUntouched leaves out, of a state with many rows, the tables that are the same on both sides,
// and returns their names. In a large schema they would hide what happened.
func dropUntouched(pre, post []string) ([]string, []string, string) {
	if len(pre) <= 6 || len(post) == 0 {
		return pre, post, ""
	}
	rows := map[string][2][]string{}
	for i, side := range [][]string{pre, post} {
		for _, s := range side {
			t := parseViewRow(s).table
			r := rows[t]
			r[i] = append(r[i], s)
			rows[t] = r
		}
	}
	var same []string
	for t, r := range rows {
		if slices.Equal(r[0], r[1]) {
			same = append(same, t)
		}
	}
	if len(same) == 0 || len(same) == len(rows) {
		return pre, post, ""
	}
	sort.Strings(same)
	keep := func(side []string) (out []string) {
		for _, s := range side {
			if !slices.Contains(same, parseViewRow(s).table) {
				out = append(out, s)
			}
		}
		return out
	}
	return keep(pre), keep(post), "[the same before and after: " + strings.Join(same, ", ") + "]"
}

// probeResults turns the per-action statistics of a probe run into what synthesis learns from.
func (r *results) probeResults(n int) []probeRes {
	out := make([]probeRes, n)
	for i := range out {
		st := r.stats[i]
		if st == nil {
			continue
		}
		bad := 0
		type ec struct {
			msg string
			n   int
		}
		var errs []ec
		for _, k := range []string{"errs", "infra_errs"} {
			m, _ := st[k].(map[string]any)
			for msg, c := range m {
				f, _ := c.(float64)
				bad += int(f)
				if k == "errs" {
					errs = append(errs, ec{msg, int(f)})
				}
			}
		}
		sort.Slice(errs, func(a, b int) bool {
			if errs[a].n != errs[b].n {
				return errs[a].n > errs[b].n
			}
			return errs[a].msg < errs[b].msg
		})
		out[i] = probeRes{runs: num(st, "runs"), wrote: num(st, "ok_wrote"), noSQL: num(st, "no_sql"), maxRan: num(st, "max_ran"), slow: num(st, "slow") > 0}
		out[i].ok = out[i].runs - bad
		out[i].deepErr, _ = st["deep_err"].(string)
		ways, _ := st["ways"].([]any)
		for _, w := range ways {
			if s, ok := w.(string); ok {
				out[i].ways = append(out[i].ways, s)
			}
		}
		ids, _ := st["deep"].([]any)
		for _, id := range ids {
			if f, ok := id.(float64); ok {
				out[i].deep = append(out[i].deep, int(f))
			}
		}
		if m, ok := st["missing"].(map[string]any); ok && out[i].runs == 0 {
			out[i].missing = m
		}
		for _, e := range errs {
			out[i].errs = append(out[i].errs, e.msg)
		}
	}
	return out
}
