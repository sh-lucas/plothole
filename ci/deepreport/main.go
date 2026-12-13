// Command deepreport turns the JSON reports of the deep CI run into a Markdown summary and
// fails when a target's findings differ from ci/deep/expect.json.
//
//	go run ./ci/deepreport -expect ci/deep/expect.json -reports reports >> "$GITHUB_STEP_SUMMARY"
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/sh-lucas/plothole/internal/plothole"
)

type expectation struct {
	Reachable []string `json:"reachable"`
	LegalOnly []string `json:"legal_only"`
	Races     []string `json:"races"`
	Holds     []string `json:"holds"`
	// WeakHolds are the holds expected to be weak (see plothole.ReportHold.Strength); every other
	// hold must be strong, so a search that loses coverage fails the run.
	WeakHolds []string `json:"weak_holds"`
}

func main() {
	expectPath := flag.String("expect", "ci/deep/expect.json", "expected findings per target")
	reportsDir := flag.String("reports", "reports", "directory holding <target>.json reports")
	flag.Parse()

	raw, err := os.ReadFile(*expectPath)
	if err != nil {
		fatal(err)
	}
	var expect map[string]expectation
	if err := json.Unmarshal(raw, &expect); err != nil {
		fatal(fmt.Errorf("%s: %w", *expectPath, err))
	}
	targets := make([]string, 0, len(expect))
	for t := range expect {
		targets = append(targets, t)
	}
	sort.Strings(targets)

	failed := false
	fmt.Println("# plothole deep run")
	for _, t := range targets {
		rep, err := load(filepath.Join(*reportsDir, t+".json"))
		if err != nil {
			fmt.Printf("\n## %s\n\n**error:** %v\n", t, err)
			failed = true
			continue
		}
		if !summarize(os.Stdout, t, rep, expect[t]) {
			failed = true
		}
	}
	if failed {
		os.Exit(1)
	}
}

func load(path string) (*plothole.Report, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var rep plothole.Report
	if err := json.Unmarshal(raw, &rep); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &rep, nil
}

// summarize writes one target's section and reports whether it matched the expectation.
func summarize(w io.Writer, target string, rep *plothole.Report, exp expectation) bool {
	s := rep.Summary
	fmt.Fprintf(w, "\n## %s\n\n", target)
	fmt.Fprintf(w, "%d invariants · %d entrypoints · %d actions · %d runs · %d states reached, %d expanded · %s",
		s.Invariants, s.Entrypoints, s.Actions, s.Runs, rep.Reachability.Reached, rep.Reachability.Expanded,
		(time.Duration(s.TotalMS) * time.Millisecond).Round(time.Second))
	if rep.Partial {
		fmt.Fprint(w, " · **PARTIAL** (budget spent)")
	}
	if q := rep.Reachability.Queued; q > 0 {
		fmt.Fprintf(w, " · reach budget exhausted (%d states unexpanded)", q)
	}
	fmt.Fprint(w, "\n\n| finding | invariant | shortest trace | by |\n|---|---|---|---|\n")

	var got expectation
	type detail struct{ title, trace string }
	var details []detail
	for _, v := range rep.Violations {
		kind := "VIOLATED (legal pre-state only)"
		if v.Reachable {
			kind = "VIOLATED (reachable)"
			got.Reachable = append(got.Reachable, v.Invariant)
		} else {
			got.LegalOnly = append(got.LegalOnly, v.Invariant)
		}
		var by []string
		var best []string
		bestCall, found := "", false
		for _, b := range v.By {
			by = append(by, b.Entry)
			for _, ex := range b.Examples {
				if ex.Reachable == v.Reachable && (!found || len(ex.Trace) < len(best)) {
					best, bestCall, found = ex.Trace, plothole.FormatCall(ex.Call, ex.Args, ex.Ctx), true
				}
			}
		}
		depth := "—"
		if found && v.Reachable {
			depth = fmt.Sprintf("%d steps", len(best)+1)
			details = append(details, detail{v.Invariant, strings.Join(append(slices.Clone(best), bestCall), " → ")})
		}
		fmt.Fprintf(w, "| %s | `%s` | %s | %s |\n", kind, v.Invariant, depth, strings.Join(by, ", "))
	}
	raceSeen := map[string]bool{}
	for _, r := range rep.Races {
		if !raceSeen[r.Invariant] {
			raceSeen[r.Invariant] = true
			got.Races = append(got.Races, r.Invariant)
		}
		fmt.Fprintf(w, "| RACE | `%s` | %d steps to pre-state | %s ‖ %s |\n", r.Invariant, len(r.Trace), r.EntryA, r.EntryB)
	}
	for _, id := range rep.Idempotency {
		fmt.Fprintf(w, "| NON-IDEMPOTENT | — | %d steps to pre-state | %s |\n", len(id.Trace), id.Entry)
	}
	for _, h := range rep.Holds {
		got.Holds = append(got.Holds, h.Invariant)
		kind := "HOLDS"
		if h.Strength == "weak" {
			kind = "HOLDS (weak)"
			got.WeakHolds = append(got.WeakHolds, h.Invariant)
		}
		fmt.Fprintf(w, "| %s | `%s` | — | %d of %d writers completed from reachable states |\n", kind, h.Invariant, h.ReachableEntries, h.WriterEntries)
	}
	for _, d := range details {
		fmt.Fprintf(w, "\n<details><summary><code>%s</code></summary>\n\n```text\n%s\n```\n</details>\n", d.title, d.trace)
	}

	var diffs []string
	diffs = append(diffs, diff("reachable", exp.Reachable, got.Reachable)...)
	diffs = append(diffs, diff("legal_only", exp.LegalOnly, got.LegalOnly)...)
	diffs = append(diffs, diff("races", exp.Races, got.Races)...)
	diffs = append(diffs, diff("holds", exp.Holds, got.Holds)...)
	diffs = append(diffs, diff("weak_holds", exp.WeakHolds, got.WeakHolds)...)
	if len(rep.HarnessErrors) > 0 || len(rep.SeedErrors) > 0 {
		diffs = append(diffs, fmt.Sprintf("%d harness errors, %d seed errors", len(rep.HarnessErrors), len(rep.SeedErrors)))
	}
	if len(diffs) == 0 {
		fmt.Fprint(w, "\n✅ matches `ci/deep/expect.json`\n")
		return true
	}
	fmt.Fprint(w, "\n❌ differs from `ci/deep/expect.json`:\n")
	for _, d := range diffs {
		fmt.Fprintf(w, "- %s\n", d)
	}
	return false
}

// diff lists names missing from got and names got has beyond want.
func diff(kind string, want, got []string) []string {
	var out []string
	for _, n := range want {
		if !slices.Contains(got, n) {
			out = append(out, fmt.Sprintf("%s: expected `%s`, not found", kind, n))
		}
	}
	for _, n := range got {
		if !slices.Contains(want, n) {
			out = append(out, fmt.Sprintf("%s: unexpected `%s`", kind, n))
		}
	}
	return out
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "deepreport:", err)
	os.Exit(2)
}
