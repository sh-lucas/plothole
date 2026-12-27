package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sh-lucas/plothole/internal/plothole"
)

func buildPlothole(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "plothole")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return bin
}

func runPlothole(bin string, args ...string) (stdout, stderr string, exitCode int) {
	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(), "GOFLAGS=-mod=mod")
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			exitCode = ee.ExitCode()
		} else {
			exitCode = -1
		}
	}
	return outBuf.String(), errBuf.String(), exitCode
}

// assertEntryCompleted verifies that every listed entrypoint appears in the COVERAGE
// section and completed at least one run (not 0% or missing), preventing vacuous
// negative assertions from passing when an entrypoint never actually succeeded.
// assertEntryReached checks that each entry completed at least once from a reachable state
// (COVERAGE "(N from reachable states)" with N > 0), not only from synthetic pre-states.
func assertEntryReached(t *testing.T, rep string, entries ...string) {
	t.Helper()
	covIdx := strings.Index(rep, "\nCOVERAGE\n")
	if covIdx < 0 {
		t.Fatalf("report missing COVERAGE section:\n%s", rep)
	}
	for _, entry := range entries {
		found := false
		for _, line := range strings.Split(rep[covIdx:], "\n") {
			f := strings.Fields(line)
			if len(f) < 6 || f[0] != entry {
				continue
			}
			found = true
			var n int
			i := strings.Index(line, "(")
			if i >= 0 {
				fmt.Sscanf(line[i:], "(%d from reachable states)", &n)
			}
			if n == 0 {
				t.Errorf("entry %q never completed from a reachable state: %s", entry, line)
			}
		}
		if !found {
			t.Errorf("COVERAGE missing entry %q", entry)
		}
	}
}

func assertEntryCompleted(t *testing.T, rep string, entries ...string) {
	t.Helper()
	covIdx := strings.Index(rep, "\nCOVERAGE\n")
	if covIdx < 0 {
		t.Fatalf("report missing COVERAGE section:\n%s", rep)
	}
	cov := rep[covIdx:]
	for _, entry := range entries {
		var foundLine string
		for _, line := range strings.Split(cov, "\n") {
			f := strings.Fields(line)
			if len(f) >= 4 && f[0] == entry && f[2] == "runs" && strings.HasPrefix(f[3], "completed") {
				foundLine = line
				break
			}
		}
		if foundLine == "" {
			t.Errorf("COVERAGE missing entry %q", entry)
			continue
		}
		f := strings.Fields(foundLine)
		if f[1] == "0%" {
			t.Errorf("COVERAGE entry %q had 0%% completed runs: %s", entry, foundLine)
		}
	}
}

// TestToy runs check on testdata/toy, a small Go + sqlc module with four planted bugs:
// Refund (one step), Close after PlaceHold → Freeze (reachable only through a sequence),
// Withdraw reading the balance outside its transaction (only under interleaving), and
// Reopen breaking a transition invariant (closed is final).
func TestToy(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a harness")
	}
	bin := buildPlothole(t)
	toyCfg := filepath.Join("..", "..", "testdata", "toy", "plothole.yaml")
	rep, errOut, code := runPlothole(bin, "check", "-c", toyCfg, "-workers", "4")
	if code != 1 {
		t.Fatalf("check exit = %d, want 1 (violations expected)\nstdout:\n%s\nstderr:\n%s", code, rep, errOut)
	}
	for _, want := range []string{
		"VIOLATED (reachable)  balance_matches_ledger",
		"  by bank.Service.Refund",
		"VIOLATED (reachable)  closed_without_active_hold",
		"bank.Service.PlaceHold(1) → bank.Service.Freeze(1)",
		"  by bank.Service.Close",
		"RACE  balance_matches_ledger — A=bank.Service.Withdraw ‖ B=bank.Service.Withdraw",
		"HOLDS (in scope)  balance_not_negative",
		"VIOLATED (reachable)  closed_is_final",
		"  by bank.Service.Reopen",
		"A paused before a statement outside a transaction", // SQLite: no intra-tx yield points
	} {
		if !strings.Contains(rep, want) {
			t.Errorf("report lacks %q", want)
		}
	}
	for _, bad := range []string{
		"RACE  closed_without_active_hold", // sequential bug: must not be reported as a race
		"by bank.Service.Withdraw —",       // Withdraw is correct sequentially
		"by bank.Service.Deposit —",
		"RACE  closed_is_final",
	} {
		if strings.Contains(rep, bad) {
			t.Errorf("report has %q", bad)
		}
	}
	if t.Failed() {
		t.Log(rep)
	}

	// Checking only a holding invariant must exit 0 and emit valid JSON when -format json is passed.
	jsonOut, errOut, code := runPlothole(bin, "check", "-c", toyCfg, "-only", "balance_not_negative", "-format", "json", "-workers", "4")
	if code != 0 {
		t.Fatalf("holding check exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, jsonOut, errOut)
	}
	var parsed plothole.Report
	if err := json.Unmarshal([]byte(jsonOut), &parsed); err != nil {
		t.Fatalf("invalid JSON stdout: %v\n%s", err, jsonOut)
	}
	if parsed.Failed || len(parsed.Violations) != 0 || len(parsed.Holds) != 1 || parsed.Holds[0].Invariant != "balance_not_negative" {
		t.Fatalf("unexpected JSON report for holding invariant: %+v", parsed)
	}
}

