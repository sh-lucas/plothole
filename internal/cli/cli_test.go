package cli

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunUsageAndErrors(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := Run(nil, &out, &errBuf); code != 2 {
		t.Fatalf("Run(nil) = %d, want 2", code)
	}
	if !strings.Contains(errBuf.String(), "usage:") {
		t.Fatalf("expected usage in stderr, got %q", errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"--help"}, &out, &errBuf); code != 0 {
		t.Fatalf("Run(--help) = %d, want 0", code)
	}

	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"bogus"}, &out, &errBuf); code != 2 {
		t.Fatalf("Run(bogus) = %d, want 2", code)
	}

	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"check"}, &out, &errBuf); code != 1 || !strings.Contains(errBuf.String(), "check needs -inv FILE") {
		t.Fatalf("Run(check) = %d (%q), want 1 with missing -inv error", code, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"writers"}, &out, &errBuf); code != 1 || !strings.Contains(errBuf.String(), "writers needs TABLE[.COLUMN]") {
		t.Fatalf("Run(writers) = %d (%q), want 1 with missing TABLE error", code, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"check", "-unknown-flag"}, &out, &errBuf); code != 2 {
		t.Fatalf("Run(check -unknown-flag) = %d, want 2", code)
	}

	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"check", "-h"}, &out, &errBuf); code != 0 || !strings.Contains(errBuf.String(), "flags for check:") {
		t.Fatalf("Run(check -h) = %d (%q), want 0 with check flags", code, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"entries", "-C", filepath.Join(t.TempDir(), "does-not-exist")}, &out, &errBuf); code != 1 {
		t.Fatalf("Run(entries missing -C) = %d, want 1", code)
	}
}

func TestRunSeedsFast(t *testing.T) {
	t.Setenv("PLOTHOLE_FAST", "1")
	ordersDir := filepath.Join("..", "..", "testdata", "orders")
	invFile := filepath.Join(ordersDir, "invariants.sql")

	var out, errBuf bytes.Buffer
	if code := Run([]string{"seeds", "-C", ordersDir, "-inv", invFile}, &out, &errBuf); code != 0 {
		t.Fatalf("seeds fast exited %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "root orders;") {
		t.Errorf("seeds fast output unexpected:\n%s", out.String())
	}
}

func TestRunEntriesWritersSeeds(t *testing.T) {
	ordersDir := filepath.Join("..", "..", "testdata", "orders")
	invFile := filepath.Join(ordersDir, "invariants.sql")

	var out, errBuf bytes.Buffer
	if code := Run([]string{"entries", "-C", ordersDir}, &out, &errBuf); code != 0 {
		t.Fatalf("entries exited %d: %s", code, errBuf.String())
	}
	for _, want := range []string{"orders.Service.Pay", "orders.Service.Refund", "orders.Service.Ship"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("entries output missing %q:\n%s", want, out.String())
		}
	}

	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"writers", "-C", ordersDir, "orders.status"}, &out, &errBuf); code != 0 {
		t.Fatalf("writers exited %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "orders.Service.Ship") || !strings.Contains(out.String(), "SetOrderStatus") {
		t.Errorf("writers output unexpected:\n%s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"seeds", "-C", ordersDir, "-inv", invFile}, &out, &errBuf); code != 0 {
		t.Fatalf("seeds exited %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "root orders;") {
		t.Errorf("seeds output unexpected:\n%s", out.String())
	}
}
