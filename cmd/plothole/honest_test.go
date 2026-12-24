package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sh-lucas/plothole/internal/plothole"
)

func checkJSON(t *testing.T, bin, cfg string, args ...string) *plothole.Report {
	t.Helper()
	out, errOut, code := runPlothole(bin, append([]string{"check", "-c", filepath.Join("..", "..", "testdata", filepath.FromSlash(cfg)), "-format", "json"}, args...)...)
	var rep plothole.Report
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("check exit %d, invalid JSON: %v\n%s\n%s", code, err, out, errOut)
	}
	return &rep
}

func reportViolation(rep *plothole.Report, inv string) *plothole.ReportViolation {
	for i := range rep.Violations {
		if rep.Violations[i].Invariant == inv {
			return &rep.Violations[i]
		}
	}
	return nil
}

func reportCoverage(t *testing.T, rep *plothole.Report, entry string) plothole.ReportCoverage {
	t.Helper()
	for _, c := range rep.Coverage {
		if c.Entry == entry {
			return c
		}
	}
	t.Fatalf("no coverage for %s: %+v (unwired %+v)", entry, rep.Coverage, rep.Unwired)
	return plothole.ReportCoverage{}
}

// A state is copied row by row between runs. The schema's deferred, append-only and audit
// triggers already judged those rows: firing again would fail the copy or duplicate rows.
func TestPGLedgerCopiesStatesExactly(t *testing.T) {
	if testing.Short() || os.Getenv("PLOTHOLE_PG_DSN") == "" {
		t.Skip("needs PLOTHOLE_PG_DSN")
	}
	rep := checkJSON(t, buildPlothole(t), "pg_ledger/plothole-seeded.yaml")
	if len(rep.HarnessErrors)+len(rep.SeedErrors) > 0 {
		t.Fatalf("states failed to load: %+v %v", rep.HarnessErrors, rep.SeedErrors)
	}
	for _, inv := range []string{"one_audit_row_per_journal", "postings_append_only"} {
		if v := reportViolation(rep, inv); v != nil {
			t.Errorf("%s broken by copying a state: %+v", inv, v.By)
		}
	}
	// ledger cannot import package postgres: its Store comes through the provider registry.
	if c := reportCoverage(t, rep, "ledger.Service.Post"); c.ReachableOkRuns == 0 {
		t.Errorf("Service.Post never wrote: %+v", c)
	}
	// The statement runs but its WHERE never matches: nothing was exercised.
	if c := reportCoverage(t, rep, "ledger.Service.RenameArchived"); c.OkRuns == 0 || c.ReachableOkRuns != 0 {
		t.Errorf("RenameArchived must complete without counting as a write: %+v", c)
	}
	if !slices.ContainsFunc(rep.ContextNotes, func(n string) bool {
		return strings.Contains(n, "ledger.Notifier") && strings.Contains(n, "stubbed")
	}) {
		t.Errorf("the stubbed Notifier is not disclosed: %v", rep.ContextNotes)
	}
	// user_not_overdrawn reads a view: the entrypoints that matter are those writing its tables.
	if !slices.ContainsFunc(rep.Scope.Tables, func(tb plothole.ReportScopeTable) bool { return tb.Name == "posting" }) {
		t.Errorf("scope lacks the table behind the view: %+v", rep.Scope.Tables)
	}
}

// The router validates tags before the handler runs, so values it refuses are not bugs; and the
// insert trigger must not run again when a state is copied.
func TestValidateTagsAndSQLiteTriggers(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a harness")
	}
	rep := checkJSON(t, buildPlothole(t), "refunds/plothole.yaml")
	if rep.HasInfraError() {
		t.Fatalf("infra errors: %+v %v", rep.HarnessErrors, rep.SeedErrors)
	}
	for _, inv := range []string{"refund_is_positive", "refund_reason_known", "one_history_row_per_purchase"} {
		if v := reportViolation(rep, inv); v != nil {
			t.Errorf("%s: false positive %+v", inv, v.By)
		}
	}
	if c := reportCoverage(t, rep, "shop.Shop.Buy"); c.ReachableOkRuns == 0 || !strings.Contains(c.TopFailure, "refused by validate tag") {
		t.Errorf("Buy: want accepted and tag-refused runs, got %+v", c)
	}
}