// TestOrdersExample runs check on testdata/orders, the exact README example:
// an order can only reach 'shipped' with a confirmed payment, broken via Pay → Refund → Ship.
func TestOrdersExample(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a harness")
	}
	bin := buildPlothole(t)
	ordersCfg := filepath.Join("..", "..", "testdata", "orders", "plothole.yaml")
	rep, errOut, code := runPlothole(bin, "check", "-c", ordersCfg, "-workers", "4")
	if code != 1 {
		t.Fatalf("check exit = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, rep, errOut)
	}
	for _, want := range []string{
		"VIOLATED (reachable)  shipped_requires_confirmed_payment",
		"  by orders.Service.Ship",
		"orders.Service.Pay(1) → orders.Service.Refund(1)",
		"call:  orders.Service.Ship(1)",
		"writes before ⟂: SetOrderStatus @ orders/orders.go:",
	} {
		if !strings.Contains(rep, want) {
			t.Errorf("report lacks %q", want)
		}
	}
	for _, bad := range []string{
		"RACE  shipped_requires_confirmed_payment",
		"by orders.Service.Pay —",
		"by orders.Service.Refund —",
		"by orders.Service.Cancel —",
		"by orders.Service.Create —",
	} {
		if strings.Contains(rep, bad) {
			t.Errorf("report has %q", bad)
		}
	}
	if t.Failed() {
		t.Log(rep)
	}
}

// TestUUIDItems runs check on testdata/uuid_items, exercising UUID PKs, composite PK child tables,
// seeds.column_values, state.numeric_buckets, TextUnmarshaler decoding, and //go:build plothole
// wiring hooks (PlotholeNewService + PlotholeContext).
func TestUUIDItems(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a harness")
	}
	bin := buildPlothole(t)
	cfg := filepath.Join("..", "..", "testdata", "uuid_items", "plothole.yaml")
	rep, errOut, code := runPlothole(bin, "check", "-c", cfg, "-workers", "4")
	if code != 1 {
		t.Fatalf("check exit = %d, want 1 (archived_without_active_tag violation expected)\nstdout:\n%s\nstderr:\n%s", code, rep, errOut)
	}
	for _, want := range []string{
		"VIOLATED (reachable)  archived_without_active_tag",
		"  by items.Service.Archive",
		"-4000-8000-000000000001",
		"HOLDS (in scope)  stock_non_negative",
	} {
		if !strings.Contains(rep, want) {
			t.Errorf("report lacks %q", want)
		}
	}
	for _, bad := range []string{
		"by items.Service.Publish —",
		"by items.Service.AddStock —",
		"by items.Service.AttachTag —",
		"seed errors:",
		"harness errors:",
	} {
		if strings.Contains(rep, bad) {
			t.Errorf("report has %q", bad)
		}
	}
	if t.Failed() {
		t.Log(rep)
	}
}

