package main

import (
	"bytes"
	"encoding/json"
	"errors"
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
		"00000000-0000-4000-8000-000000000001",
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
