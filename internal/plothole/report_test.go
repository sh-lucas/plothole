package plothole

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A rule that no single call breaks, and that a failure, a repeated call or a race does, is not one
// the check can vouch for.
func TestHoldsBrokenAnotherWayIsWeak(t *testing.T) {
	invs := []*Invariant{}
	for _, name := range []string{"fault", "idem", "race", "fine"} {
		invs = append(invs, &Invariant{Name: name, Refs: &SQLRefs{Tables: []string{"t"}}})
	}
	e := &Entry{Key: "p.S.Do", Writes: map[string]*Query{"q": {DML: []*DML{{Kind: "UPDATE", Table: "t"}}}}}
	viol := func(name string) []rViol { return []rViol{{Inv: name, Rows: []string{"1"}, At: 1}} }
	res := &results{
		nodes:    map[int]*rNode{0: {Parent: -1, Reach: true, Seed: "s"}},
		stats:    map[int]map[string]any{0: {"runs": 1.0, "reach_runs": 1.0, "reach_ok": 1.0, "ok_wrote": 1.0}},
		faults:   []*rOut{{Fault: "invariant", K: 1, Log: []string{"q"}, Viol: viol("fault")}},
		idems:    []*rOut{{Viol: viol("idem")}},
		races:    []*rOut{{Viol: viol("race")}},
		raceRuns: 1,
	}
	rep := buildReport(invs, &SeedSpace{Root: "t"}, nil, []planAction{{Entry: e.Key}}, &harness{entries: []*Entry{e}}, res, time.Second, time.Second, PolicyCfg{})
	for name, reason := range map[string]string{"fault": "statement fails", "idem": "repeated", "race": "race", "fine": ""} {
		h := findHold(t, rep.Holds, name)
		if weak := h.Strength == "weak"; weak != (reason != "") || !strings.Contains(strings.Join(h.Reasons, "; "), reason) {
			t.Errorf("%s is %s because %q", name, h.Strength, h.Reasons)
		}
	}
}

// ParseSpec refuses such a name today; the report must not depend on that.
func TestResultsWithSeparatorInRuleName(t *testing.T) {
	p := filepath.Join(t.TempDir(), "results.jsonl")
	done := `{"type":"done","stats":{"viol_count":{"a|b|0":2},"reach_viol_count":{"a|b|0":1}}}`
	if err := os.WriteFile(p, []byte(done), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := loadResults(p)
	if err != nil {
		t.Fatal(err)
	}
	invs := []*Invariant{{Name: "a|b", Refs: &SQLRefs{Tables: []string{"t"}}}}
	rep := buildReport(invs, &SeedSpace{Root: "t"}, nil, []planAction{{Entry: "p.S.Do"}}, &harness{}, res, time.Second, time.Second, PolicyCfg{})
	if len(rep.Holds) != 0 || len(rep.Violations) != 1 || !rep.Violations[0].Reachable {
		t.Errorf("holds %+v, violations %+v", rep.Holds, rep.Violations)
	}
}

func TestLeavesWithAFailedQueryIsNotAVerdict(t *testing.T) {
	for kind, checked := range map[string]bool{"leaves": false, "unseen": false, "cut": false, "error": false, "stuck": true} {
		rep := &Report{}
		out := &rOut{Cover: "open_job", Fault: kind, K: 3, Err: "no such column: x"}
		if kind == "stuck" {
			out.Rows = []string{"1"}
		}
		rep.addLeaves(nil, &results{leaves: []*rOut{out}, nodes: map[int]*rNode{0: {Parent: -1, Reach: true}}}, nil, nil, nil, PolicyCfg{})
		var text, md bytes.Buffer
		if err := FormatText(&text, rep); err != nil {
			t.Fatal(err)
		}
		if err := MarkdownFindings(&md, rep); err != nil {
			t.Fatal(err)
		}
		for name, s := range map[string]string{"text": text.String(), "markdown": md.String()} {
			if strings.Contains(s, "LEAVES") || strings.Contains(s, "NOT CHECKED") == checked {
				t.Errorf("%s, %s report:\n%s", kind, name, s)
			}
		}
		if !rep.HasInfraError() {
			t.Errorf("%s: the run would exit 0", kind)
		}
	}
}
