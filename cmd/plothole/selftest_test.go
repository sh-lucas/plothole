package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func buildPlothole(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "plothole")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return bin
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
	toyDir := filepath.Join("..", "..", "testdata", "toy")
	cmd := exec.Command(bin, "check", "-C", toyDir, "-inv", filepath.Join(toyDir, "invariants.sql"), "-workers", "4")
	cmd.Env = append(os.Environ(), "GOFLAGS=-mod=mod")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("check: %v\n%s", err, out)
	}
	rep := string(out)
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
}

// TestOrdersExample runs check on testdata/orders, the exact README example:
// an order can only reach 'shipped' with a confirmed payment, broken via Pay → Refund → Ship.
func TestOrdersExample(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a harness")
	}
	bin := buildPlothole(t)
	ordersDir := filepath.Join("..", "..", "testdata", "orders")
	cmd := exec.Command(bin, "check", "-C", ordersDir, "-inv", filepath.Join(ordersDir, "invariants.sql"), "-workers", "4")
	cmd.Env = append(os.Environ(), "GOFLAGS=-mod=mod")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("check: %v\n%s", err, out)
	}
	rep := string(out)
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