// TestPGBank runs check on testdata/pg_bank against a real PostgreSQL instance (PLOTHOLE_PG_DSN).
// It verifies Postgres schema introspection (UUID, ENUM, BOOLEAN, BIGSERIAL), deterministic UUIDs,
// sequential reachable bug (Refund), transition bug via pre.account (Reopen), intra-tx race bug
// (WithdrawUnsafe ‖ WithdrawUnsafe), and lock-serialized WithdrawSafe via pg_blocking_pids.
func TestPGBank(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a harness")
	}
	if os.Getenv("PLOTHOLE_PG_DSN") == "" {
		t.Skip("PLOTHOLE_PG_DSN not set")
	}
	bin := buildPlothole(t)
	pgCfg := filepath.Join("..", "..", "testdata", "pg_bank", "plothole.yaml")
	rep, errOut, code := runPlothole(bin, "check", "-c", pgCfg)
	if code != 1 {
		t.Fatalf("check exit = %d, want 1 (violations + race expected)\nstdout:\n%s\nstderr:\n%s", code, rep, errOut)
	}
	for _, want := range []string{
		"VIOLATED (reachable)  balance_matches_ledger",
		"  by bank.Service.Refund",
		"VIOLATED (reachable)  closed_is_final",
		"  by bank.Service.Reopen",
		"RACE  balance_matches_ledger — A=bank.Service.WithdrawUnsafe ‖ B=bank.Service.WithdrawUnsafe",
		"HOLDS (in scope)  balance_not_negative",
		"A paused before a statement (inside or outside a transaction)", // intra_tx_races: true
	} {
		if !strings.Contains(rep, want) {
			t.Errorf("report lacks %q", want)
		}
	}
	for _, bad := range []string{
		"RACE  balance_matches_ledger — A=bank.Service.WithdrawSafe ‖ B=bank.Service.WithdrawSafe",
		"by bank.Service.WithdrawUnsafe —",
		"by bank.Service.WithdrawSafe —",
		"by bank.Service.Deposit —",
		"RACE  closed_is_final",
		"seed errors:",
		"HARNESS ERROR",
	} {
		if strings.Contains(rep, bad) {
			t.Errorf("report has %q", bad)
		}
	}
	if t.Failed() {
		t.Log(rep)
	}

	// Checking only a holding invariant must exit 0 and emit valid JSON.
	jsonOut, errOut, code := runPlothole(bin, "check", "-c", pgCfg, "-only", "balance_not_negative", "-format", "json")
	if code != 0 {
		t.Fatalf("holding check exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, jsonOut, errOut)
	}
	var parsed plothole.Report
	if err := json.Unmarshal([]byte(jsonOut), &parsed); err != nil {
		t.Fatalf("invalid JSON stdout: %v\n%s", err, jsonOut)
	}
	if parsed.Failed || len(parsed.Violations) != 0 || len(parsed.Races) != 0 || len(parsed.Holds) != 1 || parsed.Holds[0].Invariant != "balance_not_negative" {
		t.Fatalf("unexpected JSON report for holding invariant: %+v", parsed)
	}
}

