package plothole

import (
	"bytes"
	"strings"
	"testing"
)

func TestFormatMarkdown(t *testing.T) {
	r := &Report{
		Failed: true, FailReasons: []string{"reachable: paid"},
		Violations: []ReportViolation{{Invariant: "paid", Reachable: true, By: []ReportViolationBy{{Entry: "svc.Pay", Examples: []ReportExample{
			{Reachable: true, Seed: "i0", Trace: []string{"a()", "b()"}, Call: "svc.Pay", Args: `["long"]`},
			{Reachable: true, Seed: "i0", Trace: []string{"a()"}, Call: "svc.Pay", Args: "[\"x|y ``` z\"]"},
			{Reachable: false, Seed: "s1", Call: "svc.Pay", Args: `["legal"]`},
		}}}}, {Invariant: "legal", By: []ReportViolationBy{{Entry: "svc.Pay", Examples: []ReportExample{{Seed: "s1", Call: "svc.Pay"}}}}}},
		Unjudged: []ReportUnjudged{{"a`b", "near \"<x>\" a\\|b"}},
		Holds:    []ReportHold{{Invariant: "sum", Strength: "weak", ReachableEntries: 1, WriterEntries: 2}},
		Covers:   []ReportCover{{Name: "done"}},
		Leaves:   []ReportLeave{{Name: "can|close", Kind: "stuck", Rows: []string{"1"}}},
		Unwired:  []ReportUnwired{{Entry: "svc.New", Reason: "needs <T>"}},
	}
	var b bytes.Buffer
	if err := FormatMarkdown(&b, r); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{
		"## plothole ❌ failed: reachable: paid\n",
		"| VIOLATED (reachable) | <code>paid</code> | svc.Pay (2 steps) |", // the shortest reachable example
		"| HOLDS (weak) | <code>sum</code> | 1 of 2 writers completed from reachable states |",
		"| UNCOVERED | <code>done</code> |",
		"| STUCK | <code>can&#124;close</code> |",
		"| NOT CHECKED | <code>a&#96;b</code> | its query failed: near &#34;&lt;x&gt;&#34; a&#92;&#124;b |",
		"reach: none found (legal pre-state s1)",
		"needs &lt;T&gt;",
		"x|y ''' z",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if n := strings.Count(out, "```"); n != 2*strings.Count(out, "<details>") {
		t.Errorf("%d code fences: text from the target closed one:\n%s", n, out)
	}
	b.Reset()
	if err := FormatMarkdown(&b, &Report{}); err != nil || !strings.Contains(b.String(), "✅ passed") {
		t.Errorf("clean report: %v\n%s", err, b.String())
	}
}
