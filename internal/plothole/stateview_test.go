package plothole

import (
	"strings"
	"testing"
)

// In a state with many rows, only the tables that changed are printed; the rest are named.
func TestStateViewLeavesOutUntouchedTables(t *testing.T) {
	pre := []string{"a(x=1×1)", "a(x=2×1)", "b(x=1×1)", "c(x=1×1)", "d(x=1×1)", "e(x=1×1)", "job(status=open×1)"}
	post := append(append([]string{}, pre[:6]...), "job(status=done×1)")
	p, q := stateView(pre, post, map[string]map[string]bool{"job": {"status": true}, "a": {"x": true}})
	if p != "job(status=open×1) [the same before and after: a, b, c, d, e]" || q != "job(*status=done×1)" {
		t.Errorf("pre %q\npost %q", p, q)
	}
	p, _ = stateView(pre[4:], post[4:], nil)
	if !strings.HasPrefix(p, "d(") || strings.Contains(p, "same") {
		t.Errorf("a small state is printed whole: %q", p)
	}
}
