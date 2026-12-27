package plothole

import (
	"fmt"
	"io"
	"strings"
)

// ReportLeave is what happened to one `-- leaves:` promise.
type ReportLeave struct {
	Name string   `json:"name"`
	Doc  string   `json:"doc,omitempty"`
	By   []string `json:"by,omitempty"`
	// Kind: leaves (every row left), stuck (rows left in some states and not in this one), never
	// (no row left in any state), unseen (no reached state had such a row), cut (out of time)
	Kind    string   `json:"kind"`
	States  int      `json:"states"`            // reached states with such rows in which the calls were tried
	Stuck   int      `json:"stuck,omitempty"`   // of those tried, how many kept some row
	Rows    []string `json:"rows,omitempty"`    // the rows that stay, in the state shown
	Seed    string   `json:"seed,omitempty"`    // how the state shown is reached
	Trace   []string `json:"trace,omitempty"`   //
	State   string   `json:"state,omitempty"`   //
	Answers []string `json:"answers,omitempty"` // what the calls answered there, most frequent first
	Err     string   `json:"err,omitempty"`     // the query failed
}

// namesEntry reports whether name, as a person writes it, is that entrypoint: the whole key or
// its end (Service.Refuse for orders.Service.Refuse).
func namesEntry(name, key string) bool {
	return name == key || strings.HasSuffix(key, "."+name)
}

func (r *Report) addLeaves(decl []*Leave, res *results, actions []planAction, focus map[string]map[string]bool, policy PolicyCfg) {
	for _, o := range res.leaves {
		l := ReportLeave{Name: o.Cover, Kind: o.Fault, States: o.K, Stuck: o.B, Rows: o.Rows, Err: o.Err}
		for _, d := range decl {
			if d.Name == l.Name {
				l.Doc, l.By = d.Doc, d.By
			}
		}
		if len(l.Rows) > 0 {
			l.Seed, l.Trace = res.trace(o.From, actions)
			l.State, _ = stateView(o.Before, nil, focus)
		}
		for _, a := range o.Log {
			l.Answers = append(l.Answers, strings.TrimSpace(a[6:]))
		}
		if l.Err != "" {
			r.HarnessErrors = append(r.HarnessErrors, ReportHarnessError{Message: "leaves " + l.Err, Count: 1})
		}
		r.Leaves = append(r.Leaves, l)
	}
	if len(r.Leaves) > 0 {
		r.EvaluatePolicy(policy)
	}
}

func formatLeaves(w io.Writer, r *Report) {
	for _, l := range r.Leaves {
		by := "a call"
		if len(l.By) > 0 {
			by = strings.Join(l.By, " or ")
		}
		switch l.Kind {
		case "leaves":
			fmt.Fprintf(w, "LEAVES  %s — in %d reached states, %s made each row leave\n", l.Name, l.States, by)
			continue
		case "unseen":
			fmt.Fprintf(w, "LEAVES (unseen)  %s — no reached state had such a row, so nothing was checked\n", l.Name)
			continue
		case "cut":
			fmt.Fprintf(w, "LEAVES (unfinished)  %s — the time budget ran out ", l.Name)
			switch {
			case l.States == 0:
				fmt.Fprintln(w, "before any state was tried")
			case l.Stuck == 0:
				fmt.Fprintf(w, "after %d states, and each row left in those\n", l.States)
			default:
				fmt.Fprintf(w, "after %d states, and no call was found yet that makes such a row leave (plothole args)\n", l.States)
			}
			continue
		case "never":
			fmt.Fprintf(w, "NEVER LEAVES  %s — %s never made a row leave, in %d reached states: either nothing can, or no working arguments were found (plothole args)\n", l.Name, by, l.States)
		case "stuck":
			fmt.Fprintf(w, "STUCK  %s — %s made such rows leave in other states, but not in %d of them\n", l.Name, by, l.Stuck)
		}
		reach := "initial state " + l.Seed
		if len(l.Trace) > 0 {
			reach += " → " + strings.Join(l.Trace, " → ")
		}
		fmt.Fprintf(w, "  row:   %s\n  reach: %s\n  state: %s\n", strings.Join(l.Rows, ", "), reach, l.State)
		for _, a := range l.Answers {
			fmt.Fprintf(w, "  said:  %s\n", clip(oneLine(a), 200))
		}
	}
	if len(r.Leaves) > 0 {
		fmt.Fprintln(w)
	}
}
