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

// Cover is a reachability milestone query: covered iff some valid reachable state returns >= 1 row.
type Cover struct {
	Name string
	Doc  string
	SQL  string
	For  []string // optional explicit target invariant names (or "*" for all)
	Refs *SQLRefs
}

// ParseInvariants reads `-- name: X` blocks; comment lines right after the name are the doc.
func ParseInvariants(path string) ([]*Invariant, error) {
	invs, _, err := ParseSpec(path)
	return invs, err
}

// ParseSpec reads both `-- name: X` (invariants) and `-- cover: Y` (reachability milestones)
// blocks from path. Comment lines immediately following a header become Doc, except `-- for:`
// inside a `-- cover:` block which lists target invariant names (or `*`).
func ParseSpec(path string) ([]*Invariant, []*Cover, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()

	var invs []*Invariant
	var covers []*Cover
	coverSeen := map[string]bool{}

	var curInv *Invariant
	var curCover *Cover
	var body []string

	flush := func() error {
		if curInv != nil {
			curInv.SQL = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(strings.Join(body, "\n")), ";"))
			curInv.Refs = Refs(curInv.SQL)
			if curInv.SQL != "" {
				invs = append(invs, curInv)
			}
			curInv = nil
			body = nil
			return nil
		}
		if curCover != nil {
			curCover.SQL = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(strings.Join(body, "\n")), ";"))
			if curCover.SQL == "" {
				return fmt.Errorf("%s: cover %q has empty SQL", path, curCover.Name)
			}
			curCover.Refs = Refs(curCover.SQL)
			if len(curCover.Refs.Pre) > 0 {
				return fmt.Errorf("%s: cover %q cannot reference pre.* tables (cover evaluates a valid reachable state, not a transition)", path, curCover.Name)
			}
			covers = append(covers, curCover)
			curCover = nil
			body = nil
		}
		return nil
	}

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "-- name:") {
			if err := flush(); err != nil {
				return nil, nil, err
			}
			fields := strings.Fields(strings.TrimPrefix(t, "-- name:"))
			if len(fields) == 0 {
				return nil, nil, fmt.Errorf("%s: empty -- name: header", path)
			}
			curInv = &Invariant{Name: fields[0]}
			body = nil
			continue
		}
		if strings.HasPrefix(t, "-- cover:") {
			if err := flush(); err != nil {
				return nil, nil, err
			}
			fields := strings.Fields(strings.TrimPrefix(t, "-- cover:"))
			if len(fields) == 0 {
				return nil, nil, fmt.Errorf("%s: empty -- cover: header", path)
			}
			name := fields[0]
			if coverSeen[name] {
				return nil, nil, fmt.Errorf("%s: duplicate -- cover: %q", path, name)
			}
			coverSeen[name] = true
			curCover = &Cover{Name: name}
			body = nil
			continue
		}
		if curInv == nil && curCover == nil {
			continue
		}
		if strings.HasPrefix(t, "--") && len(body) == 0 {
			if curCover != nil && strings.HasPrefix(t, "-- for:") {
				raw := strings.TrimSpace(strings.TrimPrefix(t, "-- for:"))
				var targets []string
				for _, part := range strings.Split(raw, ",") {
					p := strings.TrimSpace(part)
					if p != "" {
						targets = append(targets, p)
					}
				}
				if len(targets) == 0 {
					return nil, nil, fmt.Errorf("%s: cover %q: empty -- for: directive", path, curCover.Name)
				}
				curCover.For = append(curCover.For, targets...)
				continue
			}
			docPart := strings.TrimSpace(strings.TrimPrefix(t, "--"))
			if curInv != nil {
				curInv.Doc = strings.TrimSpace(curInv.Doc + " " + docPart)
			} else {
				curCover.Doc = strings.TrimSpace(curCover.Doc + " " + docPart)
			}
			continue
		}
		body = append(body, line)
	}
	if err := sc.Err(); err != nil {
		return nil, nil, err
	}
	if err := flush(); err != nil {
		return nil, nil, err
	}
	if len(invs) == 0 {
		return nil, nil, fmt.Errorf("%s: no `-- name:` blocks", path)
	}
	invNames := make(map[string]bool, len(invs))
	for _, inv := range invs {
		invNames[inv.Name] = true
	}
	for _, c := range covers {
		if invNames[c.Name] {
			return nil, nil, fmt.Errorf("%s: cover %q conflicts with invariant of the same name", path, c.Name)
		}
		for _, target := range c.For {
			if target != "*" && !invNames[target] {
				return nil, nil, fmt.Errorf("%s: cover %q references unknown invariant %q in -- for:", path, c.Name, target)
			}
		}
	}
	return invs, covers, nil
}
