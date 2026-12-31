package plothole

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/types"
	"io"
	"math"
	"os"
	"os/exec"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// Argument synthesis.
//
// Static alternatives say what a type can hold, not what the code accepts: a ledger wants two
// postings on opposite sides, a currency wants three capital letters. So the harness is asked.
//
//  1. Probe: run the candidates from a few reachable states and see what each one answers.
//  2. Repair: while an entrypoint accepts nothing, change its best candidates one step at a time.
//     A change that yields an error not seen before got past (or to) another check: it becomes a
//     new base. No knowledge of the validation is needed, only that errors differ.
//  3. Boundary: from accepted arguments, take one risky step (blank text, a repeated item, the
//     same account twice, one more than the stored amount) and keep what is still accepted.
//
// The check then runs with what was learned. Nothing here judges the code: every finding still
// comes from an invariant broken by a real run.

// candidate is one argument list of an entrypoint.
type candidate struct {
	args  []any
	ctx   map[string]json.RawMessage
	label string // the change that made it, for the report
	risky bool
	base  bool  // comes from the static generator or the config
	near  []int // states where the arguments it was made from got the furthest
}

func (c *candidate) key() string {
	a, _ := json.Marshal(c.args)
	x, _ := json.Marshal(c.ctx)
	return string(a) + string(x)
}

// probeRes is what running a candidate from the probe states showed.
type probeRes struct {
	runs    int // 0: its row references could not be resolved
	ok      int // completed
	wrote   int // completed and changed rows
	noSQL   int // failed before running any statement, so the database cannot matter
	maxRan  int // most statements a failing run got through
	slow    bool
	errs    []string       // most frequent first
	ways    []string       // the different ways it completed with a write
	deep    []int          // states where it got the furthest
	deepErr string         // and what it answered there
	missing map[string]any // when nothing ran: the references no row answered, as table.column.index
	repeats bool
}

func (r probeRes) accepted() bool { return r.wrote > 0 }

type synthEntry struct {
	e        *Entry
	ig       *inputGen
	shapes   []*argShape
	payloads []map[string]json.RawMessage
	static   []*candidate
	tried    map[string]*candidate
	res      map[string]probeRes
	sigs     map[string]bool
	beam     []*candidate
	typed    *candidate // built from the shapes alone; always worth repairing
	accepted []*candidate
	ways     map[string]bool
	fresh    []*candidate // accepted, and ran a sequence of statements no earlier one did
	effect   []*candidate // the same statements as an earlier one, and wrote a value no earlier one did
	mixed    []*candidate // nothing new but the combination
	explored map[*candidate]bool
	quiet    *candidate // completed, but wrote nothing
	extras   []*candidate
	grown    map[*candidate]bool // accepted arguments already used to build states
	stuck    bool                // times out or panics on everything
	given    bool                // the config lists its arguments
}

func (s *synthEntry) add(c *candidate) *candidate {
	k := c.key()
	if s.tried[k] != nil {
		return nil
	}
	s.tried[k] = c
	return c
}

// probeFunc runs each action from the states in near and from width others, and returns a result
// per action, cumulative over the calls. grow holds newly accepted arguments, which first build
// more states.
type probeFunc func(grow, actions []planAction, near [][]int, width []int, spread int, budget time.Duration) ([]probeRes, int, error)

type synthesizer struct {
	entries []*synthEntry
	probe   probeFunc
	// refill starts probe over with one more initial state, when some table never had a row
	refill func() (bool, error)
	limit  int    // boundary variants kept per entrypoint
	slow   bool   // an engine that restores states over the network: fewer states per question
	cut    string // why learning stopped early
	until  time.Time
	keep   time.Duration // of the time until then, what the boundary step may need
	log    func(format string, args ...any)
}

const (
	synthBeam   = 4
	synthRounds = 30
	synthAgain  = 6 // the same, after a refill
	synthPerEnt = 40
	synthWays   = 5  // rounds that look for new ways
	synthFresh  = 12 // argument lists kept because they work in a new way, per entrypoint
)

func newSynthEntry(ig *inputGen, e *Entry, static []actionInput, payloads []map[string]json.RawMessage) *synthEntry {
	s := &synthEntry{e: e, ig: ig, payloads: payloads, tried: map[string]*candidate{}, res: map[string]probeRes{}, sigs: map[string]bool{}, ways: map[string]bool{}, explored: map[*candidate]bool{}, grown: map[*candidate]bool{}}
	s.shapes = ig.entryShapes(e)
	for _, a := range static {
		c := &candidate{ctx: a.Ctx, base: true}
		for _, raw := range a.Args {
			c.args = append(c.args, decodeNumber(raw))
		}
		if s.add(c) != nil {
			s.static = append(s.static, c)
		}
	}
	clock := 0
	def := &candidate{label: "typed default"}
	for _, sh := range s.shapes {
		def.args = append(def.args, sh.good(ig, 0, &clock))
	}
	if len(payloads) > 0 {
		def.ctx = payloads[0]
	}
	if s.add(def) != nil {
		s.static = append(s.static, def)
		s.typed = def
	}
	return s
}

func decodeNumber(raw json.RawMessage) any {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return nil
	}
	return v
}

func sameJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

