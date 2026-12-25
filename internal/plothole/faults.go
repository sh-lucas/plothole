package plothole

import (
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
)

func (r *results) reportFaults(actions []planAction, focus map[string]map[string]bool) []ReportFault {
	var out []ReportFault
	for _, x := range r.faults {
		if x.Action < 0 || x.Action >= len(actions) || x.K < 1 || x.K > len(x.Log) {
			continue
		}
		f := ReportFault{Entry: actions[x.Action].Entry, Kind: x.Fault, Statement: x.Log[x.K-1], At: x.K, Args: x.Args, Ctx: x.Ctx, Ran: x.Log, Err: x.Err + x.Panic}
		f.Seed, f.Trace = r.trace(x.From, actions)
		f.Pre, f.Post = stateView(x.Before, x.After, focus)
		for _, v := range x.Viol {
			f.Violations = append(f.Violations, v.Inv)
		}
		for _, row := range x.Expect {
			if x.Fault != "saved" && !slices.Contains(x.After, row) {
				f.Missing = append(f.Missing, row)
			}
		}
		f.Missing, f.Stays = append(f.Missing, x.Lacks...), x.Stays
		// the same outcome for another statement of the same call is the same finding
		same := slices.IndexFunc(out, func(o ReportFault) bool {
			return o.Entry == f.Entry && o.Kind == f.Kind && slices.Equal(o.Violations, f.Violations)
		})
		if same >= 0 {
			if !slices.Contains(out[same].Also, f.Statement) && out[same].Statement != f.Statement {
				out[same].Also = append(out[same].Also, f.Statement)
			}
			continue
		}
		out = append(out, f)
	}
	rank := map[string]int{"invariant": 0, "swallowed": 1, "partial": 2, "saved": 3, "other": 4}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if rank[a.Kind] != rank[b.Kind] {
			return rank[a.Kind] < rank[b.Kind]
		}
		if a.Entry != b.Entry {
			return a.Entry < b.Entry
		}
		return a.At < b.At
	})
	return out
}

func formatFaults(w io.Writer, r *Report) {
	if len(r.Faults) == 0 {
		return
	}
	for _, f := range r.Faults {
		what := f.Statement
		if len(f.Also) > 0 {
			what = fmt.Sprintf("%s (or %s)", what, clip(strings.Join(f.Also, ", "), 160))
		}
		switch f.Kind {
		case "invariant":
			fmt.Fprintf(w, "VIOLATED (when a statement fails)  %s — by %s when %s fails\n", strings.Join(f.Violations, ", "), f.Entry, what)
		case "partial":
			fmt.Fprintf(w, "HALF WRITTEN  %s returns an error when %s fails, but part of its writes stay\n", f.Entry, what)
		case "saved":
			fmt.Fprintf(w, "WRITTEN TWICE  %s returns an error when %s fails although everything was saved, and a retry writes again\n", f.Entry, what)
		case "other":
			fmt.Fprintf(w, "CHANGED ANYWAY  %s returns an error when %s fails, and writes something after that\n", f.Entry, what)
		case "swallowed":
			fmt.Fprintf(w, "SWALLOWED  %s returns success although %s failed, and the result is not the usual one\n", f.Entry, what)
		}
		reach := "initial state " + f.Seed
		if len(f.Trace) > 0 {
			reach += " → " + strings.Join(f.Trace, " → ")
		}
		ran := append([]string(nil), f.Ran...)
		ran[f.At-1] += " ✗"
		fmt.Fprintf(w, "  reach: %s\n  call:  %s\n  ran:   %s   (✗ = made to fail)\n", reach, callString(f.Entry, f.Args, f.Ctx), strings.Join(ran, " → "))
		if f.Err != "" {
			fmt.Fprintf(w, "  said:  %s\n", clip(f.Err, 160))
		}
		fmt.Fprintf(w, "  pre:   %s\n  post:  %s   (* = changed)\n", f.Pre, f.Post)
		if len(f.Stays) > 0 {
			fmt.Fprintf(w, "  stays: %s\n", strings.Join(f.Stays, " "))
		}
		if len(f.Missing) > 0 {
			fmt.Fprintf(w, "  lacks: %s\n", strings.Join(f.Missing, " "))
		}
	}
	fmt.Fprintln(w)
}
