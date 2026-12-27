package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/sh-lucas/plothole/internal/plothole"
)

// testdata/dispatch keeps two of the promises in leaves.sql and breaks two: an offer cannot be
// accepted once the job moved on without it, and nothing follows a payment.
func TestLeaves(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a harness")
	}
	bin := buildPlothole(t)
	rep := checkJSON(t, bin, "dispatch/leaves.yaml")
	if rep.HasInfraError() {
		t.Fatalf("infra errors: %+v", rep.HarnessErrors)
	}
	got := map[string]plothole.ReportLeave{}
	for _, l := range rep.Leaves {
		got[l.Name] = l
	}
	for name, want := range map[string]string{
		"pending_offer_can_be_declined": "leaves",
		"pending_offer_can_be_accepted": "stuck",
		"started_job_moves_on":          "leaves",
		"paid_job_moves_on":             "never",
	} {
		if got[name].Kind != want {
			t.Errorf("%s: %q, want %q (%+v)", name, got[name].Kind, want, got[name])
		}
	}
	l := got["pending_offer_can_be_accepted"]
	if l.Stuck == 0 || l.Stuck >= l.States || len(l.Rows) == 0 || len(l.Trace) == 0 {
		t.Errorf("the finding lacks the stuck row or how to get there: %+v", l)
	}
	if !slices.ContainsFunc(l.Answers, func(a string) bool { return strings.Contains(a, "invalid state") }) {
		t.Errorf("the finding does not say what the code answered: %q", l.Answers)
	}
	if !strings.Contains(l.Doc, "Not true") {
		t.Errorf("doc %q", l.Doc)
	}
	// failing on it is a choice
	if _, _, code := runPlothole(bin, "check", "-c", "../../testdata/dispatch/leaves.yaml"); code != 0 {
		t.Errorf("exit %d without fail_on: stuck", code)
	}
}
