package plothole

import (
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
)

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
	UncoveredCovers     []string `json:"uncovered_covers,omitempty"`
	// StandIns lists writers that ran with a generated zero-value stub in place of a dependency
	StandIns []string `json:"stand_ins,omitempty"`
}

// ReportCover is the outcome of a `-- cover:` reachability milestone query.
type ReportCover struct {
	Name    string   `json:"name"`
	Doc     string   `json:"doc,omitempty"`
	For     []string `json:"for,omitempty"`
	Covered bool     `json:"covered"`
	Ignored bool     `json:"ignored,omitempty"`
	Seed    string   `json:"seed,omitempty"`
	Trace   []string `json:"trace,omitempty"`
	State   string   `json:"state,omitempty"`
	Rows    []string `json:"rows,omitempty"`
	Err     string   `json:"err,omitempty"`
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

type entryRunStats struct {
	okRuns       map[string]int
	allRuns      map[string]int
	reachOK      map[string]int
	reachAll     map[string]int
	okWrote      map[string]int
	okBroken     map[string]map[string]int // entry -> invariant -> reachOK runs from states that already broke it
	idemTimeouts map[string]int
}

func collectEntryRunStats(actions []planAction, stats map[int]map[string]any) entryRunStats {
	es := entryRunStats{
		okRuns:       map[string]int{},
		okBroken:     map[string]map[string]int{},
		allRuns:      map[string]int{},
		reachOK:      map[string]int{},
		reachAll:     map[string]int{},
		okWrote:      map[string]int{},
		idemTimeouts: map[string]int{},
	}
	for ai, st := range stats {
		if ai < 0 || ai >= len(actions) || actions[ai].Entry == AdvanceClockEntry {
			continue
		}
		e := actions[ai].Entry
		es.allRuns[e] += num(st, "runs")
		es.reachOK[e] += num(st, "reach_ok")
		es.reachAll[e] += num(st, "reach_runs")
		es.okWrote[e] += num(st, "ok_wrote")
		if m, ok := st["ok_broken"].(map[string]any); ok {
			if es.okBroken[e] == nil {
				es.okBroken[e] = map[string]int{}
			}
			for inv, n := range m {
				if f, ok := n.(float64); ok {
					es.okBroken[e][inv] += int(f)
				}
			}
		}
		es.idemTimeouts[e] += num(st, "idem_timeouts")
		bad := sumStatMap(st, "errs") + sumStatMap(st, "infra_errs")
		es.okRuns[e] += num(st, "runs") - bad
	}
	return es
}

func sumStatMap(st map[string]any, key string) int {
	m, ok := st[key].(map[string]any)
	if !ok {
		return 0
	}
	total := 0
	for _, n := range m {
		if f, ok := n.(float64); ok {
			total += int(f)
		}
	}
	return total
}

func invariantReadTables(inv *Invariant) map[string]bool {
	reads := map[string]bool{}
	if inv.Refs == nil {
		return reads
	}
	for _, t := range inv.Refs.Tables {
		reads[t] = true
	}
	for _, t := range inv.Refs.Pre {
		reads[t] = true
	}
	return reads
}

func entryWritesAny(e *Entry, tables map[string]bool) bool {
	for t := range tables {
		if e.WritesTable(t) {
			return true
		}
	}
	return false
}

func coverAppliesTo(c *Cover, inv *Invariant, invReads map[string]bool) bool {
	if len(c.For) > 0 {
		for _, target := range c.For {
			if target == "*" || target == inv.Name {
				return true
			}
		}
		return false
	}
	if c.Refs == nil {
		return false
	}
	for _, t := range c.Refs.Tables {
		if invReads[t] {
			return true
		}
	}
	return false
}

func evaluateHolds(preserved []*Invariant, covers []*Cover, repCovers []ReportCover, h *harness, unwiredKeys []string, es entryRunStats, partial bool) []ReportHold {
	rcByName := make(map[string]ReportCover, len(repCovers))
	for _, rc := range repCovers {
		rcByName[rc.Name] = rc
	}
	holds := make([]ReportHold, 0, len(preserved))
	for _, inv := range preserved {
		holds = append(holds, evaluateHold(inv, covers, rcByName, h, unwiredKeys, es, partial))
	}
	return holds
}

func evaluateHold(inv *Invariant, covers []*Cover, rcByName map[string]ReportCover, h *harness, unwiredKeys []string, es entryRunStats, partial bool) ReportHold {
	touch := 0
	var zeroCov []string
	for _, e := range h.entries {
		if es.okRuns[e.Key] > 0 {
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
		UnwiredEntries:      append([]string(nil), unwiredKeys...),
	}
	reads := invariantReadTables(inv)
	broken := 0
	for _, e := range h.entries {
		if !entryWritesAny(e, reads) {
			continue
		}
		hd.WriterEntries++
		var stubs []string
		for _, s := range uniqueStrings(h.standIns[e.Key]) {
			if name, isNil := strings.CutPrefix(s, "nil "); isNil {
				hd.Reasons = append(hd.Reasons, e.Key+" ran with "+name+" left nil")
			} else {
				stubs = append(stubs, s)
			}
		}
		if len(stubs) > 0 {
			hd.StandIns = append(hd.StandIns, e.Key+" with "+strings.Join(stubs, ", "))
		}
		if n := es.reachOK[e.Key]; n > 0 && es.okBroken[e.Key][inv.Name] >= n {
			broken++
		}
		switch {
		case es.reachOK[e.Key] > 0:
			hd.ReachableEntries++
		case es.okWrote[e.Key] > 0:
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
	if broken > 0 {
		hd.Reasons = append(hd.Reasons, fmt.Sprintf("%d of %d entrypoints writing its tables only ran from states that already broke it: start from a seed that satisfies it", broken, hd.WriterEntries))
	}
	unwiredW := 0
	for _, e := range h.unwiredEntries {
		if entryWritesAny(e, reads) {
			unwiredW++
		}
	}
	if unwiredW > 0 {
		hd.Reasons = append(hd.Reasons, fmt.Sprintf("%d entrypoints writing its tables could not be wired and never ran", unwiredW))
	}
	// An exhausted search.reach_states is not a reason by itself: with balances, counters or
	// timestamps the reachable space is unbounded and every search ends at its budget. The
	// reachability line reports it; here only gaps in what the entrypoints did count.
	if partial {
		hd.Reasons = append(hd.Reasons, "the run stopped at its time budget")
	}
	if h.learnCut != "" {
		hd.Reasons = append(hd.Reasons, h.learnCut)
	}
	for _, c := range covers {
		rc := rcByName[c.Name]
		if rc.Ignored || rc.Covered {
			continue
		}
		if coverAppliesTo(c, inv, reads) {
			if rc.Err != "" {
				hd.Reasons = append(hd.Reasons, "cover "+c.Name+" errored")
			} else {
				hd.Reasons = append(hd.Reasons, "cover "+c.Name+" not reached")
			}
			hd.UncoveredCovers = append(hd.UncoveredCovers, c.Name)
		}
	}
	if hd.WriterEntries == 0 {
		hd.Reasons = append(hd.Reasons, "no checked entrypoint writes its tables")
	}
	hd.Strength = "strong"
	if len(hd.Reasons) > 0 {
		hd.Strength = "weak"
	}
	return hd
}

func buildCoverage(entries []*Entry, actions []planAction, stats map[int]map[string]any, es entryRunStats) []ReportCoverage {
	covSet := map[string]bool{}
	for _, e := range entries {
		covSet[e.Key] = true
	}
	for k := range es.allRuns {
		covSet[k] = true
	}
	covKeys := make([]string, 0, len(covSet))
	for k := range covSet {
		covKeys = append(covKeys, k)
	}
	sort.Strings(covKeys)

	cov := make([]ReportCoverage, 0, len(covKeys))
	for _, k := range covKeys {
		ok, all := es.okRuns[k], es.allRuns[k]
		pct := 0
		if all > 0 {
			pct = 100 * ok / all
		}
		rc := ReportCoverage{
			Entry:           k,
			CompletedPct:    pct,
			OkRuns:          ok,
			TotalRuns:       all,
			ReachableOkRuns: es.reachOK[k],
			ReachableRuns:   es.reachAll[k],
		}
		if all > 0 && pct < 100 {
			rc.TopFailure, rc.TopFailureCount = topEntryFailure(k, actions, stats)
		}
		cov = append(cov, rc)
	}
	return cov
}

func topEntryFailure(entry string, actions []planAction, stats map[int]map[string]any) (string, int) {
	errs := map[string]int{}
	for ai, st := range stats {
		if ai < 0 || ai >= len(actions) || actions[ai].Entry != entry {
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
	return best, bn
}

func formatHoldsText(w io.Writer, holds []ReportHold) {
	standIns := func(hd ReportHold) {
		if len(hd.StandIns) > 0 {
			fmt.Fprintf(w, "    behind stubs that answer with zero values: %s\n", strings.Join(hd.StandIns, "; "))
		}
	}
	for _, hd := range holds {
		if hd.Strength != "weak" {
			fmt.Fprintf(w, "HOLDS (in scope)  %s — all %d entrypoints writing its tables completed with writes from reachable states, none broke it\n",
				hd.Invariant, hd.WriterEntries)
			standIns(hd)
			continue
		}
		if hd.ReachableEntries < hd.WriterEntries {
			fmt.Fprintf(w, "HOLDS (weak)  %s — no completed run broke it, but only %d of %d entrypoints writing its tables completed with a write from a reachable state\n",
				hd.Invariant, hd.ReachableEntries, hd.WriterEntries)
		} else {
			fmt.Fprintf(w, "HOLDS (weak)  %s — no completed run broke it, but coverage is incomplete (%d of %d writers reached)\n",
				hd.Invariant, hd.ReachableEntries, hd.WriterEntries)
		}
		for _, rs := range hd.Reasons {
			fmt.Fprintf(w, "    %s\n", rs)
		}
		if len(hd.NeverEntries) > 0 {
			fmt.Fprintf(w, "    never completed with a write: %s\n", strings.Join(hd.NeverEntries, ", "))
		}
		if len(hd.LegalOnlyEntries) > 0 {
			fmt.Fprintf(w, "    wrote only from synthetic pre-states: %s\n", strings.Join(hd.LegalOnlyEntries, ", "))
		}
		standIns(hd)
	}
	fmt.Fprintln(w)
}

func formatCoversText(w io.Writer, covers []ReportCover) {
	if len(covers) == 0 {
		return
	}
	fmt.Fprintln(w, "COVER")
	for _, c := range covers {
		tag := "UNCOVERED"
		if c.Err != "" {
			tag = "ERROR"
		} else if c.Covered {
			tag = "COVERED"
		}
		if c.Ignored {
			tag = "IGNORED " + tag
		}
		if c.Doc != "" {
			fmt.Fprintf(w, "  %-10s %s — %s\n", tag, c.Name, c.Doc)
		} else {
			fmt.Fprintf(w, "  %-10s %s\n", tag, c.Name)
		}
		if c.Err != "" {
			fmt.Fprintf(w, "    error: %s\n", c.Err)
			continue
		}
		if c.Covered {
			if len(c.Trace) == 0 {
				fmt.Fprintf(w, "    reach: initial state %s\n", c.Seed)
			} else {
				fmt.Fprintf(w, "    reach: initial state %s → %s\n", c.Seed, strings.Join(c.Trace, " → "))
			}
			if c.State != "" {
				fmt.Fprintf(w, "    state: %s\n", c.State)
			}
		}
	}
	fmt.Fprintln(w)
}

func uniqueStrings(in []string) []string {
	in = append([]string(nil), in...)
	sort.Strings(in)
	return slices.Compact(in)
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func formatCoverageText(w io.Writer, r *Report) {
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
			line += fmt.Sprintf("; top failure (%d): %s", c.TopFailureCount, clip(c.TopFailure, 160))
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
}
