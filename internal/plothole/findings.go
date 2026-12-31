package plothole

import (
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
)

// How each finding reads, in the text report and in the Markdown one alike: what is needed to
// repeat it by hand, one `label: value` per line.

func printLines(w io.Writer, indent string, lines []string) {
	for _, l := range lines {
		fmt.Fprintln(w, indent+l)
	}
}

const changedMark = "   (* = changed)"

func reachLine(seed string, trace []string) string {
	return "reach: " + strings.Join(append([]string{"initial state " + seed}, trace...), " → ")
}

// at adds the place in the code, when it is known.
func at(what string, pos ...string) string {
	if where := strings.Join(pos, " or "); where != "" {
		return what + " @ " + where
	}
	return what
}

func (by ReportViolationBy) heading() string {
	return fmt.Sprintf("by %s — %d of %d runs broke it (%d from reachable states)", by.Entry, by.Count, by.TotalRuns, by.ReachableCount)
}

func (ex ReportExample) lines(entryPos string) []string {
	reach := reachLine(ex.Seed, ex.Trace)
	if !ex.Reachable {
		reach = "reach: none found (legal pre-state " + ex.Seed + ")"
	}
	out := []string{reach, "pre:   " + ex.Pre, "call:  " + at(callString(ex.Call, ex.Args, ex.Ctx), entryPos)}
	if ex.Derived != "" {
		out = append(out, "args:  "+ex.Derived)
	}
	ran := slices.Insert(slices.Clone(ex.Ran), min(max(ex.FailAt, 0), len(ex.Ran)), "⟂")
	out = append(out, "ran:   "+strings.Join(ran, " → ")+"   (⟂ = first commit where it fails)")
	if ex.Err+ex.Panic != "" {
		out = append(out, "then:  "+ex.Err+ex.Panic)
	}
	out = append(out, "post:  "+ex.Post+changedMark, "rows:  "+strings.Join(ex.Rows, ", "))
	if len(ex.WritesBefore) > 0 {
		out = append(out, "writes before ⟂: "+strings.Join(ex.WritesBefore, "; "))
	}
	return out
}

func (x ReportRace) lines() []string {
	paused := fmt.Sprintf("paused at yield point %d", x.YieldPoint)
	if x.Paused != "" {
		paused = "paused before " + x.Paused
	}
	out := []string{
		reachLine(x.Seed, x.Trace), "pre:   " + x.Pre,
		"A:     " + at(callString(x.EntryA, x.ArgsA, x.CtxA), x.EntryAPos) + ", " + paused,
		"B:     " + at(callString(x.EntryB, x.ArgsB, x.CtxB), x.EntryBPos),
		"ran:   " + strings.Join(x.Ran, " → ") + "   (‖ = B runs here)",
	}
	if x.Errs != "" {
		out = append(out, "errs:  "+x.Errs)
	}
	return append(out, "post:  "+x.Post+changedMark, "rows:  "+strings.Join(x.Rows, ", "))
}

// verdict is the kind of the finding and what happened, in a sentence.
func (f ReportFault) verdict() (tag, what string) {
	stmt := f.Statement
	if len(f.Also) > 0 {
		stmt = fmt.Sprintf("%s (or %s)", stmt, clip(strings.Join(f.Also, ", "), 160))
	}
	switch f.Kind {
	case "invariant":
		return "VIOLATED (when a statement fails)", fmt.Sprintf("%s — by %s when %s fails", strings.Join(f.Violations, ", "), f.Entry, stmt)
	case "partial":
		return "HALF WRITTEN", fmt.Sprintf("%s returns an error when %s fails, but part of its writes stay", f.Entry, stmt)
	case "saved":
		return "WRITTEN TWICE", fmt.Sprintf("%s returns an error when %s fails although everything was saved, and a retry writes again", f.Entry, stmt)
	case "other":
		return "CHANGED ANYWAY", fmt.Sprintf("%s returns an error when %s fails, and writes something after that", f.Entry, stmt)
	}
	return "SWALLOWED", fmt.Sprintf("%s returns success although %s failed, and the result is not the usual one", f.Entry, stmt)
}

func (f ReportFault) lines() []string {
	ran := slices.Clone(f.Ran)
	if f.At >= 1 && f.At <= len(ran) {
		ran[f.At-1] += " ✗"
	}
	out := []string{
		reachLine(f.Seed, f.Trace), "call:  " + at(callString(f.Entry, f.Args, f.Ctx), f.EntryPos),
		"ran:   " + strings.Join(ran, " → ") + "   (✗ = made to fail)",
		fmt.Sprintf("fails: statement %d, %s", f.At, at(f.Statement, f.StatementPos...)),
	}
	if f.Err != "" {
		out = append(out, "said:  "+clip(f.Err, 160))
	}
	out = append(out, "pre:   "+f.Pre, "post:  "+f.Post+changedMark)
	if len(f.Stays) > 0 {
		out = append(out, "stays: "+strings.Join(f.Stays, " "))
	}
	if len(f.Missing) > 0 {
		out = append(out, "lacks: "+strings.Join(f.Missing, " "))
	}
	return out
}