// entryShapes returns one shape per argument the harness passes, as actions() orders them.
func (ig *inputGen) entryShapes(e *Entry) []*argShape {
	if e.HTTP != nil {
		path := &argShape{kind: "struct", name: "path"}
		for _, p := range e.HTTP.PathParams {
			f := ig.shape(nil, p, "", types.Typ[types.String], true, 1)
			if vs := ig.inferHTTPPathParam(p); len(vs) > 0 {
				if ref, ok := vs[0].(map[string]any); ok && ref["$id"] != nil {
					f = &argShape{kind: "id", tab: fmt.Sprint(ref["$id"]), col: fmt.Sprint(ref["col"])}
				}
			}
			if cs := e.HTTP.PathConsts[p]; len(cs) > 0 {
				f = &argShape{kind: "enum"}
				for _, c := range cs {
					f.vals = append(f.vals, c)
				}
			}
			f.name = p
			path.fields = append(path.fields, f)
		}
		query := &argShape{kind: "struct", name: "query"}
		for _, q := range e.HTTP.QueryParams {
			f := ig.shape(nil, q, "", types.Typ[types.String], true, 1)
			f.name = q
			f.optional = true
			query.fields = append(query.fields, f)
		}
		body := &argShape{kind: "opaque", name: "body"}
		if e.HTTP.BodyType != nil {
			body = ig.shape(nil, "body", "", e.HTTP.BodyType, true, 1)
		}
		return []*argShape{path, query, body}
	}
	var out []*argShape
	sig := e.Method.Type().(*types.Signature)
	for i := 0; i < sig.Params().Len(); i++ {
		p := sig.Params().At(i)
		if i == 0 && isContext(p.Type()) {
			continue
		}
		if e.Recv == nil && isPkgFuncDBParam(p.Type(), ig.genNamed, ig.sqlDBT, ig.pgxPoolT) {
			continue
		}
		out = append(out, ig.shape(nil, p.Name(), "", p.Type(), false, 0))
	}
	return out
}

// spot is one place inside an argument list.
type spot struct {
	sh    *argShape
	v     any
	path  []any // argument index, then map keys and slice indexes
	label string
}

func spots(shapes []*argShape, args []any) []spot {
	var out []spot
	var walk func(sh *argShape, v any, path []any, label string)
	walk = func(sh *argShape, v any, path []any, label string) {
		out = append(out, spot{sh, v, append([]any(nil), path...), label})
		switch sh.kind {
		case "struct":
			m, ok := v.(map[string]any)
			if !ok || m["$id"] != nil {
				return
			}
			for _, f := range sh.fields {
				l := f.name
				if label != "" {
					l = label + "." + f.name
				}
				fv, present := m[f.name]
				if !present && !f.optional {
					continue
				}
				walk(f, fv, append(path, f.name), l)
			}
		case "slice":
			if s, ok := v.([]any); ok {
				for i, e := range s {
					if i < 3 {
						walk(sh.elem, e, append(path, i), fmt.Sprintf("%s[%d]", label, i))
					}
				}
			}
		}
	}
	for i, sh := range shapes {
		if i >= len(args) {
			break
		}
		l := sh.name
		if sh.kind == "struct" && len(shapes) == 1 || l == "path" || l == "query" || l == "body" {
			l = ""
		}
		walk(sh, args[i], []any{i}, l)
	}
	return out
}

// withPath returns a copy of args with the value at path replaced.
func withPath(args []any, path []any, v any) []any {
	var set func(cur any, path []any) any
	set = func(cur any, path []any) any {
		if len(path) == 0 {
			return v
		}
		switch c := cur.(type) {
		case map[string]any:
			m := make(map[string]any, len(c)+1)
			for k, e := range c {
				m[k] = e
			}
			m[path[0].(string)] = set(c[path[0].(string)], path[1:])
			return m
		case []any:
			s := append([]any(nil), c...)
			if i := path[0].(int); i < len(s) {
				s[i] = set(s[i], path[1:])
			}
			return s
		}
		return cur
	}
	return set(any(args), path).([]any)
}

