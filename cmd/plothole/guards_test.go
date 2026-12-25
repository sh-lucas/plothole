package main

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"github.com/sh-lucas/plothole/internal/plothole"
)

// testdata/dispatch has rules an invariant depends on and rules nobody would miss: paying a job
// that is not done breaks paid_after_done, while offering an assigned job breaks nothing declared.
func TestGuards(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a harness")
	}
	bin := buildPlothole(t)
	out, stderr, code := runPlothole(bin, "guards", "-c", "../../testdata/dispatch/plothole.yaml", "-format", "json", "-timeout", "60s")
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	var rep plothole.Report
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatal(err)
	}
	find := func(cond string) plothole.ReportGuard {
		for _, g := range rep.Guards {
			if g.Cond == cond {
				return g
			}
		}
		t.Errorf("no rule %q in the report", cond)
		return plothole.ReportGuard{}
	}
	if g := find(`j.Status != "done"`); g.Kind != "caught" || !slices.Contains(g.Violations, "paid_after_done") {
		t.Errorf("paying a job that is not done: %s by %v, want caught by paid_after_done", g.Kind, g.Violations)
	}
	if g := find(`j.Status != "open" && j.Status != "offered"`); g.Kind != "unwatched" || g.Pre == g.Post {
		t.Errorf("offering an assigned job: %s, want unwatched with the states before and after", g.Kind)
	}
	// next to the primary key, the owner of the row is a rule
	if g := find("worker_id = ?"); g.Kind != "unwatched" || g.Stmt != "GetOffer" {
		t.Errorf("answering somebody else's offer: %s in %s, want unwatched in GetOffer", g.Kind, g.Stmt)
	}
	for _, g := range rep.Guards {
		if g.Stmt != "" && g.Cond == "id = ?" {
			t.Errorf("%s: %q says which row, it is not a rule", g.Stmt, g.Cond)
		}
	}
}

// testdata/rules has a rule of each kind, and branches that are not rules.
func TestGuardsToldApart(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a harness")
	}
	bin := buildPlothole(t)
	out, stderr, code := runPlothole(bin, "guards", "-c", "../../testdata/rules/plothole.yaml", "-format", "json", "-timeout", "60s")
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	var rep plothole.Report
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, g := range rep.Guards {
		name := g.Stmt
		if name == "" {
			name = "go"
		}
		got[name+": "+g.Cond] = g.Kind
	}
	want := map[string]string{
		`go: st != "open"`: "unwatched", // and not caught by flag_never_set, which Flag breaks anyway
		`go: st == "done"`: "same",      // without it the same value is written again
		`go: bool == ""`:   "unwatched",
		`go: n == 0`:       "same",
		`go: !allowed(st)`: "idle",
		"Pay: CASE WHEN status = 'done' AND flag = 0 THEN 1 ELSE 0 END = 1": "unwatched",
		"Reopen: status = 'done'": "unwatched",
	}
	if !maps.Equal(got, want) {
		t.Errorf("rules:\n got %q\nwant %q", got, want)
	}
}
