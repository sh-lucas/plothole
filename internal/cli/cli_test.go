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

func TestRunCheckUncoveredAndCoverSQLErrorExitCodes(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping CLI check integration test in -short mode")
	}
	ordersDir, err := filepath.Abs(filepath.Join("..", "..", "testdata", "orders"))
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()

	// Uncovered cover with policy.fail_on: [uncovered] -> exit 1
	uncovInv := filepath.Join(tmp, "inv_uncovered.sql")
	if err := os.WriteFile(uncovInv, []byte(`
-- name: always_holds
SELECT id FROM orders WHERE 1 = 0;

-- cover: impossible_status
SELECT id FROM orders WHERE status = 'never_happens';
`), 0o644); err != nil {
		t.Fatal(err)
	}
	uncovCfg := filepath.Join(tmp, "plothole_uncovered.yaml")
	if err := os.WriteFile(uncovCfg, []byte(`version: 1
module: `+ordersDir+`
invariants: `+uncovInv+`
search:
  reach_depth: 2
  reach_states: 20
  no_legal: true
  race_states: 0
policy:
  fail_on:
    - uncovered
`), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	if code := Run([]string{"check", "-c", uncovCfg}, &out, &errBuf); code != 1 {
		t.Fatalf("uncovered check exited %d, want 1\nstdout:\n%s\nstderr:\n%s", code, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "UNCOVERED") {
		t.Fatalf("expected UNCOVERED in output:\n%s", out.String())
	}

	// Broken SQL in cover -> exit 2 (infra error)
	brokenInv := filepath.Join(tmp, "inv_broken.sql")
	if err := os.WriteFile(brokenInv, []byte(`
-- name: always_holds
SELECT id FROM orders WHERE 1 = 0;

-- cover: broken_sql
SELECT nope FROM nonexistent_table;
`), 0o644); err != nil {
		t.Fatal(err)
	}
	brokenCfg := filepath.Join(tmp, "plothole_broken.yaml")
	if err := os.WriteFile(brokenCfg, []byte(`version: 1
module: `+ordersDir+`
invariants: `+brokenInv+`
search:
  reach_depth: 2
  reach_states: 20
  no_legal: true
  race_states: 0
policy:
  fail_on:
    - uncovered
`), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"check", "-c", brokenCfg}, &out, &errBuf); code != 2 {
		t.Fatalf("broken cover SQL exited %d, want 2\nstdout:\n%s\nstderr:\n%s", code, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "HARNESS ERROR") {
		t.Fatalf("expected HARNESS ERROR in output:\n%s", out.String())
	}
}

// Every command loads the hooks: one for a package that is not there stops them all.
func TestEveryCommandLoadsTheHooks(t *testing.T) {
	ordersDir, err := filepath.Abs(filepath.Join("..", "..", "testdata", "orders"))
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tmp, "hooks", "odrers"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(tmp, "plothole.yaml")
	for path, content := range map[string]string{
		filepath.Join(tmp, "hooks", "odrers", "h.go"): "package orders\n",
		cfg: "version: 1\nmodule: " + ordersDir + "\ninvariants: " + ordersDir + "/invariants.sql\nhooks: hooks\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"entries"}, {"writers", "orders.status"}, {"seeds"}, {"args"}, {"guards"}, {"check"}} {
		var out, errBuf bytes.Buffer
		args = append([]string{args[0], "-c", cfg}, args[1:]...)
		if code := Run(args, &out, &errBuf); code != 2 || !strings.Contains(errBuf.String(), "hooks: ") {
			t.Errorf("%s exited %d: %s", args[0], code, errBuf.String())
		}
	}
}