// mutations returns the argument lists one step away from c, risky or not, best first: changes to
// what the last error mentions, then one per place in turn.
func (s *synthEntry) mutations(c *candidate, risky bool, errText string, limit int) []*candidate {
	words := errorWords(errText)
	all := spots(s.shapes, c.args)
	low := strings.ToLower(errText)
	type group struct {
		hot  bool
		list []*candidate
	}
	var groups []*group
	mk := func(args []any, label string, isRisky bool) *candidate {
		return &candidate{args: args, ctx: c.ctx, label: joinLabel(c, label), risky: isRisky}
	}
	broadcast := map[string]bool{}
	shown := slices.ContainsFunc(words, func(w string) bool { return strings.Contains(w, "/") })
	for _, sp := range all {
		if sp.sh.kind == "struct" && !sp.sh.optional {
			continue
		}
		g := &group{hot: mentioned(low, sp.sh.name) || sp.sh.kind != "struct" && sp.sh.names(low) || shown && sp.sh.kind == "string"}
		star, paths := siblings(all, sp)
		steps := sp.sh.steps(s.ig, sp.v, words)
		if g.hot && sp.sh.kind == "slice" { // "photo missing: front": first what brings a front photo in
			has := textsIn(sp.v, nil)
			brings := func(v variant) bool {
				return slices.ContainsFunc(textsIn(v.v, nil), func(t string) bool {
					return len(t) > 3 && strings.Contains(low, strings.ToLower(t)) && !slices.Contains(has, t)
				})
			}
			sort.SliceStable(steps, func(i, j int) bool { return brings(steps[i]) && !brings(steps[j]) })
		}
		for _, v := range steps {
			if v.risky && !risky {
				continue
			}
			g.list = append(g.list, mk(withPath(c.args, sp.path, v.v), sp.label+v.what, v.risky))
			if len(paths) > 1 && !broadcast[star+v.what] {
				broadcast[star+v.what] = true
				args := c.args
				for _, p := range paths {
					args = withPath(args, p, v.v)
				}
				g.list = append(g.list, mk(args, star+v.what, v.risky))
			}
		}
		if len(g.list) > 0 {
			groups = append(groups, g)
		}
	}
	// a foreign key violation names its constraint, and the constraint names the table the id
	// should have come from
	if tab, col, ok := s.ig.schema.fkNamedIn(errText); ok {
		g := &group{hot: true}
		for _, sp := range all {
			if sp.sh.kind != "id" || sp.sh.wrap != "" && sp.v == nil {
				continue
			}
			fits := sp.sh.tab == tab
			for _, t := range sp.sh.targets {
				fits = fits || t.tab == tab
			}
			if !fits {
				continue
			}
			for _, i := range []int{0, 1} {
				ref := map[string]any{"$id": tab, "col": col, "i": i}
				if !sameJSON(ref, sp.v) {
					g.list = append(g.list, mk(withPath(c.args, sp.path, sp.sh.wrapped(ref)), sp.label+" = "+refText(ref), false))
				}
			}
		}
		groups = append([]*group{g}, groups...)
	}
	// relations between places: the same row twice, an end before its start
	rel := &group{hot: risky}
	for i, a := range all {
		for _, b := range all[i+1:] {
			if risky && isRef(a.v) && isRef(b.v) && a.sh.tab != "" && a.sh.tab == b.sh.tab && a.sh.col == b.sh.col && !sameJSON(a.v, b.v) {
				rel.list = append(rel.list, mk(withPath(c.args, b.path, a.v), b.label+" same as "+a.label, true))
			}
			if a.sh.kind == "time" && b.sh.kind == "time" && a.v != nil && b.v != nil && sameParent(a.path, b.path) {
				rel.list = append(rel.list, mk(withPath(withPath(c.args, a.path, b.v), b.path, a.v), a.label+" and "+b.label+" swapped", true))
				if risky {
					rel.list = append(rel.list, mk(withPath(c.args, b.path, a.v), b.label+" equal to "+a.label, true))
				}
			}
		}
	}
	if len(rel.list) > 0 {
		groups = append(groups, rel)
	}
	if len(s.payloads) > 1 {
		g := &group{hot: strings.Contains(low, "forbid") || strings.Contains(low, "permis") || strings.Contains(low, "autoriz") || strings.Contains(low, "403") || strings.Contains(low, "401")}
		for _, p := range s.payloads {
			g.list = append(g.list, &candidate{args: c.args, ctx: p, label: joinLabel(c, "as "+formatCtx(p))})
		}
		groups = append(groups, g)
	}
	sort.SliceStable(groups, func(i, j int) bool { return groups[i].hot && !groups[j].hot })
	var out []*candidate
	for round := 0; len(out) < limit; round++ {
		more := false
		for _, g := range groups {
			n := 1
			if g.hot {
				n = 4
			}
			for k := round * n; k < (round+1)*n && k < len(g.list); k++ {
				more = true
				if len(out) < limit && s.add(g.list[k]) != nil {
					out = append(out, g.list[k])
				}
			}
		}
		if !more {
			break
		}
	}
	return out
}

// withoutRefs replaces the references no row answers: with nothing, then with a made-up value.
// What creates the first row of a table often mentions that table (an order's own number, an
// optional parent), and would wait forever for a row only it can create.
func (s *synthEntry) withoutRefs(c *candidate, missing map[string]any) []*candidate {
	if len(missing) == 0 {
		return nil
	}
	empty, made := c.args, c.args
	var labels []string
	for i, sp := range spots(s.shapes, c.args) {
		m, ok := sp.v.(map[string]any)
		if !ok || missing[fmt.Sprintf("%v.%v.%v", m["$id"], m["col"], m["i"])] == nil {
			continue
		}
		var zero, some any = "", fmt.Sprintf("new%d", i+1)
		if t := s.ig.schema.Tables[fmt.Sprint(m["$id"])]; t != nil {
			if col := t.ByName[fmt.Sprint(m["col"])]; col != nil && col.IsNumeric() {
				zero, some = json.Number("0"), json.Number("1")
			} else if col != nil && col.IsUUID() {
				some = fmt.Sprintf("00000000-9999-4000-8000-%012d", i+1)
			}
		}
		if sp.sh.optional {
			zero = nil
		} else if sp.sh.wrap != "" {
			zero = sp.sh.wrappedNil()
		}
		empty, made = withPath(empty, sp.path, zero), withPath(made, sp.path, sp.sh.wrapped(some))
		labels = append(labels, sp.label)
	}
	var out []*candidate
	if len(labels) > 0 {
		for _, v := range []*candidate{
			{args: empty, ctx: c.ctx, label: joinLabel(c, "no "+strings.Join(labels, ", "))},
			{args: made, ctx: c.ctx, label: joinLabel(c, "made-up "+strings.Join(labels, ", "))},
		} {
			if s.add(v) != nil {
				out = append(out, v)
			}
		}
	}
	return out
}

