package main

import (
	"slices"
	"strings"
	"testing"
)

// testdata/faults has one method per way of handling a statement that fails, and three that handle
// it well: Good undoes everything, voiding again after a failed answer changes nothing, and Issue
// starts over with another random code. The database is in WAL mode, and no invariant reads
// receipt.
func TestStatementFailures(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a harness")
	}
	bin := buildPlothole(t)
	rep := checkJSON(t, bin, "faults/plothole.yaml")
	if rep.HasInfraError() {
		t.Fatalf("infra errors: %+v", rep.HarnessErrors)
	}
	var got []string
	for _, f := range rep.Faults {
		got = append(got, strings.TrimPrefix(f.Entry, "shop.Shop.")+" "+f.Kind+" "+f.Statement+" "+strings.Join(f.Violations, ","))
	}
	slices.Sort(got)
	want := []string{
		"Forgets invariant InsertEntry balance_matches_entries",
		"Late partial InsertReceipt ",
		"Quiet swallowed InsertReceipt ",
		"Send other SetTicket ",
		"Touch swallowed InsertReceipt ",
		"Twice saved GetBalance ",
	}
	if !slices.Equal(got, want) {
		t.Errorf("failures:\n got %q\nwant %q", got, want)
	}
	for _, f := range rep.Faults {
		if f.Kind == "swallowed" && !strings.Contains(strings.Join(f.Missing, " "), "receipt(") {
			t.Errorf("%s lost a write to receipt, and the finding only says %q", f.Entry, f.Missing)
		}
	}
	for _, h := range rep.Holds {
		if weak := h.Invariant == "balance_matches_entries"; weak != (h.Strength == "weak") {
			t.Errorf("%s is %s: only the one a failure breaks is weak", h.Invariant, h.Strength)
		}
	}
	if _, _, code := runPlothole(bin, "check", "-c", "../../testdata/faults/plothole.yaml"); code == 0 {
		t.Error("an invariant broken by a failure must fail the check")
	}
}
