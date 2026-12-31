package plothole

import (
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
	// Promise: the query of a `-- leaves:` block. Its tables are part of the state, but its rows
	// are legal.
	Promise bool
}

// Cover is a reachability milestone query: covered iff some valid reachable state returns >= 1 row.
type Cover struct {
	Name string
	Doc  string
	SQL  string
	For  []string // optional explicit target invariant names (or "*" for all)
	Refs *SQLRefs
}

// Leave is a promise that nothing gets stuck: each row the query returns, in any state the code
// reaches, can be made to leave the result by one successful call.
type Leave struct {
	Name string
	Doc  string
	SQL  string
	By   []string // entrypoints that must be able to do it; any of them is enough. Empty: any entrypoint
	Refs *SQLRefs
}

// Spec is what an invariants file declares.
type Spec struct {
	Invariants []*Invariant
	Covers     []*Cover
	Leaves     []*Leave
}

// ParseInvariants reads `-- name: X` blocks; comment lines right after the name are the doc.
func ParseInvariants(path string) ([]*Invariant, error) {
	spec, err := ParseSpec(path)
	if err != nil {
		return nil, err
	}
	return spec.Invariants, nil
}

// ParseSpec reads the `-- name: X` (invariants), `-- cover: Y` (states the search must reach) and
// `-- leaves: Z` (rows that must not get stuck) blocks of path. Comment lines right after a header
// are its doc, except `-- for: invariant, ...` in a cover and `-- by: entrypoint, ...` in a leaves,
// which may also come after a blank line.
func ParseSpec(path string) (*Spec, error) {
	src, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	type block struct {
		kind, name, doc string
		list            []string // for, by
		body            []string
		gap             bool // a blank line followed the header: later comments are not its doc
	}
	var blocks []*block
	var cur *block
	for _, line := range strings.Split(strings.ReplaceAll(string(src), "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(line)
		header := ""
		for _, k := range []string{"name", "cover", "leaves"} {
			if strings.HasPrefix(t, "-- "+k+":") {
				header = k
			}
		}
		if header != "" {
			fields := strings.Fields(strings.TrimPrefix(t, "-- "+header+":"))
			if len(fields) == 0 {
				return nil, fmt.Errorf("%s: empty -- %s: header", path, header)
			}
			// -only and the directives separate names with commas; "|" is reserved for reports
			if strings.ContainsAny(fields[0], "|,") {
				return nil, fmt.Errorf("%s: -- %s: %q: a name cannot have \"|\" or \",\"", path, header, fields[0])
			}
			cur = &block{kind: header, name: fields[0]}
			blocks = append(blocks, cur)
			continue
		}
		if cur == nil {
			continue
		}
		if t == "" && len(cur.body) == 0 {
			cur.gap = true
			continue
		}
		if strings.HasPrefix(t, "--") && len(cur.body) == 0 {
			directive := map[string]string{"cover": "-- for:", "leaves": "-- by:"}[cur.kind]
			if directive != "" && strings.HasPrefix(t, directive) {
				n := len(cur.list)
				for _, part := range strings.Split(strings.TrimPrefix(t, directive), ",") {
					if p := strings.TrimSpace(part); p != "" {
						cur.list = append(cur.list, p)
					}
				}
				if len(cur.list) == n {
					return nil, fmt.Errorf("%s: %s %q: empty %s directive", path, cur.kind, cur.name, directive)
				}
				continue
			}
			if cur.gap {
				continue
			}
			cur.doc = strings.TrimSpace(cur.doc + " " + strings.TrimSpace(strings.TrimPrefix(t, "--")))
			continue
		}
		cur.body = append(cur.body, line)
	}
	spec := &Spec{}
	kindOf := map[string]string{}
	for _, b := range blocks {
		sql := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(strings.Join(b.body, "\n")), ";"))
		if b.kind == "name" {
			if sql != "" {
				if kindOf[b.name] == "invariant" {
					return nil, fmt.Errorf("%s: duplicate -- name: %q", path, b.name)
				}
				spec.Invariants = append(spec.Invariants, &Invariant{Name: b.name, Doc: b.doc, SQL: sql, Refs: Refs(sql)})
				kindOf[b.name] = "invariant"
			}
			continue
		}
		if sql == "" {
			return nil, fmt.Errorf("%s: %s %q has empty SQL", path, b.kind, b.name)
		}
		refs := Refs(sql)
		if len(refs.Pre) > 0 {
			return nil, fmt.Errorf("%s: %s %q cannot reference pre.* tables (it is about one state, not a transition)", path, b.kind, b.name)
		}
		if kindOf[b.name] == b.kind {
			return nil, fmt.Errorf("%s: duplicate -- %s: %q", path, b.kind, b.name)
		}
		if b.kind == "cover" {
			spec.Covers = append(spec.Covers, &Cover{Name: b.name, Doc: b.doc, SQL: sql, For: b.list, Refs: refs})
		} else {
			spec.Leaves = append(spec.Leaves, &Leave{Name: b.name, Doc: b.doc, SQL: sql, By: b.list, Refs: refs})
		}
		if kindOf[b.name] == "" {
			kindOf[b.name] = b.kind
		}
	}
	if len(spec.Invariants)+len(spec.Leaves) == 0 {
		return nil, fmt.Errorf("%s: no `-- name:` or `-- leaves:` blocks", path)
	}
	for _, b := range blocks {
		if b.kind != "name" && kindOf[b.name] != b.kind {
			return nil, fmt.Errorf("%s: %s %q conflicts with %s of the same name", path, b.kind, b.name, kindOf[b.name])
		}
	}
	for _, c := range spec.Covers {
		for _, target := range c.For {
			if target != "*" && kindOf[target] != "invariant" {
				return nil, fmt.Errorf("%s: cover %q references unknown invariant %q in -- for:", path, c.Name, target)
			}
		}
	}
	return spec, nil
}