// textsIn lists the texts inside v.
func textsIn(v any, out []string) []string {
	switch v := v.(type) {
	case string:
		return append(out, v)
	case []any:
		for _, e := range v {
			out = textsIn(e, out)
		}
	case map[string]any:
		if v["$id"] == nil {
			for _, e := range v {
				out = textsIn(e, out)
			}
		}
	}
	return out
}

func joinLabel(c *candidate, l string) string {
	if c.label == "" || c.label == "typed default" {
		return strings.TrimSpace(l)
	}
	return c.label + ", " + strings.TrimSpace(l)
}

func isRef(v any) bool {
	m, ok := v.(map[string]any)
	return ok && m["$id"] != nil
}

func sameParent(a, b []any) bool {
	return len(a) == len(b) && reflect.DeepEqual(a[:len(a)-1], b[:len(b)-1])
}

// siblings returns the paths equal to sp's when slice indexes are ignored.
func siblings(all []spot, sp spot) (string, [][]any) {
	star := reIndex.ReplaceAllString(sp.label, "[*]")
	if star == sp.label {
		return star, nil
	}
	var out [][]any
	for _, o := range all {
		if o.sh == sp.sh && reIndex.ReplaceAllString(o.label, "[*]") == star {
			out = append(out, o.path)
		}
	}
	return star, out
}

var (
	reIndex  = regexp.MustCompile(`\[\d+\]`)
	reQuoted = regexp.MustCompile(`["'` + "`" + `]([\w@.+: -]{1,40})["'` + "`" + `]`)
	reOneOf  = regexp.MustCompile(`(?i)(?:one of|oneof[= ]|allowed(?: values)?:?|must be|deve ser)\s*[:\[(]?\s*([\w-]+(?:(?:\s*[,|/]\s*|\s+or\s+|\s+ou\s+| )[\w-]+)*)`)
	reWord   = regexp.MustCompile(`[\w-]+`)
)

// errorWords picks out of an error the values it seems to ask for.
func errorWords(msg string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(w string) {
		if w != "" && !seen[w] && len(out) < 8 {
			seen[w] = true
			out = append(out, w)
		}
	}
	if i := strings.Index(msg, "SQLSTATE"); i >= 0 {
		return nil // a database error quotes names of its objects
	}
	for _, m := range reQuoted.FindAllStringSubmatch(msg, -1) {
		add(m[1])
	}
	for _, w := range rePathLike.FindAllString(msg, -1) { // "must be uploads/7/<file>"
		add(rePlaceholder.ReplaceAllString(w, "a"))
	}
	if m := reOneOf.FindStringSubmatch(msg); m != nil {
		for _, w := range reWord.FindAllString(m[1], -1) {
			if w != "or" && w != "ou" {
				add(w)
			}
		}
	}
	return out
}

// fkNamedIn finds the foreign key whose constraint name an error quotes, and the key it points at.
func (s *Schema) fkNamedIn(msg string) (tab, col string, ok bool) {
	if s == nil || !strings.Contains(msg, "foreign key") {
		return "", "", false
	}
	for _, name := range s.Order {
		for _, fk := range s.Tables[name].FKs {
			if fk.Name != "" && strings.Contains(msg, `"`+fk.Name+`"`) {
				col, _, ok = tableSinglePK(s.Tables[fk.RefTable])
				return fk.RefTable, col, ok
			}
		}
	}
	return "", "", false
}

// mentioned reports whether an error text names the field.
func mentioned(low, name string) bool {
	if len(name) < 2 || low == "" {
		return false
	}
	sn := snake(name)
	return strings.Contains(low, strings.ToLower(name)) || strings.Contains(low, sn) || strings.Contains(low, strings.ReplaceAll(sn, "_", " "))
}

func (s *synthEntry) action(c *candidate) planAction {
	pa := planAction{Entry: s.e.Key, Ctx: c.ctx, Label: c.label, WriteTables: s.e.WriteTableList(), ReadTables: s.e.ReadTableList()}
	for _, a := range c.args {
		b, _ := json.Marshal(a)
		pa.Args = append(pa.Args, b)
	}
	return pa
}

type probeJob struct {
	s    *synthEntry
	c    *candidate
	wide bool // from many states even if it has near ones
}

