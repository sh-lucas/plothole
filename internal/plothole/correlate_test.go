package plothole

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func loadDispatch(t *testing.T) (*Analysis, *Schema, map[string]*Entry) {
	t.Helper()
	p, err := LoadProject(filepath.Join("..", "..", "testdata", "dispatch"))
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	a, err := Analyze(p)
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	files, err := p.SchemaSQLText()
	if err != nil {
		t.Fatalf("SchemaSQLText: %v", err)
	}
	s, db, err := LoadSchema(files)
	if err != nil {
		t.Fatalf("LoadSchema: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	byKey := map[string]*Entry{}
	for _, e := range a.Entries {
		byKey[e.Key] = e
	}
	return a, s, byKey
}

// decodeArgs turns one generated argument list back into plain values.
func decodeArgs(t *testing.T, args []json.RawMessage) []any {
	t.Helper()
	out := make([]any, len(args))
	for i, a := range args {
		if err := json.Unmarshal(a, &out[i]); err != nil {
			t.Fatalf("arg %d %s: %v", i, a, err)
		}
	}
	return out
}

// idRef renders a $id placeholder as table.col@i, anything else as JSON.
func idRef(v any) string {
	if m, ok := v.(map[string]any); ok {
		if tab, ok := m["$id"].(string); ok {
			return fmt.Sprintf("%s.%v@%v", tab, m["col"], m["i"])
		}
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// Accept looks the offer up by (id, job_id, worker_id): the generator must propose the three ids
// from one offer row (first and last), not only independent ids that vary one at a time.
func TestCorrelateThroughLinkTable(t *testing.T) {
	a, s, byKey := loadDispatch(t)
	accept := byKey["jobs.Service.Accept"]
	if accept == nil {
		t.Fatalf("no jobs.Service.Accept entry")
	}
	acts := newInputGen(s, accept, a.consts, nil, nil, "job").actions(accept, 16)
	var got []string
	for _, args := range acts {
		v := decodeArgs(t, args)
		m := v[0].(map[string]any)
		got = append(got, idRef(m["OfferID"])+" "+idRef(m["JobID"])+" "+idRef(m["WorkerID"]))
	}
	if len(got) < 3 {
		t.Fatalf("Accept actions = %v", got)
	}
	// the default stays first, the correlated rows come right after it
	if got[0] != "offer.id@0 job.id@0 worker.id@0" {
		t.Errorf("default = %q", got[0])
	}
	for i, want := range []string{"offer.id@0 offer.job_id@0 offer.worker_id@0", "offer.id@-1 offer.job_id@-1 offer.worker_id@-1"} {
		if got[i+1] != want {
			t.Errorf("variant %d = %q, want %q (all: %v)", i+1, got[i+1], want, got)
		}
	}

	// the handler takes {OfferID, JobID} and the worker from the caller: the pair still correlates
	h := byKey["api.Handler.Accept"]
	hacts := newInputGen(s, h, a.consts, nil, nil, "job").actions(h, 16)
	saw := false
	for _, args := range hacts {
		m := decodeArgs(t, args)[0].(map[string]any)
		if idRef(m["OfferID"]) == "offer.id@-1" && idRef(m["JobID"]) == "offer.job_id@-1" {
			saw = true
		}
	}
	if !saw {
		t.Errorf("api.Handler.Accept lacks the correlated last offer: %v", hacts)
	}

	// a single id has nothing to correlate with
	offer := byKey["jobs.Service.Offer"]
	for _, args := range newInputGen(s, offer, a.consts, nil, nil, "job").actions(offer, 16) {
		if r := idRef(decodeArgs(t, args)[0]); strings.HasPrefix(r, "offer.") {
			t.Errorf("Offer(jobID) got a link-table id %s", r)
		}
	}
}

// The link column comes from the foreign key; two foreign keys to one table are told apart by the
// parameter name, and an ambiguous one is left alone.
func TestLinkColDisambiguation(t *testing.T) {
	l := &Table{Name: "transfer", ByName: map[string]*Column{}}
	for _, c := range []*Column{
		{Name: "id", PK: true},
		{Name: "from_account_id", FKTable: "account", FKColumn: "id"},
		{Name: "to_account_id", FKTable: "account", FKColumn: "id"},
		{Name: "owner_id", FKTable: "person", FKColumn: "id"},
	} {
		l.Columns = append(l.Columns, c)
		l.ByName[c.Name] = c
	}
	cases := []struct {
		slot idSlot
		want string
		ok   bool
	}{
		{idSlot{name: "OwnerID", tab: "person", col: "id"}, "owner_id", true},
		{idSlot{name: "FromAccountID", tab: "account", col: "id"}, "from_account_id", true},
		{idSlot{name: "to_account_id", tab: "account", col: "id"}, "to_account_id", true},
		{idSlot{name: "AccountID", tab: "account", col: "id"}, "", false},
		{idSlot{name: "TransferID", tab: "transfer", col: "id"}, "id", true},
		{idSlot{name: "CityID", tab: "city", col: "id"}, "", false},
	}
	for _, c := range cases {
		got, ok := linkCol(l, c.slot)
		if got != c.want || ok != c.ok {
			t.Errorf("linkCol(%s) = %q,%v want %q,%v", c.slot.name, got, ok, c.want, c.ok)
		}
	}
}

func TestPluralIDStem(t *testing.T) {
	for in, want := range map[string]string{"PedidoIDs": "PedidoID", "pedido_ids": "pedido_id", "IDs": "ID", "ids": "id", "Ids": "Id", "Items": "", "Paid": ""} {
		if got := pluralIDStem(in); got != want {
			t.Errorf("pluralIDStem(%q) = %q, want %q", in, got, want)
		}
	}
}

// Every pair of values of two dimensions shows up in some row; the first row is all defaults.
func TestPairwiseCoversAllPairs(t *testing.T) {
	dims := [][]any{{"staff", "worker", "client", "vendor"}, {1, 2}, {"Admin", "View", "Shop"}}
	rows := pairwise(dims, 100)
	for i, v := range rows[0] {
		if v != 0 {
			t.Fatalf("first row dim %d = %d, want default 0", i, v)
		}
	}
	covered := map[string]bool{}
	for _, r := range rows {
		for i := range dims {
			for j := i + 1; j < len(dims); j++ {
				covered[fmt.Sprintf("%d=%d,%d=%d", i, r[i], j, r[j])] = true
			}
		}
	}
	for i := range dims {
		for j := i + 1; j < len(dims); j++ {
			for vi := range dims[i] {
				for vj := range dims[j] {
					if k := fmt.Sprintf("%d=%d,%d=%d", i, vi, j, vj); !covered[k] {
						t.Errorf("pair %s not covered by %v", k, rows)
					}
				}
			}
		}
	}
	// the largest two dimensions bound it from below; greedy stays close
	if len(rows) < 12 || len(rows) > 16 {
		t.Errorf("pairwise rows = %d, want 12..16", len(rows))
	}
	if got := pairwise(dims, 5); len(got) != 5 {
		t.Errorf("limit 5 gave %d rows", len(got))
	}
	// one dimension: every value once
	if got := pairwise([][]any{{"a", "b", "c"}}, 10); len(got) != 3 {
		t.Errorf("single dimension rows = %v", got)
	}
}

// The caller type of the dispatch fixture varies over kind × id; only the entrypoints that read it
// get an explicit Ctx payload, and the default payload goes on every argument list.
func TestCtxVariantsAndPayloads(t *testing.T) {
	a, s, byKey := loadDispatch(t)
	var args []ctxArg
	for _, k := range a.ctxKeys() {
		if v := ctxVariants(k.T); len(v) > 1 {
			args = append(args, ctxArg{Name: "auth.ctxKey", T: k.T, Fns: k.Fns, Vars: v})
		}
	}
	if len(args) != 1 {
		t.Fatalf("varied ctx keys = %d, want 1", len(args))
	}
	var vs []string
	for _, v := range args[0].Vars {
		b, _ := json.Marshal(v)
		vs = append(vs, string(b))
	}
	if vs[0] != `{"ID":1,"Kind":"staff"}` {
		t.Errorf("default principal = %s", vs[0])
	}
	sort.Strings(vs)
	if got := strings.Join(vs, " "); got != `{"ID":1,"Kind":"staff"} {"ID":1,"Kind":"worker"} {"ID":2,"Kind":"staff"} {"ID":2,"Kind":"worker"}` {
		t.Errorf("principal variants = %s", got)
	}

	if p := ctxPayloads(args, byKey["jobs.Service.Pay"]); p != nil {
		t.Errorf("jobs.Service.Pay does not read the caller but got payloads %s", p)
	}
	pay := byKey["api.Handler.Pay"]
	payloads := ctxPayloads(args, pay)
	if len(payloads) != 4 || string(payloads[0]["auth.ctxKey"]) != `{"ID":1,"Kind":"staff"}` {
		t.Fatalf("api.Handler.Pay payloads = %v", payloads)
	}
	igPay := newInputGen(s, pay, a.consts, nil, nil, "job")
	base := igPay.actions(pay, 16)
	acts := withCtx(base, igPay.corrBase, payloads)
	if want := len(base) + 3*min(len(base), 2); len(acts) != want {
		t.Errorf("actions with ctx = %d, want %d", len(acts), want)
	}
	for _, act := range acts {
		if len(act.Ctx) == 0 {
			t.Errorf("action without explicit Ctx: %+v", act)
		}
		for _, a := range act.Args {
			if strings.Contains(string(a), `"$ctx"`) {
				t.Errorf("action Args leaked $ctx: %s", a)
			}
		}
	}

	// api.Handler.Accept has correlated first (i=0) and last (i=-1) offer variants: every
	// alternative caller (e.g. worker) must receive BOTH correlated variants, not just i=0.
	accept := byKey["api.Handler.Accept"]
	acceptPayloads := ctxPayloads(args, accept)
	igAcc := newInputGen(s, accept, a.consts, nil, nil, "job")
	accBase := igAcc.actions(accept, 16)
	if igAcc.corrBase < 3 {
		t.Fatalf("api.Handler.Accept corrBase = %d, want >= 3 (default + row 0 + row -1)", igAcc.corrBase)
	}
	accActs := withCtx(accBase, igAcc.corrBase, acceptPayloads)
	var workerHasFirst, workerHasLast bool
	for _, act := range accActs {
		if !strings.Contains(string(act.Ctx["auth.ctxKey"]), `"Kind":"worker"`) {
			continue
		}
		m := decodeArgs(t, act.Args)[0].(map[string]any)
		if idRef(m["OfferID"]) == "offer.id@0" && idRef(m["JobID"]) == "offer.job_id@0" {
			workerHasFirst = true
		}
		if idRef(m["OfferID"]) == "offer.id@-1" && idRef(m["JobID"]) == "offer.job_id@-1" {
			workerHasLast = true
		}
	}
	if !workerHasFirst || !workerHasLast {
		t.Errorf("worker caller missing correlated offer variants: first=%v last=%v", workerHasFirst, workerHasLast)
	}
}

func TestCallStringRendersCtx(t *testing.T) {
	for _, c := range []struct {
		args string
		ctx  map[string]json.RawMessage
		want string
	}{
		{`1, "x"`, nil, `E(1, "x")`},
		{`{"JobID":1}`, map[string]json.RawMessage{"b.k": json.RawMessage(`2`), "a.k": json.RawMessage(`{"Kind":"worker"}`)}, `E({"JobID":1}) as a.k={"Kind":"worker"} b.k=2`},
		{``, map[string]json.RawMessage{"a.k": json.RawMessage(`1`)}, `E() as a.k=1`},
		{``, nil, `E()`},
		// User argument literally containing {"$ctx":...} must never be stripped.
		{`{"$ctx":{"user":1}}`, nil, `E({"$ctx":{"user":1}})`},
	} {
		if got := callString("E", c.args, c.ctx); got != c.want {
			t.Errorf("callString(%q, %v) = %q, want %q", c.args, c.ctx, got, c.want)
		}
	}
}

func TestPolicyFailOnWeakHold(t *testing.T) {
	r := &Report{Holds: []ReportHold{
		{Invariant: "a", Strength: "strong"},
		{Invariant: "b", Strength: "weak"},
		{Invariant: "c", Strength: "weak"},
	}}
	r.EvaluatePolicy(PolicyCfg{FailOn: []string{"reachable"}})
	if r.Failed {
		t.Fatalf("weak holds failed without fail_on: weak: %v", r.FailReasons)
	}
	r.EvaluatePolicy(PolicyCfg{FailOn: []string{"weak"}, Ignore: []string{"c"}})
	if !r.Failed || len(r.FailReasons) != 1 || r.FailReasons[0] != "weak hold: b" {
		t.Fatalf("fail reasons = %v", r.FailReasons)
	}
}
