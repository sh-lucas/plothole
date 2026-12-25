package plothole

import (
	"bytes"
	"encoding/json"
	"go/format"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"testing"
)

func TestEmbeddedTemplatesValidAndFormatted(t *testing.T) {
	knownRuntime := map[string]bool{}
	for _, f := range commonRuntimeFiles {
		knownRuntime[f] = true
	}
	knownRuntime[backendRuntimeFile("sqlite")] = true
	knownRuntime[backendRuntimeFile("postgres")] = true

	var found []string
	err := fs.WalkDir(harnessTemplatesFS, "templates", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		found = append(found, p)
		raw, err := harnessTemplatesFS.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		if !bytes.HasPrefix(raw, []byte("//go:build ignore\n")) {
			t.Errorf("%s: missing leading //go:build ignore directive", p)
		}
		fset := token.NewFileSet()
		if _, err := parser.ParseFile(fset, p, raw, parser.AllErrors|parser.ParseComments); err != nil {
			t.Errorf("%s: parse error: %v", p, err)
		}
		formatted, err := format.Source(raw)
		if err != nil {
			t.Errorf("%s: gofmt failed: %v", p, err)
		} else if !bytes.Equal(raw, formatted) {
			t.Errorf("%s: not gofmt-formatted", p)
		}
		rendered, err := renderTemplateFile(p, "example.com/app")
		if err != nil {
			t.Fatalf("render %s: %v", p, err)
		}
		if bytes.Contains(rendered, []byte("//go:build ignore")) {
			t.Errorf("%s: rendered output still contains //go:build ignore", p)
		}
		if bytes.Contains(rendered, []byte(harnessModulePlaceholder)) {
			t.Errorf("%s: rendered output still contains placeholder %s", p, harnessModulePlaceholder)
		}
		if _, err := parser.ParseFile(token.NewFileSet(), p, rendered, parser.AllErrors|parser.ParseComments); err != nil {
			t.Errorf("%s: rendered parse error: %v", p, err)
		}
		if path.Dir(p) == "templates/runtime" && !knownRuntime[path.Base(p)] {
			t.Errorf("%s: runtime file not wired into commonRuntimeFiles or backendRuntimeFile", p)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk embedded templates: %v", err)
	}
	if len(found) != len(knownRuntime)+2 { // + registry.go and validate.go
		t.Fatalf("expected %d embedded template files, got %d: %v", len(knownRuntime)+2, len(found), found)
	}

	for _, pkgs := range [][]string{nil, {"example.com/app/svc", "example.com/app/store"}} {
		src := renderPlanGenFile("/tmp/plan.json", pkgs)
		if _, err := parser.ParseFile(token.NewFileSet(), "plan_gen_test.go", src, parser.AllErrors); err != nil {
			t.Errorf("renderPlanGenFile(%v) parse error: %v\n%s", pkgs, err, src)
		}
		formatted, err := format.Source(src)
		if err != nil {
			t.Errorf("renderPlanGenFile(%v) gofmt failed: %v", pkgs, err)
		} else if !bytes.Equal(src, formatted) {
			t.Errorf("renderPlanGenFile(%v) not gofmt-formatted:\ngot:\n%s\nwant:\n%s", pkgs, src, formatted)
		}
	}
}

// TestEmbeddedTemplatesCompile verifies both SQLite and Postgres rendered harness runtimes
// type-check and compile cleanly under go test -overlay (without requiring a Postgres server),
// and checks that a panicking race pair returns ok=false.
func TestEmbeddedTemplatesCompile(t *testing.T) {
	modRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("abs root: %v", err)
	}
	const modPath = "github.com/sh-lucas/plothole"
	for _, engine := range []string{"sqlite", "postgres"} {
		t.Run(engine, func(t *testing.T) {
			work := t.TempDir()
			regSrc, err := renderRegistryTemplate()
			if err != nil {
				t.Fatalf("renderRegistryTemplate: %v", err)
			}
			regLocal := filepath.Join(work, "registry.go")
			if err := os.WriteFile(regLocal, regSrc, 0o644); err != nil {
				t.Fatalf("write registry.go: %v", err)
			}
			regDir := filepath.Join(modRoot, "zzplothole")
			overlay := map[string]string{
				filepath.Join(regDir, "registry.go"): regLocal,
			}
			written, err := writeRuntimeFiles(filepath.Join(work, "run"), modPath, engine)
			if err != nil {
				t.Fatalf("writeRuntimeFiles(%s): %v", engine, err)
			}
			for name, local := range written {
				overlay[filepath.Join(regDir, "run", name)] = local
			}
			planGenLocal := filepath.Join(work, "run", "plan_gen_test.go")
			if err := os.WriteFile(planGenLocal, renderPlanGenFile(filepath.Join(work, "plan.json"), nil), 0o644); err != nil {
				t.Fatalf("write plan_gen_test.go: %v", err)
			}
			overlay[filepath.Join(regDir, "run", "plan_gen_test.go")] = planGenLocal
			// Add a tiny unit test inside the overlaid run package verifying panic handling in plotholeInvokePair.
			panicTest := []byte(`package run

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	zzplothole "github.com/sh-lucas/plothole/zzplothole"
)

func TestPlotholeInvokePairPanicReturnsNotOK(t *testing.T) {
	zzplothole.Register("panic.Entry", func(ctx context.Context, db *sql.DB, pg any, args []json.RawMessage) error {
		panic("boom")
	})
	errStr, ok := plotholeInvokePair(context.Background(), 1000, plotholeAction{Entry: "panic.Entry"}, nil, nil, nil)
	if ok {
		t.Fatalf("expected ok=false on panic, got ok=true (err=%q)", errStr)
	}
	if !strings.Contains(errStr, "boom") {
		t.Fatalf("expected panic text in errStr, got %q", errStr)
	}
}

func TestPlotholeRemember(t *testing.T) {
	calls := 0
	hash := func(pw []byte, cost int) ([]byte, error) {
		calls++
		if cost > 9 {
			return nil, errors.New("cost")
		}
		return append([]byte{byte(calls)}, pw...), nil
	}
	a, err := zzplothole.Remember(hash)([]byte("x"), 1)
	if err != nil {
		t.Fatal(err)
	}
	a[1] = '!' // the caller owns what it got
	b, _ := zzplothole.Remember(hash)([]byte("x"), 1)
	if calls != 1 || string(b) != "\x01x" {
		t.Fatalf("second answer %q after %d calls", b, calls)
	}
	if c, _ := zzplothole.Remember(hash)([]byte("y"), 1); string(c) != "\x02y" {
		t.Fatalf("another password got %q", c)
	}
	if _, err := zzplothole.Remember(hash)([]byte("x"), 10); err == nil {
		t.Fatal("lost the error")
	}
}
`)
			panicLocal := filepath.Join(work, "panic_check_test.go")
			if err := os.WriteFile(panicLocal, panicTest, 0o644); err != nil {
				t.Fatalf("write panic_check_test.go: %v", err)
			}
			overlay[filepath.Join(regDir, "run", "panic_check_test.go")] = panicLocal

			ovBytes, err := json.Marshal(map[string]any{"Replace": overlay})
			if err != nil {
				t.Fatalf("marshal overlay: %v", err)
			}
			ovPath := filepath.Join(work, "overlay.json")
			if err := os.WriteFile(ovPath, ovBytes, 0o644); err != nil {
				t.Fatalf("write overlay.json: %v", err)
			}
			bin := filepath.Join(work, "run.test")
			buildCmd := exec.Command("go", "test", "-c", "-vet=off", "-overlay="+ovPath, "-o", bin, "./zzplothole/run")
			buildCmd.Dir = modRoot
			if out, err := buildCmd.CombinedOutput(); err != nil {
				t.Fatalf("rendered %s runtime compile failed: %v\n%s", engine, err, out)
			}
			runCmd := exec.Command(bin, "-test.run", "^TestPlothole(InvokePairPanicReturnsNotOK|Remember)$")
			if out, err := runCmd.CombinedOutput(); err != nil {
				t.Fatalf("rendered %s runtime panic test failed: %v\n%s", engine, err, out)
			}
		})
	}
}