// runProbe asks the harness about jobs. Arguments accepted since the last probe go along to build
// the states the jobs run from.
func (y *synthesizer) runProbe(name string, jobs []probeJob) error {
	if len(jobs) == 0 {
		return nil
	}
	var grow []planAction
	for _, s := range y.entries {
		for i, c := range s.accepted {
			if i < 3 && !s.grown[c] {
				s.grown[c] = true
				grow = append(grow, s.action(c))
			}
		}
	}
	left := time.Until(y.until)
	if name != "boundary" {
		left -= y.keep
	}
	budget := left
	// The best arguments so far are asked in many states: an order that can be paid is one state in
	// hundreds. The counts do not depend on the clock, so the same code learns the same arguments;
	// time only cuts the learning short, and then the report says so.
	wide, few, extra, spread := 40, 8, 3, 120
	if y.slow {
		wide, few, extra, spread = 24, 6, 2, 48
	}
	if name == "boundary" { // these start from arguments that already work: few states tell
		wide, few = 12, 12
	}
	width := make([]int, len(jobs))
	near := make([][]int, len(jobs))
	actions := make([]planAction, len(jobs))
	for i, j := range jobs {
		actions[i], near[i], width[i] = j.s.action(j.c), []int{}, few
		switch {
		case j.wide:
			width[i] = wide
		case j.c.near != nil:
			near[i], width[i] = j.c.near, extra
		}
	}
	t0 := time.Now()
	res, known, err := y.probe(grow, actions, near, width, spread, budget)
	if err != nil {
		return err
	}
	runs := 0
	for i, j := range jobs {
		j.s.learn(j.c, res[i])
		runs += res[i].runs
	}
	ok := 0
	for _, s := range y.entries {
		if len(s.accepted) > 0 {
			ok++
		}
	}
	y.log("arguments: %s: %d candidates, %d runs so far, %d states known, %s; %d of %d entrypoints accept some", name, len(jobs), runs, known, time.Since(t0).Round(100*time.Millisecond), ok, len(y.entries))
	return nil
}

// session is a harness process kept alive to answer probes.
type session struct {
	cmd    *exec.Cmd
	cancel context.CancelFunc
	in     io.WriteCloser
	enc    *json.Encoder
	dec    *json.Decoder
	out    *os.File
	tables map[string]bool // plan.Judged tables that had rows in some state so far
}

func startSession(newRun func(plan, time.Duration) (*exec.Cmd, context.CancelFunc, error), pl plan, kill time.Duration) (*session, error) {
	cmd, cancel, err := newRun(pl, kill)
	if err != nil {
		return nil, err
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	rd, wr, err := os.Pipe()
	if err != nil {
		cancel()
		return nil, err
	}
	cmd.ExtraFiles = []*os.File{wr}
	err = cmd.Start()
	wr.Close()
	if err != nil {
		cancel()
		rd.Close()
		return nil, err
	}
	return &session{cmd: cmd, cancel: cancel, in: in, enc: json.NewEncoder(in), dec: json.NewDecoder(rd), out: rd}, nil
}

func (s *session) ask(grow, actions []planAction, near [][]int, width []int, spread int, budget time.Duration) ([]probeRes, int, error) {
	if err := s.enc.Encode(map[string]any{"grow": grow, "actions": actions, "near": near, "width": width, "spread": spread, "budget_ms": budget.Milliseconds()}); err != nil {
		return nil, 0, s.died(err)
	}
	var ans struct {
		Stats  []map[string]any `json:"stats"`
		States int              `json:"states"`
		Tables map[string]bool  `json:"tables"`
	}
	if err := s.dec.Decode(&ans); err != nil {
		return nil, 0, s.died(err)
	}
	if len(ans.Stats) != len(actions) {
		return nil, 0, fmt.Errorf("probe answered %d of %d actions", len(ans.Stats), len(actions))
	}
	s.tables = ans.Tables
	r := &results{stats: map[int]map[string]any{}}
	for i, st := range ans.Stats {
		r.stats[i] = st
	}
	return r.probeResults(len(actions)), ans.States, nil
}

func (s *session) died(err error) error {
	log := ""
	if b, ok := s.cmd.Stdout.(*syncBuffer); ok {
		log = tail(string(b.Bytes()), 8)
	}
	return fmt.Errorf("the harness stopped answering (%v): %s", err, log)
}

func (s *session) close() error {
	defer s.cancel()
	defer s.out.Close()
	s.in.Close()
	return s.cmd.Wait()
}

// learn records what a candidate answered.
func (s *synthEntry) learn(c *candidate, r probeRes) {
	k := c.key()
	old := s.res[k]
	if r.accepted() {
		newPath, newValue, newMix := false, false, false
		for _, w := range r.ways {
			path, values, _ := strings.Cut(w, "/")
			newPath, newMix = newPath || !s.ways[path], newMix || !s.ways[w]
			s.ways[path], s.ways[w] = true, true
			for _, v := range strings.Fields(values) {
				newValue = newValue || !s.ways[v]
				s.ways[v] = true
			}
		}
		switch {
		case slices.Contains(s.fresh, c) || slices.Contains(s.effect, c) || slices.Contains(s.mixed, c):
		case newPath:
			s.fresh = append(s.fresh, c)
		case newValue:
			s.effect = append(s.effect, c)
		case newMix:
			s.mixed = append(s.mixed, c)
		}
	}
	if old.accepted() { // accepted once is accepted: later states may refuse it
		return
	}
	s.res[k] = r
	if r.runs == 0 {
		return
	}
	if r.accepted() {
		s.accepted = append(s.accepted, c)
		return
	}
	if r.ok > 0 && s.quiet == nil {
		s.quiet = c
	}
	for _, msg := range r.errs {
		sig := c.errSig(msg)
		if !s.sigs[sig] {
			s.sigs[sig] = true
			s.beam = append([]*candidate{c}, s.beam...)
			break
		}
	}
	if r.ok > 0 && !s.sigs["ok"] {
		s.sigs["ok"] = true
		s.beam = append([]*candidate{c}, s.beam...)
	}
}

var reDigits = regexp.MustCompile(`\d+`)

// errSig is an error without what varies from call to call: numbers, ids and the values that were
// passed. "kind a needs an item" and "kind b needs an item" are the same refusal.
func (c *candidate) errSig(msg string) string {
	var vals []string
	var walk func(v any)
	walk = func(v any) {
		switch v := v.(type) {
		case string:
			if len(v) > 2 {
				vals = append(vals, v)
			}
		case []any:
			for _, x := range v {
				walk(x)
			}
		case map[string]any:
			if v["$id"] == nil {
				for _, x := range v {
					walk(x)
				}
			}
		}
	}
	walk(c.args)
	sort.Slice(vals, func(i, j int) bool {
		return len(vals[i]) > len(vals[j]) || len(vals[i]) == len(vals[j]) && vals[i] < vals[j]
	})
	for _, v := range vals {
		msg = strings.ReplaceAll(msg, v, "#")
	}
	msg = reUUIDText.ReplaceAllString(msg, "#")
	return reDigits.ReplaceAllString(msg, "#")
}

var rePathLike = regexp.MustCompile(`[\w.-]+(?:/(?:[\w.-]+|<\w+>|\{\w+\}))+`)
var rePlaceholder = regexp.MustCompile(`<\w+>|\{\w+\}`)
var reUUIDText = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)