// TestClockAndIdempotency runs check on testdata/clock_idem, verifying:
//  1. Thread-safe controlled clock (func() time.Time -> zzplothole.Now(ctx)) with AdvanceClock(+24h)
//     unlocking the reachable transition bug redeemed_is_final in ExpireIfPast.
//  2. Opt-in idempotency checking flagging non-idempotent Redeem while accepting idempotent Cancel.
//  3. JSON output and policy exit code 1.
func TestClockAndIdempotency(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a harness")
	}
	bin := buildPlothole(t)
	cfg := filepath.Join("..", "..", "testdata", "clock_idem", "plothole.yaml")
	rep, errOut, code := runPlothole(bin, "check", "-c", cfg, "-workers", "4")
	if code != 1 {
		t.Fatalf("check exit = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, rep, errOut)
	}
	for _, want := range []string{
		"VIOLATED (reachable)  redeemed_is_final",
		"  by coupons.Service.ExpireIfPast",
		"plothole.AdvanceClock(+24h)",
		"NON-IDEMPOTENT coupons.Service.Redeem",
		"HOLDS (in scope)  uses_non_negative",
	} {
		if !strings.Contains(rep, want) {
			t.Errorf("report lacks %q", want)
		}
	}
	for _, bad := range []string{
		"NON-IDEMPOTENT coupons.Service.Cancel",
		"HARNESS ERROR",
		"pre-state failed to load:",
	} {
		if strings.Contains(rep, bad) {
			t.Errorf("report has %q", bad)
		}
	}
	if t.Failed() {
		t.Log(rep)
	}

	// JSON output must include both violations (with AdvanceClock in trace) and idempotency findings.
	jsonOut, errOut, code := runPlothole(bin, "check", "-c", cfg, "-format", "json", "-workers", "4")
	if code != 1 {
		t.Fatalf("json check exit = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, jsonOut, errOut)
	}
	var parsed plothole.Report
	if err := json.Unmarshal([]byte(jsonOut), &parsed); err != nil {
		t.Fatalf("invalid JSON stdout: %v\n%s", err, jsonOut)
	}
	if !parsed.Failed {
		t.Fatalf("expected Failed=true in JSON report")
	}
	var sawClockTrace bool
	for _, v := range parsed.Violations {
		if v.Invariant != "redeemed_is_final" || !v.Reachable {
			continue
		}
		for _, by := range v.By {
			for _, ex := range by.Examples {
				for _, step := range ex.Trace {
					if step == "plothole.AdvanceClock(+24h)" {
						sawClockTrace = true
					}
				}
			}
		}
	}
	if !sawClockTrace {
		t.Fatalf("expected redeemed_is_final trace to include plothole.AdvanceClock(+24h), got %+v", parsed.Violations)
	}
	var sawRedeemIdem bool
	for _, id := range parsed.Idempotency {
		if id.Entry == "coupons.Service.Cancel" {
			t.Fatalf("idempotent Cancel wrongly reported in idempotency: %+v", id)
		}
		if id.Entry == "coupons.Service.Redeem" && id.StateChanged {
			sawRedeemIdem = true
		}
	}
	if !sawRedeemIdem {
		t.Fatalf("expected coupons.Service.Redeem with StateChanged=true in JSON idempotency, got %+v", parsed.Idempotency)
	}
	var sawIdemReason bool
	for _, reason := range parsed.FailReasons {
		if reason == "non-idempotent entrypoint: coupons.Service.Redeem" {
			sawIdemReason = true
		}
	}
	if !sawIdemReason {
		t.Fatalf("expected non-idempotent fail reason, got %v", parsed.FailReasons)
	}

	// Checking only the holding invariant must still exit 1 because Redeem is non-idempotent.
	onlyOut, errOut, code := runPlothole(bin, "check", "-c", cfg, "-only", "uses_non_negative", "-format", "json", "-workers", "4")
	if code != 1 {
		t.Fatalf("idempotency-only check exit = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, onlyOut, errOut)
	}
	var onlyParsed plothole.Report
	if err := json.Unmarshal([]byte(onlyOut), &onlyParsed); err != nil {
		t.Fatalf("invalid JSON stdout: %v\n%s", err, onlyOut)
	}
	if !onlyParsed.Failed || len(onlyParsed.Violations) != 0 || len(onlyParsed.Idempotency) == 0 {
		t.Fatalf("expected failure solely from idempotency: %+v", onlyParsed)
	}
}

// TestPGPatterns runs check on testdata/pg_patterns against a real PostgreSQL instance:
//  1. emit_interface: true (db.Querier interface) discovered and wired cleanly
//  2. Regex CHECK constraints (cpf, email, phone) handled cleanly in SeedGen
//  3. Transition invariant pre.users (email_change_resets_verification) violated by UpdateContactKeepVerified
//  4. Postgres controlled clock (AdvanceClock +24h) unlocking append-only deletion bug in ExpireProfile
//  5. Postgres idempotency flagging UpdateContactNonIdempotent while accepting UpdateContactSafe and RevokeProfile
//  6. Postgres intra-tx OCC race in UpdateContactRacy while UpdateContactSafe has no race
func TestPGPatterns(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a harness")
	}
	if os.Getenv("PLOTHOLE_PG_DSN") == "" {
		t.Skip("PLOTHOLE_PG_DSN not set")
	}
	bin := buildPlothole(t)
	cfg := filepath.Join("..", "..", "testdata", "pg_patterns", "plothole.yaml")
	rep, errOut, code := runPlothole(bin, "check", "-c", cfg)
	if code != 1 {
		t.Fatalf("check exit = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, rep, errOut)
	}
	for _, want := range []string{
		"VIOLATED (reachable)  email_change_resets_verification",
		"  by profiles.Service.UpdateContactKeepVerified",
		"VIOLATED (reachable)  audit_log_append_only",
		"  by profiles.Service.ExpireProfile",
		"plothole.AdvanceClock(+24h)",
		"NON-IDEMPOTENT profiles.Service.UpdateContactNonIdempotent",
		"RACE  contact_version_matches_audit — A=profiles.Service.UpdateContactRacy ‖ B=profiles.Service.UpdateContactRacy",
		"HOLDS (in scope)  contact_version_non_negative",
	} {
		if !strings.Contains(rep, want) {
			t.Errorf("report lacks %q", want)
		}
	}
	for _, bad := range []string{
		"NON-IDEMPOTENT profiles.Service.UpdateContactSafe",
		"NON-IDEMPOTENT profiles.Service.RevokeProfile",
		"RACE  contact_version_matches_audit — A=profiles.Service.UpdateContactSafe ‖ B=profiles.Service.UpdateContactSafe",
		"by profiles.Service.UpdateContactSafe —",
		"HARNESS ERROR",
		"pre-state failed to load:",
	} {
		if strings.Contains(rep, bad) {
			t.Errorf("report has %q", bad)
		}
	}
	assertEntryCompleted(t, rep,
		"profiles.Service.UpdateContactSafe",
		"profiles.Service.RevokeProfile",
	)
	if t.Failed() {
		t.Log(rep)
	}
}

// TestPGConcurrency runs deep PostgreSQL concurrency checks on testdata/pg_concurrency:
//  1. Write skew: LeaveOnCallUnsafe breaks at_least_one_doctor_on_call under concurrency,
//     while LeaveOnCallSerializable (SERIALIZABLE isolation) holds.
//  2. Job queue: ClaimUnsafe double-claims jobs under concurrency, while ClaimSkipLocked
//     (CTE + FOR UPDATE SKIP LOCKED) holds.
//  3. Multi-entity wallet transfer: TransferSelfBug violates conservation_of_money on self-transfer,
//     while TransferSafe (rejects self-transfer + ordered FOR UPDATE) holds.
func TestPGConcurrency(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a harness")
	}
	if os.Getenv("PLOTHOLE_PG_DSN") == "" {
		t.Skip("PLOTHOLE_PG_DSN not set")
	}
	bin := buildPlothole(t)
	cfg := filepath.Join("..", "..", "testdata", "pg_concurrency", "plothole.yaml")

	t.Run("WriteSkew", func(t *testing.T) {
		t.Parallel()
		rep, errOut, code := runPlothole(bin, "check", "-c", cfg, "-only", "at_least_one_doctor_on_call")
		if code != 1 {
			t.Fatalf("exit = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, rep, errOut)
		}
		if !strings.Contains(rep, "RACE  at_least_one_doctor_on_call — A=conc.Service.LeaveOnCallUnsafe ‖ B=conc.Service.LeaveOnCallUnsafe") {
			t.Errorf("expected write-skew race on LeaveOnCallUnsafe:\n%s", rep)
		}
		for _, bad := range []string{
			"RACE  at_least_one_doctor_on_call — A=conc.Service.LeaveOnCallSerializable ‖ B=conc.Service.LeaveOnCallSerializable",
			"by conc.Service.LeaveOnCallUnsafe —",
			"by conc.Service.LeaveOnCallSerializable —",
			"HARNESS ERROR",
		} {
			if strings.Contains(rep, bad) {
				t.Errorf("report has %q:\n%s", bad, rep)
			}
		}
		assertEntryCompleted(t, rep, "conc.Service.LeaveOnCallSerializable")
	})

	t.Run("SkipLockedJobQueue", func(t *testing.T) {
		t.Parallel()
		rep, errOut, code := runPlothole(bin, "check", "-c", cfg, "-only", "job_not_overclaimed")
		if code != 1 {
			t.Fatalf("exit = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, rep, errOut)
		}
		if !strings.Contains(rep, "RACE  job_not_overclaimed — A=conc.Service.ClaimUnsafe ‖ B=conc.Service.ClaimUnsafe") {
			t.Errorf("expected concurrent double-claim race on ClaimUnsafe:\n%s", rep)
		}
		for _, bad := range []string{
			"RACE  job_not_overclaimed — A=conc.Service.ClaimSkipLocked ‖ B=conc.Service.ClaimSkipLocked",
			"by conc.Service.ClaimUnsafe —",
			"by conc.Service.ClaimSkipLocked —",
			"HARNESS ERROR",
		} {
			if strings.Contains(rep, bad) {
				t.Errorf("report has %q:\n%s", bad, rep)
			}
		}
		assertEntryCompleted(t, rep, "conc.Service.ClaimSkipLocked")
	})

	t.Run("MultiEntityTransfer", func(t *testing.T) {
		t.Parallel()
		rep, errOut, code := runPlothole(bin, "check", "-c", cfg, "-only", "conservation_of_money")
		if code != 1 {
			t.Fatalf("exit = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, rep, errOut)
		}
		if !strings.Contains(rep, "VIOLATED (reachable)  conservation_of_money") || !strings.Contains(rep, "  by conc.Service.TransferSelfBug") {
			t.Errorf("expected TransferSelfBug violation:\n%s", rep)
		}
		for _, bad := range []string{
			"by conc.Service.TransferSafe —",
			"RACE  conservation_of_money — A=conc.Service.TransferSafe",
			"HARNESS ERROR",
		} {
			if strings.Contains(rep, bad) {
				t.Errorf("report has %q:\n%s", bad, rep)
			}
		}
		assertEntryCompleted(t, rep, "conc.Service.TransferSafe")
	})
}

// TestWorkflowScale exercises multi-step SQLite STRICT workflows modeled on real apps:
//  1. Package-level function flow.ExpireAssignments(ctx, db, now) discovered, wired, and fed advancing clock
//  2. 5-step sequence Queue -> Assign -> Complete -> Pay -> AdvanceClock -> ExpireAssignments caught
//  3. AFTER DELETE trigger + ON DELETE CASCADE reset cleanly without seed/harness errors
//  4. MarkChecked updating editado_em is recognized as idempotent (not falsely flagged)
func TestWorkflowScale(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a harness")
	}
	bin := buildPlothole(t)
	cfg := filepath.Join("..", "..", "testdata", "workflow_scale", "plothole.yaml")
	rep, errOut, code := runPlothole(bin, "check", "-c", cfg, "-workers", "4")
	if code != 1 {
		t.Fatalf("check exit = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, rep, errOut)
	}
	for _, want := range []string{
		"VIOLATED (reachable)  paid_requires_completed_assignment",
		"  by flow.ExpireAssignments",
		"plothole.AdvanceClock(+24h)",
		"HOLDS (in scope)  paid_is_final",
	} {
		if !strings.Contains(rep, want) {
			t.Errorf("report lacks %q", want)
		}
	}
	for _, bad := range []string{
		"NON-IDEMPOTENT flow.Service.MarkChecked",
		"HARNESS ERROR",
		"pre-state failed to load:",
		"PARTIAL:",
	} {
		if strings.Contains(rep, bad) {
			t.Errorf("report has %q", bad)
		}
	}
	assertEntryCompleted(t, rep, "flow.Service.MarkChecked", "flow.ExpireAssignments")
	if t.Failed() {
		t.Log(rep)
	}
}

// TestBlockingWorkerTimeout checks that an entrypoint that only returns when its context is
// cancelled (a background worker loop) is reported as a timeout failure, not as a completed run.
func TestBlockingWorkerTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a harness")
	}
	bin := buildPlothole(t)
	mod, err := filepath.Abs(filepath.Join("..", "..", "testdata", "workflow_scale"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(t.TempDir(), "plothole.yaml")
	if err := os.WriteFile(cfg, []byte(`version: 1
module: `+mod+`
engine: sqlite
invariants: `+filepath.Join(mod, "invariants.sql")+`
entries:
  include: ^flow\.RunExpiryWorker$
search:
  workers: 2
  reach_depth: 1
  reach_states: 1
  race_states: 0
  no_legal: true
`), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, errOut, code := runPlothole(bin, "check", "-c", cfg)
	if code == 2 {
		t.Fatalf("check exit = 2\nstdout:\n%s\nstderr:\n%s", rep, errOut)
	}
	var line string
	for _, l := range strings.Split(rep, "\n") {
		if f := strings.Fields(l); len(f) > 0 && f[0] == "flow.RunExpiryWorker" {
			line = l
		}
	}
	if line == "" {
		t.Fatalf("COVERAGE lacks flow.RunExpiryWorker:\n%s", rep)
	}
	if !strings.Contains(line, " 0% runs completed") || !strings.Contains(line, "plothole: timeout: call did not return within 5000ms") {
		t.Fatalf("blocking worker not reported as timeout: %q\n%s", line, rep)
	}
}

// TestIdempotencyRetryTimeout checks that an idempotency retry that hits the per-call deadline
// (after writing) is counted as a timeout warning, not reported as NON-IDEMPOTENT.
func TestIdempotencyRetryTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a harness")
	}
	bin := buildPlothole(t)
	mod, err := filepath.Abs(filepath.Join("..", "..", "testdata", "workflow_scale"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(t.TempDir(), "plothole.yaml")
	if err := os.WriteFile(cfg, []byte(`version: 1
module: `+mod+`
engine: sqlite
invariants: `+filepath.Join(mod, "invariants.sql")+`
entries:
  include: ^flow\.ClaimHangsOnRetry$
checks:
  idempotency:
    - ^flow\.ClaimHangsOnRetry$
search:
  workers: 4
  reach_depth: 1
  reach_states: 1
  race_states: 0
  no_legal: true
policy:
  fail_on:
    - idempotency
`), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, errOut, code := runPlothole(bin, "check", "-c", cfg)
	if code == 2 {
		t.Fatalf("check exit = 2\nstdout:\n%s\nstderr:\n%s", rep, errOut)
	}
	if strings.Contains(rep, "NON-IDEMPOTENT") {
		t.Fatalf("timed-out retry judged as NON-IDEMPOTENT:\n%s", rep)
	}
	if !strings.Contains(rep, "WARNING: idempotency: ") || !strings.Contains(rep, "retries of flow.ClaimHangsOnRetry hit the per-call timeout and were not judged") {
		t.Fatalf("timed-out retry not reported as a warning:\n%s", rep)
	}
	if code != 0 {
		t.Fatalf("check exit = %d, want 0 (a timed-out retry is not an idempotency failure)\n%s", code, rep)
	}
}

// TestHTTPAPI exercises native Go 1.22+ net/http ServeMux HandlerFunc support:
// unexported handler methods, r.PathValue, local decode() helper with anonymous JSON structs,
// PlotholeRequest hook for BasicAuth, transition invariant violation, and idempotency checking.
func TestHTTPAPI(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a harness")
	}
	bin := buildPlothole(t)
	cfg := filepath.Join("..", "..", "testdata", "http_api", "plothole.yaml")
	rep, errOut, code := runPlothole(bin, "check", "-c", cfg, "-workers", "4")
	if code != 1 {
		t.Fatalf("check exit = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, rep, errOut)
	}
	for _, want := range []string{
		"VIOLATED (reachable)  email_change_clears_verified",
		"  by api.Server.updateContacts",
		"NON-IDEMPOTENT api.Server.touchProfile",
		"HOLDS (in scope)  revoked_is_final",
	} {
		if !strings.Contains(rep, want) {
			t.Errorf("report lacks %q", want)
		}
	}
	for _, bad := range []string{
		"NON-IDEMPOTENT api.Server.revokeProfile",
		"HARNESS ERROR",
		"pre-state failed to load:",
		"unauthorized",
	} {
		if strings.Contains(rep, bad) {
			t.Errorf("report has %q", bad)
		}
	}
	assertEntryCompleted(t, rep,
		"api.Server.revokeProfile",
		"api.Server.createProfile",
		"api.Server.verifyEmail",
	)
	if t.Failed() {
		t.Log(rep)
	}
}

// TestMarketplace runs check on testdata/marketplace, a deep-search fixture whose planted bugs
// only surface after 7+ step sequences across listing → offer → escrow, plus a TOCTOU race.
// The 12-step no_double_payout path needs a larger reach budget and is exercised by the deep
// CI workflow, so this test makes no claim about it either way.
func TestMarketplace(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a harness")
	}
	bin := buildPlothole(t)
	cfg := filepath.Join("..", "..", "testdata", "marketplace", "plothole.yaml")
	rep, errOut, code := runPlothole(bin, "check", "-c", cfg, "-workers", "4")
	if code != 1 {
		t.Fatalf("check exit = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, rep, errOut)
	}
	for _, want := range []string{
		"VIOLATED (reachable)  one_accepted_offer_per_listing",
		"  by market.Service.AcceptOffer",
		"market.Service.OpenDispute(1) → market.Service.ResolveForBuyer(1)",
		"VIOLATED (reachable)  released_escrow_requires_sold",
		"  by market.Service.ConfirmDelivery",
		"market.Service.Fund(1) → market.Service.Withdraw(1)",
		"RACE  one_accepted_offer_per_listing — A=market.Service.AcceptOffer ‖ B=market.Service.AcceptOffer",
		"HOLDS (in scope)  sold_requires_released_escrow",
	} {
		if !strings.Contains(rep, want) {
			t.Errorf("report lacks %q", want)
		}
	}
	for _, bad := range []string{
		"RACE  released_escrow_requires_sold", // sequential bug, not a race
		"seed errors:",
		"HARNESS ERROR",
	} {
		if strings.Contains(rep, bad) {
			t.Errorf("report has %q", bad)
		}
	}
	assertEntryCompleted(t, rep, "market.Service.ResolveForBuyer", "market.Service.ResolveForSeller", "market.Service.Relist", "market.Service.BackOut")
	if t.Failed() {
		t.Log(rep)
	}

	// -only narrows what is checked, not the state space: one_accepted_offer_per_listing never
	// mentions listing, but listing.status gates AcceptOffer, so it must stay in the search.
	only, errOut, code := runPlothole(bin, "check", "-c", cfg, "-workers", "4", "-only", "one_accepted_offer_per_listing")
	if code != 1 {
		t.Fatalf("-only check exit = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, only, errOut)
	}
	for _, want := range []string{
		"plothole check — 1 invariants, 14 entrypoints",
		"VIOLATED (reachable)  one_accepted_offer_per_listing",
		"RACE  one_accepted_offer_per_listing — A=market.Service.AcceptOffer ‖ B=market.Service.AcceptOffer",
	} {
		if !strings.Contains(only, want) {
			t.Errorf("-only report lacks %q\n%s", want, only)
		}
	}
	if strings.Contains(only, "released_escrow_requires_sold") {
		t.Errorf("-only report mentions an invariant outside -only:\n%s", only)
	}
}

// TestDispatch runs check on testdata/dispatch, a two-layer service shaped like real backends: a
// domain core whose steps take {OfferID, JobID, WorkerID} together, and handlers that read the
// caller from the context. Both planted bugs are out of reach of independent, fixed inputs:
//   - the second worker's accept needs the three ids of the job's last offer at once (argument
//     correlation through the offer table);
//   - the missing staff check on Pay needs a worker caller, and reaching a done job through the
//     handlers needs a staff caller for Offer and a worker caller for Accept/Start/Finish
//     (context values varied per action).
func TestDispatch(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a harness")
	}
	bin := buildPlothole(t)
	cfg := filepath.Join("..", "..", "testdata", "dispatch", "plothole.yaml")
	rep, errOut, code := runPlothole(bin, "check", "-c", cfg, "-workers", "4")
	if code != 1 {
		t.Fatalf("check exit = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, rep, errOut)
	}
	for _, want := range []string{
		"VIOLATED (reachable)  one_accepted_offer_per_job",
		"  by api.Handler.Accept",
		"  by jobs.Service.Accept",
		`api.Handler.Accept({"JobID":1,"OfferID":2}) as auth.ctxKey={"ID":2,"Kind":"worker"}`,
		"VIOLATED (reachable)  only_staff_pays",
		"  by api.Handler.Pay",
		`api.Handler.Pay({"JobID":1}) as auth.ctxKey={"ID":`,
		`"Kind":"worker"}`,
		"HOLDS (in scope)  paid_after_done",
		`varied over 4 values as ctx "auth.ctxKey"`,
	} {
		if !strings.Contains(rep, want) {
			t.Errorf("report lacks %q", want)
		}
	}
	for _, bad := range []string{"HOLDS (weak)", "seed errors:", "HARNESS ERROR", "not run:"} {
		if strings.Contains(rep, bad) {
			t.Errorf("report has %q", bad)
		}
	}
	// the handlers behind each caller kind ran to completion from reachable states
	assertEntryReached(t, rep, "api.Handler.Offer", "api.Handler.Accept", "api.Handler.Start", "api.Handler.Finish", "api.Handler.Pay",
		"jobs.Service.Accept", "jobs.Service.Start", "jobs.Service.Finish", "jobs.Service.Pay")
	if t.Failed() {
		t.Log(rep)
	}
}

// TestPGBilling runs check on testdata/pg_billing: subscription periods driven by the controlled
// clock, Resume bugs that need Bill/Cancel (and clock advances) first, and a StartTrial race that
// only exists because StartTrial skips the customer row lock Subscribe takes.
func TestPGBilling(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a harness")
	}
	if os.Getenv("PLOTHOLE_PG_DSN") == "" {
		t.Skip("PLOTHOLE_PG_DSN not set")
	}
	bin := buildPlothole(t)
	cfg := filepath.Join("..", "..", "testdata", "pg_billing", "plothole.yaml")
	rep, errOut, code := runPlothole(bin, "check", "-c", cfg)
	if code != 1 {
		t.Fatalf("check exit = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, rep, errOut)
	}
	for _, want := range []string{
		"VIOLATED (reachable)  active_paid_is_covered",
		"VIOLATED (reachable)  past_due_has_open_invoice",
		"  by billing.Service.Resume",
		"RACE  one_trial_per_customer — A=billing.Service.StartTrial ‖ B=billing.Service.StartTrial",
		"RACE  one_live_subscription_per_customer — A=billing.Service.StartTrial ‖ B=billing.Service.Subscribe",
		"HOLDS (in scope)  canceled_has_no_open_invoice",
	} {
		if !strings.Contains(rep, want) {
			t.Errorf("report lacks %q", want)
		}
	}
	for _, bad := range []string{
		"NON-IDEMPOTENT", // Pay and Cancel reject a repeated call without writing
		"by billing.Service.Bill —",
		"by billing.Service.Pay —",
		"seed errors:",
		"HARNESS ERROR",
	} {
		if strings.Contains(rep, bad) {
			t.Errorf("report has %q", bad)
		}
	}
	if t.Failed() {
		t.Log(rep)
	}
}

// TestReachTracesReplay re-executes every reachable trace that check reports, against a fresh
// database, through each fixture's replay package (testdata/<fixture>/replay): a reported trace
// must reproduce its violation when run for real, not just in plothole's abstract search.
func TestReachTracesReplay(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a harness")
	}
	bin := buildPlothole(t)
	for _, tc := range []struct {
		fixture string
		pg      bool
		args    []string
	}{
		// default budget; the deep workflow replays the longer traces of its large runs
		{"marketplace", false, []string{"-workers", "4"}},
		{"dispatch", false, []string{"-workers", "4"}},
		{"pg_billing", true, nil},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			t.Parallel()
			if tc.pg && os.Getenv("PLOTHOLE_PG_DSN") == "" {
				t.Skip("PLOTHOLE_PG_DSN not set")
			}
			dir := filepath.Join("..", "..", "testdata", tc.fixture)
			args := append([]string{"check", "-c", filepath.Join(dir, "plothole.yaml"), "-format", "json"}, tc.args...)
			out, errOut, code := runPlothole(bin, args...)
			if code != 1 {
				t.Fatalf("check exit = %d, want 1\nstderr:\n%s", code, errOut)
			}
			reportPath := filepath.Join(t.TempDir(), "report.json")
			if err := os.WriteFile(reportPath, []byte(out), 0o644); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("go", "test", "-count=1", "-v", "./replay")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GOFLAGS=-mod=mod", "PLOTHOLE_REPORT="+reportPath)
			res, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("replay failed: %v\n%s", err, res)
			}
			if n := strings.Count(string(res), "--- PASS: TestReplay/"); n == 0 {
				t.Fatalf("replay ran no traces:\n%s", res)
			}
		})
	}
}
