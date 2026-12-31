package plothole

import (
	"slices"
	"strings"
)

// ReportLeave is what happened to one `-- leaves:` promise.
type ReportLeave struct {
	Name string   `json:"name"`
	Doc  string   `json:"doc,omitempty"`
	By   []string `json:"by,omitempty"`
	// Tried are the entrypoints By names or, without By, the ones whose answers are in Answers
	Tried []ReportEntryPos `json:"tried,omitempty"`
	// Kind: leaves (every row left), stuck (rows left in some states and not in this one), never
	// (no row left in any state), unseen (no reached state had such a row), cut (out of time), error
	// (the query failed, so nothing can be said)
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

// ReportEntryPos is an entrypoint and the file:line of its declaration.
type ReportEntryPos struct {
	Entry string `json:"entry"`
	Pos   string `json:"pos"`
}

// namesEntry reports whether name, as a person writes it, is that entrypoint: the whole key or
// its end (Service.Refuse for orders.Service.Refuse, that for internal/orders.Service.Refuse).
func namesEntry(name, key string) bool {
	return name == key || strings.HasSuffix(key, "."+name) || strings.HasSuffix(key, "/"+name)
}

func (r *Report) addLeaves(decl []*Leave, res *results, actions []planAction, entries []*Entry, focus map[string]map[string]bool, policy PolicyCfg) {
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
		for _, e := range entries {
			by := slices.ContainsFunc(l.By, func(name string) bool { return namesEntry(name, e.Key) })
			said := slices.ContainsFunc(l.Answers, func(a string) bool { return strings.HasPrefix(a, e.Key+": ") })
			if by || len(l.By) == 0 && said {
				l.Tried = append(l.Tried, ReportEntryPos{e.Key, e.Pos})
			}
		}
		if l.Err != "" {
			r.HarnessErrors = append(r.HarnessErrors, ReportHarnessError{Message: "leaves " + l.Name + ": " + l.Err, Count: 1})
			if l.Kind != "stuck" && l.Kind != "never" { // those were seen where the query worked
				l.Kind = "error"
			}
		}
		r.Leaves = append(r.Leaves, l)
	}
	if len(r.Leaves) > 0 {
		r.EvaluatePolicy(policy)
	}
}
