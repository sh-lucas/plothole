package plothole

import (
	"encoding/json"
	"sort"
	"strings"
)

// Argument correlation.
//
// Ids are generated one by one: RequisicaoID -> requisicao.id, PedidoID -> pedido.id,
// InstaladorID -> instalador.id, each at row 0 or 1. An entrypoint that looks the
// three up together (WHERE id = ? AND pedido_id = ? AND instalador_id = ?) only runs
// when they come from the same requisicao row, and the generator varies one position
// at a time, so the matching triple is rarely proposed once that row is not the first.
//
// A link table fixes that: a table the entrypoint reads or writes with a column for
// each of those ids (its own key, or a foreign key to the id's table). The correlated
// variant resolves every covered id from one row of the link table, its first and its
// last (the most recent row is usually the live one: the offer still pending, the
// requisition not yet expired).

// idSlot is a $id placeholder inside a generated argument tuple.
type idSlot struct {
	path []any // tuple position (int), then map keys (string)
	name string
	tab  string
	col  string
}

// collectIDSlots finds the $id placeholders of a tuple outside slices (the elements of
// a slice are a batch over one table, not ids that must agree with each other).
func collectIDSlots(tuple []any, names []string) []idSlot {
	var out []idSlot
	var walk func(v any, path []any, name string)
	walk = func(v any, path []any, name string) {
		m, ok := v.(map[string]any)
		if !ok {
			return
		}
		if tab, ok := m["$id"].(string); ok {
			col, _ := m["col"].(string)
			out = append(out, idSlot{path: append([]any(nil), path...), name: name, tab: tab, col: col})
			return
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			walk(m[k], append(path, k), k)
		}
	}
	for i, v := range tuple {
		n := ""
		if i < len(names) {
			n = names[i]
		}
		walk(v, []any{i}, n)
	}
	return out
}

// linkCol returns the column of link table l that holds slot s's id: the id's own column
// when l is the id's table, else the single foreign key from l to it (disambiguated by
// the parameter name when l references that table more than once).
func linkCol(l *Table, s idSlot) (string, bool) {
	if l.Name == s.tab {
		if l.ByName[s.col] != nil {
			return s.col, true
		}
		return "", false
	}
	var cands []string
	for _, c := range l.Columns {
		if c.FKTable == s.tab && c.FKColumn == s.col {
			cands = append(cands, c.Name)
		}
	}
	if len(cands) == 1 {
		return cands[0], true
	}
	sn := snake(s.name)
	for _, c := range cands {
		if c == sn {
			return c, true
		}
	}
	return "", false
}

type linkChoice struct {
	table string
	cols  map[int]string // slot index -> link column
}

// links returns the link tables for slots, best first: tables the entry touches that hold
// at least two of the ids, by how many they hold. At most two, so a second relation (an
// offer and the assignment it became, say) is tried too.
func (ig *inputGen) links(slots []idSlot) []linkChoice {
	if ig.schema == nil || ig.entry == nil || len(slots) < 2 {
		return nil
	}
	touched := map[string]bool{}
	for _, t := range ig.entry.ReadTableList() {
		touched[t] = true
	}
	for _, t := range ig.entry.WriteTableList() {
		touched[t] = true
	}
	var out []linkChoice
	for _, name := range ig.schema.Order {
		l := ig.schema.Tables[name]
		if l == nil || l.View || !touched[name] {
			continue
		}
		cols := map[int]string{}
		used := map[string]bool{}
		for i, s := range slots {
			if c, ok := linkCol(l, s); ok && !used[c] {
				used[c] = true
				cols[i] = c
			}
		}
		if len(cols) >= 2 {
			out = append(out, linkChoice{table: name, cols: cols})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return len(out[i].cols) > len(out[j].cols) })
	if len(out) > 2 {
		out = out[:2]
	}
	return out
}

func deepCopyJSON(v any) any {
	switch x := v.(type) {
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, e := range x {
			m[k] = deepCopyJSON(e)
		}
		return m
	case []any:
		s := make([]any, len(x))
		for i, e := range x {
			s[i] = deepCopyJSON(e)
		}
		return s
	}
	return v
}

func setAtPath(tuple []any, path []any, v any) {
	if len(path) == 0 {
		return
	}
	i := path[0].(int)
	if len(path) == 1 {
		tuple[i] = v
		return
	}
	cur := tuple[i]
	for _, p := range path[1 : len(path)-1] {
		m, ok := cur.(map[string]any)
		if !ok {
			return
		}
		cur = m[p.(string)]
	}
	if m, ok := cur.(map[string]any); ok {
		m[path[len(path)-1].(string)] = v
	}
}

// correlate adds, after the default tuple, one variant per link table and row (first and
// last) whose covered ids all come from that row. Duplicates are dropped and the result is
// cut to limit, so correlated variants take the place of the last single-position ones.
// ig.corrBase records how many leading entries in the returned slice are the default tuple plus
// its unique correlated variants, so withCtx can pair all of them with alternate context callers.
func (ig *inputGen) correlate(combos [][]any, names []string, limit int) [][]any {
	ig.corrBase = 0
	if len(combos) == 0 {
		return combos
	}
	slots := collectIDSlots(combos[0], names)
	links := ig.links(slots)
	if len(links) == 0 {
		return combos
	}
	var extra [][]any
	for _, lc := range links {
		for _, row := range []int{0, -1} {
			t := deepCopyJSON(any(combos[0])).([]any)
			for si, col := range lc.cols {
				setAtPath(t, slots[si].path, map[string]any{"$id": lc.table, "col": col, "i": row})
			}
			extra = append(extra, t)
		}
	}
	out := make([][]any, 0, len(combos)+len(extra))
	seen := map[string]bool{}
	add := func(c []any) {
		b, _ := json.Marshal(c)
		if !seen[string(b)] {
			seen[string(b)] = true
			out = append(out, c)
		}
	}
	add(combos[0])
	for _, c := range extra {
		add(c)
	}
	ig.corrBase = len(out)
	for _, c := range combos[1:] {
		add(c)
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
		if ig.corrBase > len(out) {
			ig.corrBase = len(out)
		}
	}
	return out
}

// pluralIDStem turns a slice parameter name like PedidoIDs / pedido_ids / IDs into the name
// of one element (PedidoID / pedido_id / ID), or "" when the name is not a list of ids.
func pluralIDStem(name string) string {
	switch {
	case strings.HasSuffix(name, "IDs"), strings.HasSuffix(name, "Ids"):
		return strings.TrimSuffix(name, "s")
	case strings.HasSuffix(strings.ToLower(name), "_ids"):
		return name[:len(name)-1]
	case strings.EqualFold(name, "ids"):
		return name[:len(name)-1]
	}
	return ""
}
