package plothole

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// runRuntimeTests compiles the harness runtime in a module of its own, with the tests of
// testdata/runtime that fit the engine, and runs them.
func runRuntimeTests(t *testing.T, engine, fixture string, env ...string) {
	t.Helper()
	dir := t.TempDir()
	copyModuleDeps(t, filepath.Join("..", "..", "testdata", fixture), dir, "runtimetest")
	regSrc, err := renderRegistryTemplate()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "zzplothole"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "zzplothole", "registry.go"), regSrc, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := writeRuntimeFiles(dir, "runtimetest", engine); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"plan_test.go", engine + "_test.go"} {
		src, err := os.ReadFile(filepath.Join("testdata", "runtime", name))
		if err != nil {
			t.Fatal(err)
		}
		src = bytes.ReplaceAll(src, []byte(harnessModulePlaceholder), []byte("runtimetest"))
		if err := os.WriteFile(filepath.Join(dir, "bugs_"+name), src, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("go", "test", "-count=1", "-skip", "^TestPlothole$", ".")
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), "GOFLAGS=-mod=mod"), env...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestRuntimeSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles and runs the harness runtime")
	}
	runRuntimeTests(t, "sqlite", "toy")
}

func TestRuntimePostgres(t *testing.T) {
	dsn := os.Getenv("PLOTHOLE_PG_DSN")
	if dsn == "" || testing.Short() {
		t.Skip("PLOTHOLE_PG_DSN not set")
	}
	runRuntimeTests(t, "postgres", "pg_patterns", "PLOTHOLE_PG_ADMIN_DSN="+dsn)
}
