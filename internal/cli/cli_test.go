package cli

import (
	"bytes"
	"os"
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
	missingCfg := filepath.Join(t.TempDir(), "missing.yaml")
	if code := Run([]string{"check", "-c", missingCfg}, &out, &errBuf); code != 2 || !strings.Contains(errBuf.String(), "config") {
		t.Fatalf("Run(check missing -c) = %d (%q), want 2 with config error", code, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"writers", "-c", missingCfg}, &out, &errBuf); code != 2 || !strings.Contains(errBuf.String(), "writers needs exactly one TABLE[.COLUMN]") {
		t.Fatalf("Run(writers) = %d (%q), want 2 with missing TABLE error", code, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"writers", "orders.status", "-c", missingCfg}, &out, &errBuf); code != 2 {
		t.Fatalf("Run(writers pos before -c) = %d, want 2", code)
	}

	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"entries", "-c", missingCfg, "extra"}, &out, &errBuf); code != 2 {
		t.Fatalf("Run(entries extra arg) = %d, want 2", code)
	}

	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"check", "-unknown-flag"}, &out, &errBuf); code != 2 {
		t.Fatalf("Run(check -unknown-flag) = %d, want 2", code)
	}

	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"check", "-h"}, &out, &errBuf); code != 0 || !strings.Contains(errBuf.String(), "flags:") {
		t.Fatalf("Run(check -h) = %d (%q), want 0 with flags", code, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"entries", "-c", missingCfg}, &out, &errBuf); code != 2 {
		t.Fatalf("Run(entries missing -c) = %d, want 2", code)
	}
}

func TestRunInit(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/initmod\n\ngo 1.27\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "schema.sql"), []byte("CREATE TABLE t (id INTEGER PRIMARY KEY);\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "queries.sql"), []byte("-- name: GetT :one\nSELECT id FROM t;\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "sqlc.yaml"), []byte("version: '2'\nsql:\n  - engine: sqlite\n    queries: queries.sql\n    schema: schema.sql\n    gen:\n      go:\n        package: db\n        out: db\n"), 0o644)

	var out, errBuf bytes.Buffer
	if code := Run([]string{"init", "-C", dir}, &out, &errBuf); code != 0 {
		t.Fatalf("init exited %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "plothole.yaml") || !strings.Contains(out.String(), "invariants.sql") {
		t.Fatalf("unexpected init stdout: %q", out.String())
	}

	// Second call without -force fails with exit 2
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"init", "-C", dir}, &out, &errBuf); code != 2 {
		t.Fatalf("second init exited %d, want 2", code)
	}
}

func TestRunSeedsFast(t *testing.T) {
	t.Setenv("PLOTHOLE_FAST", "1")
	ordersCfg := filepath.Join("..", "..", "testdata", "orders", "plothole.yaml")

	var out, errBuf bytes.Buffer
	if code := Run([]string{"seeds", "-c", ordersCfg}, &out, &errBuf); code != 0 {
		t.Fatalf("seeds fast exited %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "root orders;") {
		t.Errorf("seeds fast output unexpected:\n%s", out.String())
	}
}

func TestRunEntriesWritersSeeds(t *testing.T) {
	ordersCfg := filepath.Join("..", "..", "testdata", "orders", "plothole.yaml")

	var out, errBuf bytes.Buffer
	if code := Run([]string{"entries", "-c", ordersCfg}, &out, &errBuf); code != 0 {
		t.Fatalf("entries exited %d: %s", code, errBuf.String())
	}
	for _, want := range []string{"orders.Service.Pay", "orders.Service.Refund", "orders.Service.Ship"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("entries output missing %q:\n%s", want, out.String())
		}
	}

	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"writers", "-c", ordersCfg, "orders.status"}, &out, &errBuf); code != 0 {
		t.Fatalf("writers exited %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "orders.Service.Ship") || !strings.Contains(out.String(), "SetOrderStatus") {
		t.Errorf("writers output unexpected:\n%s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"seeds", "-c", ordersCfg}, &out, &errBuf); code != 0 {
		t.Fatalf("seeds exited %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "root orders;") {
		t.Errorf("seeds output unexpected:\n%s", out.String())
	}
}
