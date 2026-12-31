package plothole

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// Everything needed to repeat a finding by hand is in the text report, in the Markdown one and in
// the JSON.
func TestFindingsCanBeRepeated(t *testing.T) {
	set := &Query{Name: "SetJob", DML: []*DML{{Kind: "UPDATE", Table: "job"}}}
	get := &Query{Name: "GetJob"}
	raw := &Query{Name: "raw:svc/svc.go:19", Cmd: "raw", SQL: "UPDATE job\n\tSET note = ''", DML: []*DML{{Kind: "UPDATE", Table: "job"}}}
	e := &Entry{Key: "svc.Do", Pos: "svc/svc.go:10", Writes: map[string]*Query{"SetJob": set},
		Sites: []Site{{Query: get, Pos: "svc/svc.go:12"}, {Query: set, Pos: "svc/svc.go:14"}, {Query: set, Pos: "svc/svc.go:16"}, {Query: raw, Pos: "svc/svc.go:19"}}}
	other := &Entry{Key: "svc.Undo", Pos: "svc/svc.go:30"}
	open, done := []string{"job(status=open×1)"}, []string{"job(status=done×1)"}
	viol := func(name string) []rViol { return []rViol{{Inv: name, Rows: []string{"row-of-" + name}, At: 2}} }
	log := []string{"GetJob", "SetJob", "GetJob"}
	fault := func(kind string, from, k int, ran ...string) *rOut {
		return &rOut{Fault: kind, From: from, K: k, Log: ran, Args: "7", Err: "err-" + kind, Before: open, After: done, Lacks: []string{"lacks-" + kind}, Stays: []string{"stays-" + kind}}
	}
	broken := fault("invariant", 0, 1, "GetJob")
	broken.Viol = viol("fault_rule")
	res := &results{
		nodes: map[int]*rNode{0: {Parent: -1, Reach: true, Seed: "i0"}, 1: {Parent: -1, Reach: true, Seed: "filled: job"},
			2: {Parent: -1, Seed: "s4"}, 3: {Parent: -1, Reach: true, Seed: "file:base"}, 4: {Parent: -1, Reach: true, Seed: "hook:svc"}},
		stats: map[int]map[string]any{0: {"runs": 5.0}},
		viols: []*rOut{{From: 0, Args: "1", Log: log, Before: open, After: done, Err: "err-viol", Viol: viol("reach_rule")},
			{From: 2, Args: "2", Log: log, Before: open, After: done, Viol: viol("legal_rule")}},
		violCount: map[invAction]int{{"reach_rule", 0}: 1, {"legal_rule", 0}: 1},
		reachViol: map[invAction]int{{"reach_rule", 0}: 1},
		races: []*rOut{{From: 1, B: 1, K: 2, Paused: "SetJob", Args: "3", ArgsB: "4", Log: []string{"GetJob", "‖", "SetJob", "‖", "SetJob"},
			Err: "err-race", Before: open, After: done, Viol: viol("race_rule")}},
		raceRuns: 1,
		faults: []*rOut{broken, fault("partial", 3, 2, "GetJob", "SetJob"), fault("swallowed", 0, 1, "UPDATE job SET note = ''"),
			fault("saved", 0, 1, "COMMIT"), fault("other", 0, 1, "GetJob")},
		idems:  []*rOut{{From: 4, Args: "5", Log: []string{"SetJob"}, Before: open, After: done, Err: "err-idem", Changed: true}},
		leaves: []*rOut{{Cover: "job_leaves", Fault: "stuck", K: 3, B: 1, From: 0, Rows: []string{"row-stuck"}, Before: open, Log: []string{"     2 svc.Undo: refused"}}},
	}
	var invs []*Invariant
	for _, n := range []string{"reach_rule", "legal_rule", "race_rule", "fault_rule"} {
		invs = append(invs, &Invariant{Name: n, Doc: "doc of " + n, Refs: &SQLRefs{Tables: []string{"job"}}})
	}
	var many []string
	for i := range 14 {
		many = append(many, fmt.Sprintf("INSERT INTO job VALUES (%d)", i))
	}
	seeds := []Seed{{Name: "i0", Stmts: []string{"INSERT INTO job VALUES ('i0')"}}, {Name: "i1", Stmts: []string{"never cited"}}, {Name: "s4", Stmts: many},
		{Name: "filled: job", Stmts: []string{"INSERT INTO job VALUES ('filled')"}}, {Name: "file:base", File: "/mod/seeds/base.sql", Stmts: []string{"INSERT 1", "INSERT 2"}}}
	h := &harness{entries: []*Entry{e, other}, seedHooks: []string{"svc"}, seedHookPos: map[string]string{"svc": "../hooks/svc/h.go:9"}}
	actions := []planAction{{Entry: "svc.Do"}, {Entry: "svc.Undo"}}
	rep := buildReport(invs, &SeedSpace{Root: "job", Tables: []*coneTable{{T: &Table{Name: "job"}, Vars: []*Column{{Name: "status"}}}}}, seeds, actions, h, res, time.Second, time.Second, PolicyCfg{})
	rep.addLeaves([]*Leave{{Name: "job_leaves", By: []string{"Undo"}}}, res, actions, h.entries, nil, PolicyCfg{})
	rep.addInitialStates(seeds, h, "/mod")

	var text, md bytes.Buffer
	if err := FormatText(&text, rep); err != nil {
		t.Fatal(err)
	}
	if err := MarkdownFindings(&md, rep); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"doc of reach_rule",
		"call:  svc.Do(1) @ svc/svc.go:10\n",
		"ran:   GetJob → SetJob → ⟂ → GetJob   (⟂ = first commit where it fails)\n",
		"then:  err-viol\n",
		"post:  job(*status=done×1)   (* = changed)\n",
		"rows:  row-of-reach_rule\n",
		"writes before ⟂: SetJob @ svc/svc.go:14; SetJob @ svc/svc.go:16\n",
		"reach: none found (legal pre-state s4)\n",
		// race
		"reach: initial state filled: job\n",
		"A:     svc.Do(3) @ svc/svc.go:10, paused before SetJob\n",
		"B:     svc.Undo(4) @ svc/svc.go:30\n",
		"errs:  err-race\n",
		"rows:  row-of-race_rule\n",
		// faults
		"fault_rule — by svc.Do when GetJob fails",
		"ran:   GetJob → SetJob ✗   (✗ = made to fail)\n",
		"fails: statement 1, GetJob @ svc/svc.go:12\n",
		"fails: statement 2, SetJob @ svc/svc.go:14 or svc/svc.go:16\n",
		"fails: statement 1, UPDATE job SET note = '' @ svc/svc.go:19\n",
		"fails: statement 1, COMMIT\n",
		"said:  err-invariant\n", "said:  err-partial\n", "said:  err-swallowed\n", "said:  err-saved\n", "said:  err-other\n",
		"stays: stays-invariant\n", "stays: stays-partial\n", "stays: stays-swallowed\n", "stays: stays-saved\n", "stays: stays-other\n",
		"lacks: lacks-invariant\n", "lacks: lacks-partial\n", "lacks: lacks-swallowed\n", "lacks: lacks-saved\n", "lacks: lacks-other\n",
		// repeated call
		"svc.Do — state changed on repeat call",
		"call:  svc.Do(5) @ svc/svc.go:10  (repeated with same arguments)\n",
		"then:  err-idem\n",
		// promise
		"Undo made such rows leave in other states, but not in 1 of them",
		"row:   row-stuck\n", "tried: svc.Undo @ svc/svc.go:30\n", "said:  svc.Undo: refused\n",
		// where they start
		"i0:\n", "  INSERT INTO job VALUES ('i0')\n",
		"filled: job:\n", "  INSERT INTO job VALUES ('filled')\n",
		"  INSERT INTO job VALUES (11)\n", "  … and 2 more statements (-format json has all)\n",
		"file:base: 2 statements in seeds/base.sql\n",
		"hook:svc: PlotholeSeed @ ../hooks/svc/h.go:9\n",
	} {
		for name, out := range map[string]string{"text": text.String(), "markdown": md.String()} {
			if !strings.Contains(out, want) {
				t.Errorf("the %s report lacks %q", name, want)
			}
		}
	}
	for name, out := range map[string]string{"text": text.String(), "markdown": md.String()} {
		if strings.Contains(out, "VALUES (12)") || strings.Contains(out, "never cited") || strings.Count(out, "VALUES ('i0')") != 1 {
			t.Errorf("the %s report shows too much of the initial states", name)
		}
	}
	if t.Failed() {
		t.Logf("%s\n%s", text.String(), md.String())
	}

	var js bytes.Buffer
	var back Report
	if err := FormatJSON(&js, rep); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(js.Bytes(), &back); err != nil {
		t.Fatal(err)
	}
	if r := back.Races[0]; r.EntryAPos != "svc/svc.go:10" || r.EntryBPos != "svc/svc.go:30" || r.Paused != "SetJob" || r.YieldPoint != 2 || !strings.Contains(r.Post, "done") {
		t.Errorf("race in JSON: %+v", r)
	}
	if back.Violations[0].By[0].EntryPos != "svc/svc.go:10" || back.Faults[0].EntryPos != "svc/svc.go:10" || back.Idempotency[0].EntryPos != "svc/svc.go:10" || back.Leaves[0].Tried[0].Pos != "svc/svc.go:30" {
		t.Error("an entrypoint has no position in JSON")
	}
	if i := slices.IndexFunc(back.InitialStates, func(s ReportInitialState) bool { return s.Name == "s4" }); i < 0 || len(back.InitialStates[i].Stmts) != 14 {
		t.Errorf("initial states in JSON: %+v", back.InitialStates)
	}
}

// Two entrypoints that break the same rule are two bugs: the Markdown report explains each.
func TestMarkdownExplainsEveryEntrypoint(t *testing.T) {
	by := func(entry string) ReportViolationBy {
		return ReportViolationBy{Entry: entry, Examples: []ReportExample{{Reachable: true, Seed: "i0", Call: entry, Trace: []string{"long()"}}, {Reachable: true, Seed: "i0", Call: entry}}}
	}
	var md bytes.Buffer
	if err := MarkdownFindings(&md, &Report{Violations: []ReportViolation{{Invariant: "r", Reachable: true, By: []ReportViolationBy{by("svc.A"), by("svc.B")}}}}); err != nil {
		t.Fatal(err)
	}
	if out := md.String(); !strings.Contains(out, "call:  svc.A()") || !strings.Contains(out, "call:  svc.B()") || strings.Contains(out, "long()") || strings.Count(out, "<details>") != 1 {
		t.Errorf("got:\n%s", out)
	}
}