// trimBeam keeps the candidates that got furthest into the code, newest first.
func (s *synthEntry) trimBeam() {
	reached := func(c *candidate) int {
		r := s.res[c.key()]
		if r.ok > 0 { // it completed: only what it stores is not new
			return math.MaxInt
		}
		return r.maxRan
	}
	sort.SliceStable(s.beam, func(i, j int) bool { return reached(s.beam[i]) > reached(s.beam[j]) })
	if len(s.beam) > synthBeam {
		s.beam = s.beam[:synthBeam]
	}
	if s.typed != nil && s.res[s.typed.key()].runs > 0 {
		for _, c := range s.beam {
			if c == s.typed {
				return
			}
		}
		s.beam = append(s.beam, s.typed)
	}
}

// freshest lists the arguments that work in different ways, the ones most apart first: up to two
// thirds are other paths through the code, the rest write other values on the same path.
func (s *synthEntry) freshest() []*candidate {
	out := append([]*candidate(nil), s.fresh...)
	for i, c := range s.effect {
		out = slices.Insert(out, min(len(out), 3*i+2), c)
	}
	return append(out, s.mixed...)
}

func (y *synthesizer) late() bool { return time.Until(y.until) < 2*time.Second }

// run learns arguments for every entrypoint.
func (y *synthesizer) run() error {
	var jobs []probeJob
	for _, s := range y.entries {
		for _, c := range s.static {
			jobs = append(jobs, probeJob{s: s, c: c})
		}
	}
	if err := y.runProbe("first guess", jobs); err != nil {
		return err
	}
	if err := y.repair(synthRounds); err != nil {
		return err
	}
	for range refillRounds {
		if y.refill == nil {
			break
		}
		if more, err := y.refill(); err != nil {
			return err
		} else if !more {
			break
		}
		if err := y.again(); err != nil {
			return err
		}
	}
	return y.vary()
}

// again asks the entrypoints that refused everything once more, from the start: with rows in a
// table that was empty, the first guess may already do.
func (y *synthesizer) again() error {
	old := map[*synthEntry]synthEntry{}
	var jobs []probeJob
	for _, s := range y.entries {
		s.grown = map[*candidate]bool{} // the new states grow from the initial ones again
		if len(s.accepted) > 0 {
			continue
		}
		old[s] = *s
		s.tried, s.res, s.sigs = map[string]*candidate{}, map[string]probeRes{}, map[string]bool{}
		s.beam, s.quiet, s.stuck = nil, nil, false
		for _, c := range s.static {
			s.add(c)
			jobs = append(jobs, probeJob{s: s, c: c})
		}
	}
	err := y.runProbe("first guess again", jobs)
	if err == nil {
		err = y.repair(synthAgain)
	}
	for s, was := range old { // what they answered before still counts
		for k, c := range was.tried {
			if s.tried[k] == nil {
				s.tried[k], s.res[k] = c, was.res[k]
			} else if s.res[k].runs == 0 {
				s.res[k] = was.res[k]
			}
		}
		for _, c := range was.beam {
			if len(s.accepted) == 0 && !slices.Contains(s.beam, c) {
				s.beam = append(s.beam, c)
			}
		}
		if s.quiet == nil {
			s.quiet = was.quiet
		}
	}
	return err
}

