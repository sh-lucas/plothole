package plothole

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func parseSpecText(t *testing.T, src string) (*Spec, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "inv.sql")
	if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	return ParseSpec(p)
}

func TestParseSpecDirectiveAfterBlankLine(t *testing.T) {
	spec, err := parseSpecText(t, `
-- name: rule
-- Its doc.

-- a remark that is not the doc
SELECT id FROM job;

-- cover: seen
-- Its doc.

-- for: rule

SELECT id FROM job;

-- leaves: open_job

-- by: Service.Finish
SELECT id FROM job

-- by: this is inside the statement already
WHERE status = 'open';
`)
	if err != nil {
		t.Fatal(err)
	}
	if i := spec.Invariants[0]; i.Doc != "Its doc." || i.SQL != "SELECT id FROM job" {
		t.Errorf("invariant = %+v", i)
	}
	if c := spec.Covers[0]; !slices.Equal(c.For, []string{"rule"}) || c.Doc != "Its doc." {
		t.Errorf("cover = %+v", c)
	}
	if l := spec.Leaves[0]; !slices.Equal(l.By, []string{"Service.Finish"}) {
		t.Errorf("leaves = %+v", l)
	}
}

func TestParseSpecRuleNames(t *testing.T) {
	const q = "\nSELECT id FROM job;\n"
	for src, want := range map[string]string{
		"-- name: a" + q + "-- name: b" + q + "-- name: a" + q: `duplicate -- name: "a"`,
		"-- name: a|0" + q:                      `"a|0": a name cannot have`,
		"-- name: a,b" + q:                      `"a,b": a name cannot have`,
		"-- name: a" + q + "-- cover: c|d" + q:  `"c|d": a name cannot have`,
		"-- name: a" + q + "-- leaves: c,d" + q: `"c,d": a name cannot have`,
	} {
		if _, err := parseSpecText(t, src); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", src, err, want)
		}
	}
	// text after the name was always allowed
	if spec, err := parseSpecText(t, "-- name: a one, two | three"+q); err != nil || spec.Invariants[0].Name != "a" {
		t.Errorf("text after the name: %v", err)
	}
}
