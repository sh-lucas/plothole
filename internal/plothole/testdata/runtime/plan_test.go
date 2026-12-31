package run

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

var plotholePlanFile = ""

// runHarnessPlan runs a whole check on a plan written by hand and returns what it reports.
func runHarnessPlan(t *testing.T, pl plotholePlan) (outs []plotholeOut) {
	t.Helper()
	pl.TmpDir = t.TempDir()
	pl.Out = filepath.Join(pl.TmpDir, "out.jsonl")
	b, err := json.Marshal(pl)
	if err != nil {
		t.Fatal(err)
	}
	plotholePlanFile = filepath.Join(pl.TmpDir, "plan.json")
	if err := os.WriteFile(plotholePlanFile, b, 0o644); err != nil {
		t.Fatal(err)
	}
	plotholePartial.Store(false)
	plotholePhaseEnd.Store(0)
	TestPlothole(t)
	f, err := os.Open(pl.Out)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<24)
	for sc.Scan() {
		var o plotholeOut
		if err := json.Unmarshal(sc.Bytes(), &o); err != nil {
			t.Fatal(err)
		}
		outs = append(outs, o)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return outs
}