// repair changes the arguments of the entrypoints that accept none, one step at a time.
func (y *synthesizer) repair(rounds int) error {
	idle := 0
	for round := 1; round <= rounds && idle < 2; round++ {
		if y.until.Add(-y.keep).Before(time.Now()) {
			y.cut = "learning arguments ran out of time while some entrypoints still refused everything"
			break
		}
		var jobs []probeJob
		before := y.progress()
		open := 0
		for _, s := range y.entries {
			if len(s.accepted) > 0 || s.stuck {
				continue
			}
			open++
			for _, c := range s.static { // the rows these refer to may exist by now
				if r := s.res[c.key()]; r.runs == 0 {
					jobs = append(jobs, probeJob{s: s, c: c})
					for _, m := range s.withoutRefs(c, r.missing) {
						jobs = append(jobs, probeJob{s: s, c: m})
					}
				}
			}
			s.trimBeam()
			if len(s.beam) == 0 {
				continue
			}
			if s.allSlow() {
				s.stuck = true
				continue
			}
			for _, c := range s.beam {
				jobs = append(jobs, probeJob{s: s, c: c, wide: true}) // states grow between rounds: ask again
			}
			per := synthPerEnt / len(s.beam)
			for _, c := range s.beam {
				r := s.res[c.key()]
				msg := r.deepErr
				if msg == "" && len(r.errs) > 0 {
					msg = r.errs[0]
				}
				for _, m := range s.mutations(c, false, msg, per) {
					m.near = r.deep
					jobs = append(jobs, probeJob{s: s, c: m})
				}
			}
		}
		if open == 0 || len(jobs) == 0 {
			break
		}
		if err := y.runProbe(fmt.Sprintf("repair %d (%d open)", round, open), jobs); err != nil {
			return err
		}
		if y.progress() == before {
			idle++
		} else {
			idle = 0
		}
	}
	return nil
}

// vary tries what is one step from the arguments that work, and picks what the check runs.
func (y *synthesizer) vary() error {
	var jobs []probeJob
	// What is accepted is varied further while it keeps opening new ways through the code: an offer
	// to nobody in particular leads to the whole search for candidates.
	for round := 1; round <= synthWays; round++ {
		if y.until.Add(-y.keep).Before(time.Now()) {
			break
		}
		jobs = nil
		for _, s := range y.entries {
			if s.given {
				continue
			}
			for _, c := range s.freshest() {
				if s.explored[c] || len(s.explored) >= 3*round {
					continue
				}
				s.explored[c] = true
				for _, m := range s.mutations(c, false, "", synthPerEnt) {
					jobs = append(jobs, probeJob{s: s, c: m})
				}
			}
		}
		if len(jobs) == 0 {
			break
		}
		if err := y.runProbe(fmt.Sprintf("new ways %d", round), jobs); err != nil {
			return err
		}
	}
	jobs = nil
	bound := map[*synthEntry][]*candidate{}
	for _, s := range y.entries {
		for i, c := range s.accepted {
			if i == 2 {
				break
			}
			for _, m := range s.mutations(c, true, "", 3*y.limit/(i+1)) {
				jobs = append(jobs, probeJob{s: s, c: m})
				bound[s] = append(bound[s], m)
			}
		}
	}
	if len(jobs) > 0 && y.late() {
		y.cut = "learning arguments ran out of time before the boundary values were tried"
	} else if len(jobs) > 0 {
		if err := y.runProbe("boundary", jobs); err != nil {
			return err
		}
	}
	for _, s := range y.entries {
		s.choose(bound[s], y.limit)
	}
	return nil
}

func (s *synthEntry) allSlow() bool {
	for _, c := range s.beam {
		if !s.res[c.key()].slow {
			return false
		}
	}
	return true
}

func (y *synthesizer) progress() int {
	n := 0
	for _, s := range y.entries {
		n += len(s.sigs)
		if len(s.accepted) > 0 {
			n += 1000
		}
	}
	return n
}

