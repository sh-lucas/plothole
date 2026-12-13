package plothole

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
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
	Changed bool                       `json:"changed"`
}

type results struct {
	nodes     map[int]*rNode
	viols     []*rOut
	stats     map[int]map[string]any
	violCount map[string]int // inv|action
	reachViol map[string]int // inv|action, from reachable states
	reachExp  int
	reachQ    int // reachable states left unexpanded when the search budget ran out
	reachCut  int // reachable states not expanded because they were at the depth limit
	races     []*rOut
	idems     []*rOut
	raceRuns  int
	raceSt    int
	partial   bool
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
	Holds         []ReportHold         `json:"holds"`
	Coverage      []ReportCoverage     `json:"coverage"`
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
	EntryB     string                     `json:"entry_b"`
	Seed       string                     `json:"seed"`
	Trace      []string                   `json:"trace,omitempty"`
	Pre        string                     `json:"pre,omitempty"`
	ArgsA      string                     `json:"args_a"`
	CtxA       map[string]json.RawMessage `json:"ctx_a,omitempty"`
	ArgsB      string                     `json:"args_b"`
	CtxB       map[string]json.RawMessage `json:"ctx_b,omitempty"`
	YieldPoint int                        `json:"yield_point"`
	Ran        []string                   `json:"ran"`
	Errs       string                     `json:"errs,omitempty"`
	Rows       []string                   `json:"rows"`
}

