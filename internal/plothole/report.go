package plothole

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"
)

type rViol struct {
	Inv  string   `json:"inv"`
	Rows []string `json:"rows"`
	At   int      `json:"at"`
}

type rNode struct {
	ID     int    `json:"id"`
	Key    string `json:"key"`
	Seed   string `json:"seed"`
	Parent int    `json:"parent"`
	Action int    `json:"action"`
	Args   string `json:"args"`
	Depth  int    `json:"depth"`
	Reach  bool   `json:"reach"`
}

type rOut struct {
	Type   string         `json:"type"`
	Node   *rNode         `json:"node"`
	From   int            `json:"from"`
	Action int            `json:"action"`
	Args   string         `json:"args"`
	Viol   []rViol        `json:"viol"`
	Log    []string       `json:"log"`
	Before []string       `json:"before"`
	After  []string       `json:"after"`
	Err    string         `json:"err"`
	Panic  string         `json:"panic"`
	Stats  map[string]any `json:"stats"`
	B      int            `json:"b"`
	ArgsB  string         `json:"args_b"`
	K      int            `json:"k"`
}

type results struct {
	nodes     map[int]*rNode
	viols     []*rOut
	stats     map[int]map[string]any
	violCount map[string]int // inv|action
	reachViol map[string]int // inv|action, from reachable states
	reachExp  int
	races     []*rOut
	raceRuns  int
	raceSt    int
	partial   bool
	seedErrs  []string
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

// trace returns the actions that led from an initial state to node id.
func (r *results) trace(id int, actions []planAction) (seed string, steps []string) {
	for n := r.nodes[id]; n != nil; n = r.nodes[n.Parent] {
		if n.Parent < 0 || n.Action < 0 {
			return n.Seed, steps
		}
		steps = append([]string{fmt.Sprintf("%s(%s)", actions[n.Action].Entry, n.Args)}, steps...)
		if len(steps) > 50 {
			break
		}
	}
	return "?", steps
}

func report(w io.Writer, a *Analysis, invs []*Invariant, sp *SeedSpace, seeds []Seed, actions []planAction, actEntry map[int]*Entry,
	h *harness, r *results, total, runTime time.Duration) error {
	runs := 0
	for _, st := range r.stats {
		runs += num(st, "runs")
	}
	fmt.Fprintf(w, "plothole check — %d invariants, %d entrypoints, %d actions, %d pre-states, %d runs (%s total, %s running)\n",
		len(invs), len(h.entries), len(actions), len(seeds), runs, total.Round(time.Second), runTime.Round(time.Second))
	var tdesc []string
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
		tdesc = append(tdesc, fmt.Sprintf("%s[%s; %s]", ct.T.Name, strings.Join(vs, ","), n))
	}
	fmt.Fprintf(w, "scope: %s; %d legal pre-states (all invariants hold) of %d candidates, %d used (pairwise cover)\n",
		strings.Join(tdesc, " "), sp.Legal, sp.Candidates, len(seeds))
	harnessErrs := map[string]int{}
	for _, st := range r.stats {
		if m, ok := st["errs"].(map[string]any); ok {
			for msg, n := range m {
				for _, pfx := range []string{"reset:", "restore:", "snapshot:", "open:", "plothole:"} {
					if strings.HasPrefix(msg, pfx) {
						harnessErrs[msg] += int(n.(float64))
					}
				}
			}
		}
	}
	for msg, n := range harnessErrs {
		fmt.Fprintf(w, "HARNESS ERROR (%d runs): %s — those runs tested nothing\n", n, msg)
	}
	if r.partial {
		fmt.Fprintf(w, "PARTIAL: the -timeout budget ran out; the counts below cover only the runs that were done\n")
	}
	nReach := 0
	for _, n := range r.nodes {
		if n.Reach {
			nReach++
		}
	}
	fmt.Fprintf(w, "reachability: %d initial states (root rows without dependents), %d states reached, %d expanded\n\n", sp.Initial, nReach, r.reachExp)

	type key struct{ inv, entry string }
	byInvEntry := map[key][]*rOut{}
	countIE := map[key]int{}
	reachIE := map[key]int{}
	for k, n := range r.violCount {
		inv, act, _ := strings.Cut(k, "|")
		var ai int
		fmt.Sscan(act, &ai)
		countIE[key{inv, actions[ai].Entry}] += n
		reachIE[key{inv, actions[ai].Entry}] += r.reachViol[k]
	}
	focus := map[string]map[string]bool{}
	for _, ct := range sp.Tables {
		f := map[string]bool{}
		for _, c := range ct.Vars {
			f[c.Name] = true
		}
		if ct.FKCol != nil {
			f[ct.FKCol.Name] = true
		}
		focus[ct.T.Name] = f
	}
	isReach := func(o *rOut) bool { n := r.nodes[o.From]; return n != nil && n.Reach }
	for _, v := range r.viols {
		for _, vv := range v.Viol {
			k := key{vv.Inv, actions[v.Action].Entry}
			byInvEntry[k] = append(byInvEntry[k], v)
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
	// effective runs per entry: completed without error
	okRuns := map[string]int{}
	allRuns := map[string]int{}
	for ai, st := range r.stats {
		e := actions[ai].Entry
		allRuns[e] += num(st, "runs")
		bad := 0
		if errs, ok := st["errs"].(map[string]any); ok {
			for _, n := range errs {
				bad += int(n.(float64))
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
		tag := "VIOLATED (only from legal pre-states not reached from an initial state)"
		for k, n := range reachIE {
			if k.inv == inv.Name && n > 0 {
				tag = "VIOLATED (reachable)"
			}
		}
		fmt.Fprintf(w, "%s  %s — %s\n", tag, inv.Name, inv.Doc)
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
			fmt.Fprintf(w, "  by %s — %d of %d runs broke it (%d from reachable states)\n", k.entry, countIE[k], allRuns[k.entry], reachIE[k])
			exs := byInvEntry[k]
			shown := 0
			seenPre := map[string]bool{}
			for _, ex := range exs {
				if shown == 2 {
					break
				}
				pre := ""
				if n := r.nodes[ex.From]; n != nil {
					pre = n.Key
				}
				if seenPre[pre+ex.Args] {
					continue
				}
				seenPre[pre+ex.Args] = true
				shown++
				var vv rViol
				for _, x := range ex.Viol {
					if x.Inv == inv.Name {
						vv = x
					}
				}
				if isReach(ex) {
					seed, steps := r.trace(ex.From, actions)
					if len(steps) == 0 {
						fmt.Fprintf(w, "    reach: initial state %s\n", seed)
					} else {
						fmt.Fprintf(w, "    reach: initial state %s → %s\n", seed, strings.Join(steps, " → "))
					}
				} else {
					seedName := "?"
					if n := r.nodes[ex.From]; n != nil {
						seedName = n.Seed
					}
					fmt.Fprintf(w, "    reach: none found (legal pre-state %s)\n", seedName)
				}
				preS, postS := stateView(ex.Before, ex.After, focus)
				fmt.Fprintf(w, "    pre:   %s\n", preS)
				fmt.Fprintf(w, "    call:  %s(%s)\n", k.entry, ex.Args)
				var steps []string
				for i, l := range ex.Log {
					if i == vv.At {
						steps = append(steps, "⟂")
					}
					steps = append(steps, l)
				}
				if vv.At >= len(ex.Log) {
					steps = append(steps, "⟂")
				}
				fmt.Fprintf(w, "    ran:   %s   (⟂ = first commit where it fails)\n", strings.Join(steps, " → "))
				if ex.Err != "" || ex.Panic != "" {
					fmt.Fprintf(w, "    then:  %s%s\n", ex.Err, ex.Panic)
				}
				fmt.Fprintf(w, "    post:  %s   (* = changed)\n", postS)
				fmt.Fprintf(w, "    rows:  %s\n", strings.Join(vv.Rows, ", "))
				if e := entryByKey[k.entry]; e != nil {
					var ws []string
					seen := map[string]bool{}
					for i, l := range ex.Log {
						if i >= vv.At {
							break
						}
						for _, p := range writeSites(e, l) {
							if !seen[l+p] {
								seen[l+p] = true
								ws = append(ws, l+" @ "+p)
							}
						}
					}
					if len(ws) > 0 {
						fmt.Fprintf(w, "    writes before ⟂: %s\n", strings.Join(ws, "; "))
					}
				}
			}
		}
		fmt.Fprintln(w)
	}
	if r.raceRuns > 0 {
		fmt.Fprintf(w, "INTERLEAVINGS — %d runs from %d reachable states: A paused before a statement outside a transaction, B ran to the end, A resumed\n", r.raceRuns, r.raceSt)
		type rk struct{ inv, a, b string }
		groups := map[rk][]*rOut{}
		var order []rk
		for _, x := range r.races {
			for _, v := range x.Viol {
				k := rk{v.Inv, actions[x.Action].Entry, actions[x.B].Entry}
				if groups[k] == nil {
					order = append(order, k)
				}
				groups[k] = append(groups[k], x)
			}
		}
		if len(order) == 0 {
			fmt.Fprintln(w, "  no violation that the sequential orders A;B and B;A do not also produce")
		}
		sort.Slice(order, func(i, j int) bool {
			if order[i].inv != order[j].inv {
				return order[i].inv < order[j].inv
			}
			return order[i].a+order[i].b < order[j].a+order[j].b
		})
		for _, k := range order {
			x := groups[k][0]
			fmt.Fprintf(w, "  RACE  %s — A=%s ‖ B=%s (neither A;B nor B;A breaks it)\n", k.inv, k.a, k.b)
			seed, steps := r.trace(x.From, actions)
			fmt.Fprintf(w, "    reach: initial state %s", seed)
			if len(steps) > 0 {
				fmt.Fprintf(w, " → %s", strings.Join(steps, " → "))
			}
			fmt.Fprintln(w)
			if n := r.nodes[x.From]; n != nil {
				fmt.Fprintf(w, "    pre:   %s\n", n.Key)
			}
			fmt.Fprintf(w, "    A:     %s(%s), paused at yield point %d\n", k.a, x.Args, x.K)
			fmt.Fprintf(w, "    B:     %s(%s)\n", k.b, x.ArgsB)
			fmt.Fprintf(w, "    ran:   %s   (‖ = B runs here)\n", strings.Join(x.Log, " → "))
			if x.Err != "" {
				fmt.Fprintf(w, "    errs:  %s\n", x.Err)
			}
			for _, v := range x.Viol {
				if v.Inv == k.inv {
					fmt.Fprintf(w, "    rows:  %s\n", strings.Join(v.Rows, ", "))
				}
			}
		}
		fmt.Fprintln(w)
	}
	for _, inv := range preserved {
		touch := 0
		for _, e := range h.entries {
			if okRuns[e.Key] > 0 {
				touch++
			}
		}
		fmt.Fprintf(w, "HOLDS (in scope)  %s — no completed run of %d entrypoints broke it\n", inv.Name, touch)
	}
	fmt.Fprintln(w)
	// coverage
	fmt.Fprintln(w, "COVERAGE")
	var keys []string
	for k := range allRuns {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		ok, all := okRuns[k], allRuns[k]
		if all == 0 {
			continue
		}
		pct := 100 * ok / all
		line := fmt.Sprintf("  %-48s %3d%% runs completed", k, pct)
		if pct < 100 {
			// top error
			errs := map[string]int{}
			for ai, st := range r.stats {
				if actions[ai].Entry != k {
					continue
				}
				if m, ok := st["errs"].(map[string]any); ok {
					for msg, n := range m {
						errs[msg] += int(n.(float64))
					}
				}
			}
			best, bn := "", 0
			for msg, n := range errs {
				if n > bn || (n == bn && msg < best) {
					best, bn = msg, n
				}
			}
			line += fmt.Sprintf("; top failure (%d): %s", bn, best)
		}
		fmt.Fprintln(w, line)
	}
	var uk []string
	for k := range h.unwired {
		uk = append(uk, k)
	}
	sort.Strings(uk)
	for _, k := range uk {
		fmt.Fprintf(w, "  %-48s not run: %s\n", k, h.unwired[k])
	}
	for _, n := range h.ctxNotes {
		fmt.Fprintf(w, "  %s\n", n)
	}
	for _, e := range r.seedErrs {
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
	used := map[string]int{}
	var postOut []string
	for _, s := range post {
		r := parseViewRow(s)
		// match the pre row of the same table sharing most values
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
		used[r.table]++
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