// choose picks what the check runs beyond the static alternatives: accepted boundary steps, then
// other accepted ones, then a few the current states refused after reading the database (another
// state may take them).
func (s *synthEntry) choose(bound []*candidate, limit int) {
	var risky, plain, refused []*candidate
	for _, c := range bound {
		r := s.res[c.key()]
		switch {
		case r.accepted() && c.risky:
			risky = append(risky, c)
		case r.accepted():
			plain = append(plain, c)
		case c.risky && r.runs > 0 && r.noSQL == 0 && r.ok == 0:
			refused = append(refused, c)
		}
	}
	for i, c := range s.accepted {
		if i < 3 {
			s.extras = append(s.extras, c)
		}
	}
	for i, c := range s.freshest() {
		if i < synthFresh && !slices.Contains(s.extras, c) {
			s.extras = append(s.extras, c)
		}
	}
	limit += len(s.extras) / 2
	for _, c := range append(risky, plain...) {
		if len(s.extras) < limit {
			s.extras = append(s.extras, c)
		}
	}
	for i, c := range refused {
		if i < 4 {
			s.extras = append(s.extras, c)
		}
	}
	if len(s.accepted) == 0 {
		s.extras = append(s.extras, s.beam...)
	}
	if s.ig.guards {
		// what a rule refuses before touching the database is what trips that rule
		var keys []string
		for k := range s.tried {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		seen := map[string]bool{}
		for _, k := range keys {
			r := s.res[k]
			if r.runs == 0 || r.noSQL != r.runs || r.slow || len(r.errs) == 0 || seen[r.errs[0]] || len(seen) == 20 {
				continue
			}
			seen[r.errs[0]] = true
			s.extras = append(s.extras, s.tried[k])
		}
	}
}

// actions is what the check runs for this entrypoint. A static candidate that always failed
// before any statement is dropped: no database state can change its outcome.
func (s *synthEntry) actions() []planAction {
	var out []planAction
	seen := map[string]bool{}
	lead := map[string]bool{}
	for i, c := range s.accepted {
		if i < 3 {
			lead[c.key()] = true
		}
	}
	for i, c := range s.freshest() {
		if i < 6 {
			lead[c.key()] = true
		}
	}
	add := func(c *candidate, extra bool) {
		if k := c.key(); !seen[k] {
			seen[k] = true
			a := s.action(c)
			a.Lead = lead[k]
			a.Extra = extra
			out = append(out, a)
		}
	}
	for _, c := range s.static {
		r := s.res[c.key()]
		if !s.given && !s.ig.clockEnabled && !s.ig.guards && len(s.accepted) > 0 && r.runs > 0 && r.noSQL == r.runs && !r.slow {
			continue
		}
		if !c.base && !r.accepted() {
			continue
		}
		add(c, false)
	}
	for _, c := range s.extras {
		add(c, true)
	}
	return out
}

// ReportArguments is what synthesis learned about one entrypoint's arguments.
type ReportArguments struct {
	Entry    string             `json:"entry"`
	Status   string             `json:"status"` // accepts, no_write (completes without changing a row), rejects, not_run
	Tried    int                `json:"tried"`
	Accepted []ReportArgsSample `json:"accepted,omitempty"` // first the plain ones, then accepted boundary steps
	Closest  *ReportArgsSample  `json:"closest,omitempty"`  // when nothing is accepted: the attempt that got furthest
	Errors   []string           `json:"errors,omitempty"`   // distinct answers of the closest attempts
}

type ReportArgsSample struct {
	Args string                     `json:"args"`
	Ctx  map[string]json.RawMessage `json:"ctx,omitempty"`
	How  string                     `json:"how,omitempty"`
	Edge bool                       `json:"edge,omitempty"`
}

func (c *candidate) sample() ReportArgsSample {
	var parts []string
	for _, a := range c.args {
		b, _ := json.Marshal(a)
		parts = append(parts, string(b))
	}
	return ReportArgsSample{Args: strings.Join(parts, ", "), Ctx: c.ctx, How: c.label, Edge: c.risky}
}

func (s *synthEntry) report() ReportArguments {
	r := ReportArguments{Entry: s.e.Key, Status: "not_run"}
	for k := range s.tried {
		if s.res[k].runs > 0 {
			r.Tried++
		}
	}
	for _, edge := range []bool{false, true} {
		for _, c := range s.accepted {
			if c.risky == edge {
				r.Accepted = append(r.Accepted, c.sample())
			}
		}
	}
	switch {
	case len(r.Accepted) > 0:
		r.Status = "accepts"
		return r
	case s.quiet != nil:
		r.Status = "no_write"
		smp := s.quiet.sample()
		r.Closest = &smp
	case r.Tried > 0:
		r.Status = "rejects"
	}
	seen := map[string]bool{}
	for _, c := range s.beam {
		for _, e := range s.res[c.key()].errs {
			if len(r.Errors) < 4 && !seen[c.errSig(e)] {
				seen[c.errSig(e)] = true
				r.Errors = append(r.Errors, e)
			}
		}
	}
	if r.Closest == nil && len(s.beam) > 0 {
		smp := s.beam[0].sample()
		r.Closest = &smp
	}
	return r
}

// FormatArguments prints what each entrypoint accepts, for `plothole args`.
func FormatArguments(w io.Writer, r *Report) {
	n := map[string]int{}
	for _, a := range r.Arguments {
		n[a.Status]++
	}
	fmt.Fprintf(w, "plothole args — %d entrypoints: %d accept generated arguments and write, %d complete without writing, %d reject everything, %d never ran, %d not wired\n\n",
		len(r.Arguments)+len(r.Unwired), n["accepts"], n["no_write"], n["rejects"], n["not_run"], len(r.Unwired))
	for _, st := range []string{"accepts", "no_write", "rejects", "not_run"} {
		for _, a := range r.Arguments {
			if a.Status != st {
				continue
			}
			switch st {
			case "accepts":
				fmt.Fprintf(w, "ok        %s — %d of %d argument lists accepted\n", a.Entry, len(a.Accepted), a.Tried)
				fmt.Fprintf(w, "    e.g.  %s\n", callString("", a.Accepted[0].Args, a.Accepted[0].Ctx))
				var edges []string
				for _, s := range a.Accepted {
					if s.Edge {
						edges = append(edges, s.How)
					}
				}
				if len(edges) > 0 {
					more := ""
					if len(edges) > 8 {
						more = fmt.Sprintf(" (+%d)", len(edges)-8)
						edges = edges[:8]
					}
					fmt.Fprintf(w, "    also  %s%s\n", strings.Join(edges, "; "), more)
				}
			case "not_run":
				fmt.Fprintf(w, "not run   %s — its arguments refer to rows no reachable state has (add a seed)\n", a.Entry)
			default:
				tag := "rejects  "
				if st == "no_write" {
					tag = "no write "
				}
				fmt.Fprintf(w, "%s %s — %d argument lists tried\n", tag, a.Entry, a.Tried)
				if a.Closest != nil {
					fmt.Fprintf(w, "    last  %s\n", callString("", a.Closest.Args, a.Closest.Ctx))
				}
				for _, e := range a.Errors {
					fmt.Fprintf(w, "    said  %s\n", e)
				}
			}
		}
	}
	for _, n := range r.ContextNotes {
		fmt.Fprintf(w, "note      %s\n", n)
	}
	for _, u := range r.Unwired {
		fmt.Fprintf(w, "not wired %s — %s\n", u.Entry, u.Reason)
	}
}