type ReportIdempotency struct {
	Entry        string                     `json:"entry"`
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

// ReportHold is an invariant no run broke. How much that says depends on how far the search got:
// Strength is "strong" when every entrypoint that writes a table the invariant reads completed at
// least once with a write from a reachable state and the run did not stop at its time budget,
// else "weak", with the gaps in Reasons.
type ReportHold struct {
	Invariant           string   `json:"invariant"`
	Doc                 string   `json:"doc,omitempty"`
	Strength            string   `json:"strength"`
	Reasons             []string `json:"reasons,omitempty"`
	WriterEntries       int      `json:"writer_entries"`               // entrypoints writing a table the invariant reads
	ReachableEntries    int      `json:"reachable_entries"`            // of those, completed with a write from a reachable state
	LegalOnlyEntries    []string `json:"legal_only_entries,omitempty"` // completed with a write only from synthetic legal pre-states
	NeverEntries        []string `json:"never_entries,omitempty"`      // never completed with a write
	ExercisedEntries    int      `json:"exercised_entries"`
	ZeroCoverageEntries []string `json:"zero_coverage_entries,omitempty"`
	UnwiredEntries      []string `json:"unwired_entries,omitempty"`
}

type ReportCoverage struct {
	Entry           string `json:"entry"`
	CompletedPct    int    `json:"completed_pct"`
	OkRuns          int    `json:"ok_runs"`
	TotalRuns       int    `json:"total_runs"`
	ReachableOkRuns int    `json:"reachable_ok_runs"` // runs from a reachable state that completed and wrote
	ReachableRuns   int    `json:"reachable_runs"`
	TopFailureCount int    `json:"top_failure_count,omitempty"`
	TopFailure      string `json:"top_failure,omitempty"`
}

type ReportUnwired struct {
	Entry  string `json:"entry"`
	Reason string `json:"reason"`
}

type ReportHarnessError struct {
	Message string `json:"message"`
	Count   int    `json:"count"`
}

// HasInfraError reports whether any harness infrastructure or seed loading error occurred.
func (r *Report) HasInfraError() bool {
	return len(r.HarnessErrors) > 0 || len(r.SeedErrors) > 0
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
	if r.Partial && want["partial"] {
		addReason("partial run (timeout budget exhausted)")
	}
}

func loadResults(path string) (*results, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := &results{nodes: map[int]*rNode{}, stats: map[int]map[string]any{}, violCount: map[string]int{}, reachViol: map[string]int{}}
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
		case "idempotency":
			oo := o
			r.idems = append(r.idems, &oo)
		case "seed_error":
			r.seedErrs = append(r.seedErrs, o.Err)
		case "done":
			if vc, ok := o.Stats["viol_count"].(map[string]any); ok {
				for k, v := range vc {
					r.violCount[k] = int(v.(float64))
				}
			}
			if vc, ok := o.Stats["reach_viol_count"].(map[string]any); ok {
				for k, v := range vc {
					r.reachViol[k] = int(v.(float64))
				}
			}
			r.reachExp = num(o.Stats, "reach_expanded")
			r.reachQ = num(o.Stats, "reach_queued")
			r.reachCut = num(o.Stats, "reach_depth_cut")
			r.raceRuns = num(o.Stats, "race_runs")
			r.raceSt = num(o.Stats, "race_states")
			r.partial, _ = o.Stats["partial"].(bool)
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

// writeSites maps a statement label (sqlc query name) to the entry's call sites that write with it.
func writeSites(e *Entry, label string) []string {
	var out []string
	seen := map[string]bool{}
	for _, s := range e.Sites {
		if s.Query.Name == label && s.Query.DML != nil && !seen[s.Pos] {
			seen[s.Pos] = true
			out = append(out, s.Pos)
		}
	}
	return out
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
	rep := &Report{
		SchemaVersion: ReportSchemaVersion,
		Summary: ReportSummary{
			Invariants:  len(invs),
			Entrypoints: len(h.entries),
			Actions:     realActions,
			PreStates:   len(seeds),
			Runs:        runs,
			TotalMS:     total.Milliseconds(),
			RunMS:       runTime.Milliseconds(),
		},
		Scope: ReportScope{
			Legal:      sp.Legal,
			Candidates: sp.Candidates,
			Used:       len(seeds),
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
		Initial:  sp.Initial,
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
		inv, act, _ := strings.Cut(k, "|")
		var ai int
		fmt.Sscan(act, &ai)
		if ai >= 0 && ai < len(actions) {
			countIE[key{inv, actions[ai].Entry}] += n
			reachIE[key{inv, actions[ai].Entry}] += r.reachViol[k]
		}
	}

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
	invDoc := map[string]string{}
	for _, inv := range invs {
		invDoc[inv.Name] = inv.Doc
	}

	okRuns := map[string]int{}
	allRuns := map[string]int{}
	reachOK := map[string]int{}
	reachAll := map[string]int{}
	okWrote := map[string]int{}
	idemTimeouts := map[string]int{}
	for ai, st := range r.stats {
		if ai < 0 || ai >= len(actions) || actions[ai].Entry == AdvanceClockEntry {
			continue
		}
		e := actions[ai].Entry
		allRuns[e] += num(st, "runs")
		reachOK[e] += num(st, "reach_ok")
		reachAll[e] += num(st, "reach_runs")
		okWrote[e] += num(st, "ok_wrote")
		idemTimeouts[e] += num(st, "idem_timeouts")
		bad := 0
		if errs, ok := st["errs"].(map[string]any); ok {
			for _, n := range errs {
				if f, ok := n.(float64); ok {
					bad += int(f)
				}
			}
		}
		if ierrs, ok := st["infra_errs"].(map[string]any); ok {
			for _, n := range ierrs {
				if f, ok := n.(float64); ok {
					bad += int(f)
				}
			}
		}
		okRuns[e] += num(st, "runs") - bad
	}

	var violated, preserved []*Invariant
	for _, inv := range invs {
		found := false
		for k := range countIE {
			if k.inv == inv.Name {
				found = true
			}
		}
		if found {
			violated = append(violated, inv)
		} else {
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
				Count:          countIE[k],
				TotalRuns:      allRuns[k.entry],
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
						for _, p := range writeSites(e, l) {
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
			pre := ""
			if n := r.nodes[x.From]; n != nil {
				pre = n.Key
			}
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
				EntryB:     k.b,
				Seed:       seed,
				Trace:      steps,
				Pre:        pre,
				ArgsA:      x.Args,
				CtxA:       ctxA,
				ArgsB:      x.ArgsB,
				CtxB:       ctxB,
				YieldPoint: x.K,
				Ran:        append([]string(nil), x.Log...),
				Errs:       x.Err,
				Rows:       rows,
			})
		}
	}

	var idemTOKeys []string
	for e, n := range idemTimeouts {
		if n > 0 {
			idemTOKeys = append(idemTOKeys, e)
		}
	}
	sort.Strings(idemTOKeys)
	for _, e := range idemTOKeys {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("idempotency: %d retries of %s hit the per-call timeout and were not judged", idemTimeouts[e], e))
	}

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

	var uk []string
	for k := range h.unwired {
		uk = append(uk, k)
	}
	sort.Strings(uk)
	for _, k := range uk {
		rep.Unwired = append(rep.Unwired, ReportUnwired{Entry: k, Reason: h.unwired[k]})
	}

	for _, inv := range preserved {
		touch := 0
		var zeroCov []string
		for _, e := range h.entries {
			if okRuns[e.Key] > 0 {
				touch++
			} else {
				zeroCov = append(zeroCov, e.Key)
			}
		}
		sort.Strings(zeroCov)
		hd := ReportHold{
			Invariant:           inv.Name,
			Doc:                 inv.Doc,
			ExercisedEntries:    touch,
			ZeroCoverageEntries: zeroCov,
			UnwiredEntries:      append([]string(nil), uk...),
		}
		reads := map[string]bool{}
		if inv.Refs != nil {
			for _, t := range inv.Refs.Tables {
				reads[t] = true
			}
			for _, t := range inv.Refs.Pre {
				reads[t] = true
			}
		}
		for _, e := range h.entries {
			writes := false
			for t := range reads {
				if e.WritesTable(t) {
					writes = true
					break
				}
			}
			if !writes {
				continue
			}
			hd.WriterEntries++
			switch {
			case reachOK[e.Key] > 0:
				hd.ReachableEntries++
			case okWrote[e.Key] > 0:
				hd.LegalOnlyEntries = append(hd.LegalOnlyEntries, e.Key)
			default:
				hd.NeverEntries = append(hd.NeverEntries, e.Key)
			}
		}
		sort.Strings(hd.LegalOnlyEntries)
		sort.Strings(hd.NeverEntries)
		if n := len(hd.NeverEntries); n > 0 {
			hd.Reasons = append(hd.Reasons, fmt.Sprintf("%d of %d entrypoints writing its tables never completed with a write", n, hd.WriterEntries))
		}
		if n := len(hd.LegalOnlyEntries); n > 0 {
			hd.Reasons = append(hd.Reasons, fmt.Sprintf("%d of %d entrypoints writing its tables wrote only from synthetic pre-states, never from a reachable one", n, hd.WriterEntries))
		}
		unwiredW := 0
		for _, e := range h.unwiredEntries {
			for t := range reads {
				if e.WritesTable(t) {
					unwiredW++
					break
				}
			}
		}
		if unwiredW > 0 {
			hd.Reasons = append(hd.Reasons, fmt.Sprintf("%d entrypoints writing its tables could not be wired and never ran", unwiredW))
		}
		// An exhausted search.reach_states is not a reason by itself: with balances, counters or
		// timestamps the reachable space is unbounded and every search ends at its budget. The
		// reachability line reports it; here only gaps in what the entrypoints did count.
		if r.partial {
			hd.Reasons = append(hd.Reasons, "the run stopped at its time budget")
		}
		hd.Strength = "strong"
		if len(hd.Reasons) > 0 {
			hd.Strength = "weak"
		}
		rep.Holds = append(rep.Holds, hd)
	}

	covSet := map[string]bool{}
	for _, e := range h.entries {
		covSet[e.Key] = true
	}
	for k := range allRuns {
		covSet[k] = true
	}
	covKeys := make([]string, 0, len(covSet))
	for k := range covSet {
		covKeys = append(covKeys, k)
	}
	sort.Strings(covKeys)
	for _, k := range covKeys {
		ok, all := okRuns[k], allRuns[k]
		pct := 0
		if all > 0 {
			pct = 100 * ok / all
		}
		rc := ReportCoverage{
			Entry:           k,
			CompletedPct:    pct,
			OkRuns:          ok,
			TotalRuns:       all,
			ReachableOkRuns: reachOK[k],
			ReachableRuns:   reachAll[k],
		}
		if all > 0 && pct < 100 {
			errs := map[string]int{}
			for ai, st := range r.stats {
				if ai < 0 || ai >= len(actions) || actions[ai].Entry != k {
					continue
				}
				if m, ok := st["errs"].(map[string]any); ok {
					for msg, n := range m {
						if f, ok := n.(float64); ok {
							errs[msg] += int(f)
						}
					}
				}
			}
			best, bn := "", 0
			for msg, n := range errs {
				if n > bn || (n == bn && msg < best) {
					best, bn = msg, n
				}
			}
			rc.TopFailureCount = bn
			rc.TopFailure = best
		}
		rep.Coverage = append(rep.Coverage, rc)
	}

	for _, ig := range policy.Ignore {
		if ig != "" {
			if _, ok := invDoc[ig]; !ok {
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("policy.ignore references unknown invariant %q", ig))
			}
		}
	}
	rep.EvaluatePolicy(policy)
	return rep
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
			fmt.Fprintf(w, "  by %s — %d of %d runs broke it (%d from reachable states)\n",
				by.Entry, by.Count, by.TotalRuns, by.ReachableCount)
			for _, ex := range by.Examples {
				if ex.Reachable {
					if len(ex.Trace) == 0 {
						fmt.Fprintf(w, "    reach: initial state %s\n", ex.Seed)
					} else {
						fmt.Fprintf(w, "    reach: initial state %s → %s\n", ex.Seed, strings.Join(ex.Trace, " → "))
					}
				} else {
					fmt.Fprintf(w, "    reach: none found (legal pre-state %s)\n", ex.Seed)
				}
				fmt.Fprintf(w, "    pre:   %s\n", ex.Pre)
				fmt.Fprintf(w, "    call:  %s\n", callString(ex.Call, ex.Args, ex.Ctx))
				var steps []string
				for i, l := range ex.Ran {
					if i == ex.FailAt {
						steps = append(steps, "⟂")
					}
					steps = append(steps, l)
				}
				if ex.FailAt >= len(ex.Ran) {
					steps = append(steps, "⟂")
				}
				fmt.Fprintf(w, "    ran:   %s   (⟂ = first commit where it fails)\n", strings.Join(steps, " → "))
				if ex.Err != "" || ex.Panic != "" {
					fmt.Fprintf(w, "    then:  %s%s\n", ex.Err, ex.Panic)
				}
				fmt.Fprintf(w, "    post:  %s   (* = changed)\n", ex.Post)
				fmt.Fprintf(w, "    rows:  %s\n", strings.Join(ex.Rows, ", "))
				if len(ex.WritesBefore) > 0 {
					fmt.Fprintf(w, "    writes before ⟂: %s\n", strings.Join(ex.WritesBefore, "; "))
				}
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
			fmt.Fprintf(w, "    reach: initial state %s", rc.Seed)
			if len(rc.Trace) > 0 {
				fmt.Fprintf(w, " → %s", strings.Join(rc.Trace, " → "))
			}
			fmt.Fprintln(w)
			if rc.Pre != "" {
				fmt.Fprintf(w, "    pre:   %s\n", rc.Pre)
			}
			fmt.Fprintf(w, "    A:     %s, paused at yield point %d\n", callString(rc.EntryA, rc.ArgsA, rc.CtxA), rc.YieldPoint)
			fmt.Fprintf(w, "    B:     %s\n", callString(rc.EntryB, rc.ArgsB, rc.CtxB))
			fmt.Fprintf(w, "    ran:   %s   (‖ = B runs here)\n", strings.Join(rc.Ran, " → "))
			if rc.Errs != "" {
				fmt.Fprintf(w, "    errs:  %s\n", rc.Errs)
			}
			fmt.Fprintf(w, "    rows:  %s\n", strings.Join(rc.Rows, ", "))
		}
		fmt.Fprintln(w)
	}

	if len(r.Idempotency) > 0 {
		for _, id := range r.Idempotency {
			var reasons []string
			if id.StateChanged {
				reasons = append(reasons, "state changed on repeat call")
			}
			if len(id.Violations) > 0 {
				reasons = append(reasons, "violated "+strings.Join(id.Violations, ", "))
			}
			desc := strings.Join(reasons, "; ")
			if desc != "" {
				fmt.Fprintf(w, "NON-IDEMPOTENT %s — %s\n", id.Entry, desc)
			} else {
				fmt.Fprintf(w, "NON-IDEMPOTENT %s\n", id.Entry)
			}
			if len(id.Trace) == 0 {
				fmt.Fprintf(w, "  reach: initial state %s\n", id.Seed)
			} else {
				fmt.Fprintf(w, "  reach: initial state %s → %s\n", id.Seed, strings.Join(id.Trace, " → "))
			}
			fmt.Fprintf(w, "  call:  %s  (repeated with same arguments)\n", callString(id.Entry, id.Args, id.Ctx))
			fmt.Fprintf(w, "  pre:   %s\n", id.Pre)
			if len(id.Ran) > 0 {
				fmt.Fprintf(w, "  ran:   %s\n", strings.Join(id.Ran, " → "))
			}
			if id.Err != "" || id.Panic != "" {
				fmt.Fprintf(w, "  then:  %s%s\n", id.Err, id.Panic)
			}
			fmt.Fprintf(w, "  post:  %s   (* = changed)\n", id.Post)
		}
		fmt.Fprintln(w)
	}

	for _, hd := range r.Holds {
		if hd.Strength != "weak" {
			fmt.Fprintf(w, "HOLDS (in scope)  %s — all %d entrypoints writing its tables completed with writes from reachable states, none broke it\n",
				hd.Invariant, hd.WriterEntries)
			continue
		}
		fmt.Fprintf(w, "HOLDS (weak)  %s — no completed run broke it, but only %d of %d entrypoints writing its tables completed with a write from a reachable state\n",
			hd.Invariant, hd.ReachableEntries, hd.WriterEntries)
		for _, rs := range hd.Reasons {
			fmt.Fprintf(w, "    %s\n", rs)
		}
		if len(hd.NeverEntries) > 0 {
			fmt.Fprintf(w, "    never completed with a write: %s\n", strings.Join(hd.NeverEntries, ", "))
		}
		if len(hd.LegalOnlyEntries) > 0 {
			fmt.Fprintf(w, "    wrote only from synthetic pre-states: %s\n", strings.Join(hd.LegalOnlyEntries, ", "))
		}
	}
	fmt.Fprintln(w)

	fmt.Fprintln(w, "COVERAGE")
	for _, c := range r.Coverage {
		if c.TotalRuns == 0 {
			fmt.Fprintf(w, "  %-48s 0/0 runs (no arguments resolved or never ran)\n", c.Entry)
			continue
		}
		pct := fmt.Sprintf("%3d%%", c.CompletedPct)
		if c.CompletedPct == 0 && c.OkRuns > 0 {
			pct = " <1%"
		}
		line := fmt.Sprintf("  %-48s %s runs completed (%d with writes from reachable states)", c.Entry, pct, c.ReachableOkRuns)
		if c.CompletedPct < 100 && c.TopFailureCount > 0 {
			line += fmt.Sprintf("; top failure (%d): %s", c.TopFailureCount, c.TopFailure)
		}
		fmt.Fprintln(w, line)
	}
	for _, u := range r.Unwired {
		fmt.Fprintf(w, "  %-48s not run: %s\n", u.Entry, u.Reason)
	}
	for _, n := range r.ContextNotes {
		fmt.Fprintf(w, "  %s\n", n)
	}
	for _, e := range r.SeedErrors {
		fmt.Fprintf(w, "  pre-state failed to load: %s\n", e)
	}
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

// stateView prints the focus columns (those the invariants enumerate) of pre, and of post the
// focus columns plus every column that differs from the matching pre row (marked *).
func stateView(pre, post []string, focus map[string]map[string]bool) (string, string) {
	if len(pre) == 0 && len(post) == 0 {
		return "(empty)", "(empty)"
	}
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
	return strings.Join(preOut, " "), strings.Join(postOut, " ")
}
