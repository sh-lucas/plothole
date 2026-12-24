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

// With nothing but the invariants, plothole builds the rows and the arguments that break them.
func TestLearnsArgumentsPG(t *testing.T) {
	if testing.Short() || os.Getenv("PLOTHOLE_PG_DSN") == "" {
		t.Skip("needs PLOTHOLE_PG_DSN")
	}
	rep := checkJSON(t, buildPlothole(t), "pg_ledger/plothole.yaml")
	for inv, how := range map[string]string{
		"no_self_posting":    "same as",
		"memo_not_blank":     "Memo",
		"user_not_overdrawn": "",
	} {
		v := reportViolation(rep, inv)
		if v == nil {
			t.Errorf("%s: planted bug not found", inv)
			continue
		}
		if ex := v.By[0].Examples[0]; !strings.Contains(ex.Derived, how) {
			t.Errorf("%s: derived %q, want %q in it", inv, ex.Derived, how)
		}
	}
	for _, inv := range []string{"one_audit_row_per_journal", "postings_append_only"} {
		if v := reportViolation(rep, inv); v != nil {
			t.Errorf("%s: false positive %+v", inv, v.By)
		}
	}
}

func TestLearnsArgumentsSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a harness")
	}
	bin := buildPlothole(t)
	if rep := checkJSON(t, bin, "refunds/plothole.yaml"); reportViolation(rep, "refund_within_price") == nil {
		t.Errorf("the refund above the price was not found; arguments: %+v", rep.Arguments)
	}
	cfg := filepath.Join("..", "..", "testdata", "refunds", "plothole.yaml")
	out, errOut, code := runPlothole(bin, "args", "-c", cfg, "-format", "json")
	if code != 0 {
		t.Fatalf("args exit %d: %s", code, errOut)
	}
	var rep plothole.Report
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("args: invalid JSON: %v\n%s", err, out)
	}
	for _, a := range rep.Arguments {
		if a.Status != "accepts" || len(a.Accepted) == 0 {
			t.Errorf("%s: %s after %d tries: %v", a.Entry, a.Status, a.Tried, a.Errors)
		}
	}
	if len(rep.Arguments) == 0 {
		t.Error("args reported no entrypoint")
	}
}

// testdata/wiring has one receiver per way a dependency can be hard to build.
func TestWiring(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a harness")
	}
	rep := checkJSON(t, buildPlothole(t), "wiring/plothole.yaml")
	if rep.HasInfraError() {
		t.Fatalf("infra errors: %+v %v", rep.HarnessErrors, rep.SeedErrors)
	}
	v := reportViolation(rep, "no_thirteen")
	if v == nil {
		t.Fatal("no_thirteen not broken")
	}
	var by []string
	for _, b := range v.By {
		by = append(by, b.Entry)
	}
	slices.Sort(by)
	// Ported works only over the store main uses; Notifier only if both v1.Client stubs and the
	// random source are right; Sticky only if its error field stays nil; Left and Right need each other.
	want := []string{"svc.Left.Left", "svc.Notifier.Add", "svc.Ported.Add", "svc.Right.Right", "svc.Sticky.Add"}
	if !slices.Equal(by, want) {
		t.Errorf("broken by %v, want %v", by, want)
	}
	if reportViolation(rep, "log_not_negative") != nil {
		t.Error("log_not_negative: triggers ran in an order production never sees")
	}
	var log plothole.ReportHold
	for _, h := range rep.Holds {
		if h.Invariant == "log_not_negative" {
			log = h
		}
	}
	if log.WriterEntries != 8 {
		t.Errorf("log is written by a trigger of item: want its 8 writers, got %+v", log)
	}
	if len(log.StandIns) != 1 || !strings.Contains(log.StandIns[0], "svc.Limits") {
		t.Errorf("stand-ins = %q, want only the one that answers with data", log.StandIns)
	}
	unwired := map[string]string{}
	for _, u := range rep.Unwired {
		unwired[u.Entry] = u.Reason
	}
	if !strings.Contains(unwired["svc.Closer.Clamp"], "svc.Ledger") {
		t.Errorf("Closer holds a database-backed dependency nobody can build: %q", unwired["svc.Closer.Clamp"])
	}
	if unwired["svc.Batch.Finish"] == "" {
		t.Errorf("Batch needs a transaction: %+v", rep.Unwired)
	}
}
