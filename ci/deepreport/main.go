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
	fmt.Fprintf(w, "\n## %s\n\n", target)
	if err := plothole.MarkdownFindings(w, rep); err != nil {
		fatal(err)
	}
	var got expectation
	for _, v := range rep.Violations {
		if v.Reachable {
			got.Reachable = append(got.Reachable, v.Invariant)
		} else {
			got.LegalOnly = append(got.LegalOnly, v.Invariant)
		}
	}
	for _, r := range rep.Races {
		if !slices.Contains(got.Races, r.Invariant) {
			got.Races = append(got.Races, r.Invariant)
		}
	}
	for _, h := range rep.Holds {
		got.Holds = append(got.Holds, h.Invariant)
		if h.Strength == "weak" {
			got.WeakHolds = append(got.WeakHolds, h.Invariant)
		}
	}

	var diffs []string
	diffs = append(diffs, diff("reachable", exp.Reachable, got.Reachable)...)
	diffs = append(diffs, diff("legal_only", exp.LegalOnly, got.LegalOnly)...)
	diffs = append(diffs, diff("races", exp.Races, got.Races)...)
	diffs = append(diffs, diff("holds", exp.Holds, got.Holds)...)
	diffs = append(diffs, diff("weak_holds", exp.WeakHolds, got.WeakHolds)...)
	if rep.HasInfraError() {
		diffs = append(diffs, fmt.Sprintf("%d harness errors, %d seed errors, %d invariants not checked", len(rep.HarnessErrors), len(rep.SeedErrors), len(rep.Unjudged)))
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
