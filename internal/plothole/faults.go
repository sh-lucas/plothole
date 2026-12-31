package plothole

import (
	"slices"
	"sort"
)

func (r *results) reportFaults(actions []planAction, entries map[string]*Entry, focus map[string]map[string]bool) []ReportFault {
	var out []ReportFault
	for _, x := range r.faults {
		if x.Action < 0 || x.Action >= len(actions) || x.K < 1 || x.K > len(x.Log) {
			continue
		}
		f := ReportFault{Entry: actions[x.Action].Entry, Kind: x.Fault, Statement: x.Log[x.K-1], At: x.K, Args: x.Args, Ctx: x.Ctx, Ran: x.Log, Err: x.Err + x.Panic}
		if e := entries[f.Entry]; e != nil {
			f.EntryPos, f.StatementPos = e.Pos, callSites(e, f.Statement, false)
		}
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