func (x ReportIdempotency) heading() string {
	var why []string
	if x.StateChanged {
		why = append(why, "state changed on repeat call")
	}
	if len(x.Violations) > 0 {
		why = append(why, "violated "+strings.Join(x.Violations, ", "))
	}
	if len(why) == 0 {
		return x.Entry
	}
	return x.Entry + " — " + strings.Join(why, "; ")
}

func (x ReportIdempotency) lines() []string {
	out := []string{
		reachLine(x.Seed, x.Trace),
		"call:  " + at(callString(x.Entry, x.Args, x.Ctx), x.EntryPos) + "  (repeated with same arguments)",
		"pre:   " + x.Pre,
	}
	if len(x.Ran) > 0 {
		out = append(out, "ran:   "+strings.Join(x.Ran, " → "))
	}
	if x.Err+x.Panic != "" {
		out = append(out, "then:  "+x.Err+x.Panic)
	}
	return append(out, "post:  "+x.Post+changedMark)
}

// verdict is what became of the promise, in a word and in a sentence.
func (l ReportLeave) verdict() (tag, what string) {
	by := "a call"
	if len(l.By) > 0 {
		by = strings.Join(l.By, " or ")
	}
	switch l.Kind {
	case "error":
		return "NOT CHECKED", "its query failed on some state, so nothing can be said about it: " + oneLine(l.Err)
	case "leaves":
		return "LEAVES", fmt.Sprintf("in %d reached states, %s made each row leave", l.States, by)
	case "unseen":
		return "LEAVES (unseen)", "no reached state had such a row, so nothing was checked"
	case "cut":
		after := "before any state was tried"
		if l.States > 0 && l.Stuck == 0 {
			after = fmt.Sprintf("after %d states, and each row left in those", l.States)
		} else if l.States > 0 {
			after = fmt.Sprintf("after %d states, and no call was found yet that makes such a row leave (plothole args)", l.States)
		}
		return "LEAVES (unfinished)", "the time budget ran out " + after
	case "never":
		return "NEVER LEAVES", fmt.Sprintf("%s never made a row leave, in %d reached states: either nothing can, or no working arguments were found (plothole args)", by, l.States)
	}
	return "STUCK", fmt.Sprintf("%s made such rows leave in other states, but not in %d of them", by, l.Stuck)
}

// lines show the state in which a row stays; there is none when the promise was kept or not checked.
func (l ReportLeave) lines() []string {
	if l.Kind != "stuck" && l.Kind != "never" {
		return nil
	}
	out := []string{"row:   " + strings.Join(l.Rows, ", "), reachLine(l.Seed, l.Trace), "state: " + l.State}
	for _, e := range l.Tried {
		out = append(out, "tried: "+at(e.Entry, e.Pos))
	}
	for _, a := range l.Answers {
		out = append(out, "said:  "+clip(oneLine(a), 200))
	}
	return out
}

// ReportInitialState is what a state that findings start from was made of.
type ReportInitialState struct {
	Name   string   `json:"name"`
	Origin string   `json:"origin,omitempty"` // the seed file, or file:line of the PlotholeSeed hook
	Stmts  []string `json:"stmts,omitempty"`  // a hook runs Go code instead
}

// addInitialStates lists the states the findings cite, once each and in the order they do. Seed
// files are named relative to dir, the module, like every other place in the report.
func (r *Report) addInitialStates(seeds []Seed, h *harness, dir string) {
	known := map[string]ReportInitialState{}
	for _, s := range seeds {
		st := ReportInitialState{Name: s.Name, Origin: s.File, Stmts: s.Stmts}
		if rel, err := filepath.Rel(dir, s.File); err == nil && s.File != "" {
			st.Origin = rel
		}
		if _, dup := known[s.Name]; !dup {
			known[s.Name] = st
		}
	}
	for _, name := range h.seedHooks {
		known["hook:"+name] = ReportInitialState{Name: "hook:" + name, Origin: h.seedHookPos[name]}
	}
	cite := func(name string) {
		if st, ok := known[name]; ok {
			r.InitialStates = append(r.InitialStates, st)
			delete(known, name)
		}
	}
	for _, v := range r.Violations {
		for _, by := range v.By {
			for _, ex := range by.Examples {
				cite(ex.Seed)
			}
		}
	}
	for _, x := range r.Races {
		cite(x.Seed)
	}
	for _, l := range r.Leaves {
		cite(l.Seed)
	}
	for _, f := range r.Faults {
		cite(f.Seed)
	}
	for _, x := range r.Idempotency {
		cite(x.Seed)
	}
}

const shownStmts = 12 // of an initial state; the JSON report has all

// lines name the state and say how to create it. The statements of a seed file are left in it.
func (s ReportInitialState) lines() []string {
	switch {
	case s.Origin != "" && len(s.Stmts) == 0:
		return []string{s.Name + ": PlotholeSeed @ " + s.Origin}
	case s.Origin != "":
		return []string{fmt.Sprintf("%s: %d statements in %s", s.Name, len(s.Stmts), s.Origin)}
	case len(s.Stmts) == 0:
		return []string{s.Name + ": an empty database"}
	}
	out := []string{s.Name + ":"}
	for i, stmt := range s.Stmts {
		if i == shownStmts {
			out = append(out, fmt.Sprintf("  … and %d more statements (-format json has all)", len(s.Stmts)-i))
			break
		}
		out = append(out, "  "+clip(strings.ReplaceAll(stmt, "\n", " "), 300))
	}
	return out
}
