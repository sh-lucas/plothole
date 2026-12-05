package plothole

import (
	"bufio"
	"fmt"
	"os"
	"strings"
)

// Invariant is a violation query: the invariant holds iff it returns no rows.
type Invariant struct {
	Name string
	Doc  string
	SQL  string
	Refs *SQLRefs
}

// ParseInvariants reads `-- name: X` blocks; comment lines right after the name are the doc.
func ParseInvariants(path string) ([]*Invariant, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []*Invariant
	var cur *Invariant
	var body []string
	flush := func() {
		if cur == nil {
			return
		}
		cur.SQL = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(strings.Join(body, "\n")), ";"))
		cur.Refs = Refs(cur.SQL)
		if cur.SQL != "" {
			out = append(out, cur)
		}
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "-- name:") {
			flush()
			fields := strings.Fields(strings.TrimPrefix(t, "-- name:"))
			if len(fields) == 0 {
				return nil, fmt.Errorf("%s: empty -- name: header", path)
			}
			cur = &Invariant{Name: fields[0]}
			body = nil
			continue
		}
		if cur == nil {
			continue
		}
		if strings.HasPrefix(t, "--") && len(body) == 0 {
			cur.Doc = strings.TrimSpace(cur.Doc + " " + strings.TrimSpace(strings.TrimPrefix(t, "--")))
			continue
		}
		body = append(body, line)
	}
	flush()
	if len(out) == 0 {
		return nil, fmt.Errorf("%s: no `-- name:` blocks", path)
	}
	return out, sc.Err()
}
