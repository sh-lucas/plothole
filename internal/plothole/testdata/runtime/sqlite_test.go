package run

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	zzplothole "__PLOTHOLE_MODULE__/zzplothole"
)

func row(table string, kv ...string) plotholeRowData {
	r := plotholeRowData{table: table}
	for i := 0; i < len(kv); i += 2 {
		r.cols, r.vals = append(r.cols, kv[i]), append(r.vals, kv[i+1])
	}
	return r
}

func added(rows ...plotholeRowData) plotholeDelta { return plotholeDelta{add: rows} }

func TestSameValues(t *testing.T) {
	c := plotholeCompare{
		pks:      map[string][]string{"orders": {"id"}, "worker": {"id"}, "visit": {"id"}},
		fks:      map[string]map[string]string{"visit": {"worker_id": "worker", "order_id": "orders"}},
		unstable: map[string]bool{"visit.worker_id": true, "visit.order_id": true, "orders.id": true, "visit.at": true},
	}
	for _, tc := range []struct {
		name string
		a, b plotholeDelta
		want bool
	}{
		{"a decimal is a number, not a text that names the new row",
			added(row("worker", "id", "10", "pay", "10.5")), added(row("worker", "id", "11", "pay", "11.5")), false},
		{"nor is one with an exponent",
			added(row("worker", "id", "1", "pay", "1e+20")), added(row("worker", "id", "2", "pay", "2e+20")), false},
		{"a text may name it", added(row("worker", "id", "10", "tag", "w-10.")), added(row("worker", "id", "11", "tag", "w-11.")), true},
		{"another of the workers that were there", added(row("visit", "id", "1", "worker_id", "1")), added(row("visit", "id", "1", "worker_id", "2")), false},
		{"a new worker", added(row("worker", "id", "5"), row("visit", "id", "1", "worker_id", "5")),
			added(row("worker", "id", "6"), row("visit", "id", "1", "worker_id", "6")), true},
		{"a new order with a random id", added(row("orders", "id", "x1"), row("visit", "id", "1", "order_id", "x1")),
			added(row("orders", "id", "y2"), row("visit", "id", "1", "order_id", "y2")), true},
		{"the new order in one, an old one in the other", added(row("orders", "id", "x1"), row("visit", "id", "1", "order_id", "x1")),
			added(row("orders", "id", "y2"), row("visit", "id", "1", "order_id", "old")), false},
		{"another time", added(row("visit", "id", "1", "at", "10:00")), added(row("visit", "id", "1", "at", "10:01")), true},
	} {
		if got := c.same(tc.a, tc.b); got != tc.want {
			t.Errorf("%s: same = %v", tc.name, got)
		}
	}
}

func TestSharesAColumn(t *testing.T) {
	c := plotholeCompare{pks: map[string][]string{"orders": {"id"}}, unstable: map[string]bool{"orders.at": true}}
	to := func(status, total, at string) plotholeDelta {
		return plotholeDelta{
			add: []plotholeRowData{row("orders", "id", "1", "status", status, "total", total, "at", at)},
			del: []plotholeRowData{row("orders", "id", "1", "status", "new", "total", "0", "at", "NULL")},
		}
	}
	usual := to("paid", "5", "10:00")
	for _, tc := range []struct {
		name string
		left plotholeDelta
		want bool
	}{
		{"paid, without its total", to("paid", "0", "10:01"), true},
		{"failed instead", to("failed", "0", "NULL"), false},
		{"failed instead, at some time", to("failed", "0", "10:01"), false},
	} {
		if got := c.shares(tc.left, usual); got != tc.want {
			t.Errorf("%s: shares = %v", tc.name, got)
		}
	}
}

func TestTwinsNeedTheSameContext(t *testing.T) {
	r := &plotholeRunner{twins: map[int]int{}, plan: &plotholePlan{Actions: []plotholeAction{
		{Entry: "e"},
		{Entry: "e", Extra: true},
		{Entry: "e", Extra: true, Ctx: map[string]json.RawMessage{"role": json.RawMessage(`"admin"`)}},
		{Entry: "e", Extra: true, Ctx: map[string]json.RawMessage{"role": json.RawMessage(`"admin"`)}},
	}}}
	n := &plotholeNode{ID: 1}
	jobs := make([]plotholeJob, 4)
	for i := range jobs {
		jobs[i] = plotholeJob{node: n, action: i}
	}
	r.noteTwins(jobs, make([]plotholeJobResult, 4))
	if r.twins[1] != 1 || r.twins[2] != -1 || r.twins[3] != 1 {
		t.Errorf("twins = %v: only 1 and 3 repeat an earlier action", r.twins)
	}
}

const jobSchema = `
	CREATE TABLE job (id INTEGER PRIMARY KEY, status TEXT NOT NULL, note TEXT NOT NULL DEFAULT '{}');
	CREATE TABLE log (id INTEGER PRIMARY KEY AUTOINCREMENT, what TEXT NOT NULL);`

func jobPlan(seed []string, actions ...plotholeAction) plotholePlan {
	return plotholePlan{
		Schema:         []string{jobSchema},
		TablePKs:       map[string][]string{"job": {"id"}, "log": {"id"}},
		StateTables:    map[string][]string{"job": {"status", "note"}},
		FocusTables:    map[string][]string{"job": {"status"}},
		RootTables:     map[string][]string{"job": {"status"}},
		Seeds:          []plotholeSeed{{Name: "s", Stmts: seed, Initial: true}},
		Actions:        actions,
		Depth:          1,
		MaxStates:      100,
		ReachDepth:     2,
		ReachStates:    20,
		ClockActionIdx: -1,
		Workers:        2,
		TimeoutMS:      2000,
	}
}

func register(name string, fn func(ctx context.Context, db *sql.DB, args []json.RawMessage) error) {
	zzplothole.Register(name, func(ctx context.Context, db *sql.DB, _ any, args []json.RawMessage) error {
		return fn(ctx, db, args)
	})
}

func outs(all []plotholeOut, typ string) (l []plotholeOut) {
	for _, o := range all {
		if o.Type == typ {
			l = append(l, o)
		}
	}
	return l
}

// After Spoil the query of the promise fails. That is not a row that left.
func TestLeavesQueryFailsAfterTheCall(t *testing.T) {
	register("job.Create", func(ctx context.Context, db *sql.DB, _ []json.RawMessage) error {
		_, err := db.ExecContext(ctx, "INSERT INTO job (status) VALUES ('open')")
		return err
	})
	register("job.Spoil", func(ctx context.Context, db *sql.DB, _ []json.RawMessage) error {
		_, err := db.ExecContext(ctx, "UPDATE job SET note = '{'")
		return err
	})
	register("job.Finish", func(ctx context.Context, db *sql.DB, _ []json.RawMessage) error {
		_, err := db.ExecContext(ctx, "UPDATE job SET status = 'done'")
		return err
	})
	pl := jobPlan(nil, plotholeAction{Entry: "job.Create"}, plotholeAction{Entry: "job.Spoil"}, plotholeAction{Entry: "job.Finish"})
	pl.Leaves = []plotholeLeave{
		{Name: "spoiled", SQL: "SELECT id FROM job WHERE status = 'open' AND json(note) IS NOT NULL", Actions: []int{1}, Tables: []string{"job"}},
		{Name: "fine", SQL: "SELECT id FROM job WHERE status = 'open'", Actions: []int{2}, Tables: []string{"job"}},
	}
	got := outs(runHarnessPlan(t, pl), "leave")
	if len(got) != 2 {
		t.Fatalf("leaves = %+v", got)
	}
	if o := got[0]; o.Fault != "error" || o.Err == "" || o.K != 0 {
		t.Errorf("the promise whose query fails: %q in %d states, error %q", o.Fault, o.K, o.Err)
	}
	if o := got[1]; o.Fault != "leaves" || o.Err != "" || o.K == 0 {
		t.Errorf("the other promise: %q in %d states, error %q", o.Fault, o.K, o.Err)
	}
}

// Close ends one job and is told that it failed. The retry with the same job does nothing; with
// "the first job", now another one, it would close that too. Append does write again.
func TestRetryUsesTheSameArguments(t *testing.T) {
	register("job.Close", func(ctx context.Context, db *sql.DB, args []json.RawMessage) error {
		var id int64
		if err := zzplothole.Decode(args, 0, &id); err != nil {
			return err
		}
		res, err := db.ExecContext(ctx, "DELETE FROM job WHERE id = ?", id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		_, err = db.ExecContext(ctx, "SELECT 'close'")
		return err
	})
	register("job.Append", func(ctx context.Context, db *sql.DB, _ []json.RawMessage) error {
		if _, err := db.ExecContext(ctx, "INSERT INTO job (status) VALUES ('extra')"); err != nil {
			return err
		}
		_, err := db.ExecContext(ctx, "SELECT 'append'")
		return err
	})
	pl := jobPlan([]string{"INSERT INTO job (id, status) VALUES (1, 'open'), (2, 'open')"},
		plotholeAction{Entry: "job.Close", Args: []json.RawMessage{json.RawMessage(`{"$id":"job","col":"id","i":0}`)}},
		plotholeAction{Entry: "job.Append"})
	pl.Faults = true
	var twice []string
	for _, o := range outs(runHarnessPlan(t, pl), "fault") {
		if o.Fault == "saved" {
			twice = append(twice, pl.Actions[o.Action].Entry)
		}
	}
	if !slices.Equal(twice, []string{"job.Append"}) {
		t.Errorf("written twice: %q, want only job.Append", twice)
	}
}

// Two claims that both saw no taken job take two. The report needs what that left behind, and which
// statement the first one had stopped at.
func TestRaceShowsTheState(t *testing.T) {
	register("job.Claim", func(ctx context.Context, db *sql.DB, args []json.RawMessage) error {
		var id, n int64
		if err := zzplothole.Decode(args, 0, &id); err != nil {
			return err
		}
		if err := db.QueryRowContext(ctx, "-- name: CountTaken :one\nSELECT count(*) FROM job WHERE status = 'taken'").Scan(&n); err != nil || n > 0 {
			return err
		}
		_, err := db.ExecContext(ctx, "-- name: AddTaken :exec\nINSERT INTO job (status) VALUES ('taken')")
		return err
	})
	pl := jobPlan([]string{"INSERT INTO job (id, status) VALUES (1, 'open')"},
		plotholeAction{Entry: "job.Claim", Args: []json.RawMessage{json.RawMessage(`{"$id":"job","col":"id","i":0}`)}})
	pl.Invariants = []plotholeInv{{Name: "one_taken", SQL: "SELECT max(id) FROM job WHERE status = 'taken' HAVING count(*) > 1"}}
	pl.RaceStates = 1
	got := outs(runHarnessPlan(t, pl), "race")
	if len(got) != 1 {
		t.Fatalf("races = %+v", got)
	}
	o := got[0]
	if o.K != 2 || o.Paused != "AddTaken" {
		t.Errorf("paused before %q at %d", o.Paused, o.K)
	}
	if len(o.Before) != 1 || len(o.After) != 2 || !strings.Contains(strings.Join(o.After, " "), "taken") {
		t.Errorf("before %q, after %q", o.Before, o.After)
	}
	if want := []string{"CountTaken", "‖", "CountTaken", "AddTaken", "‖", "AddTaken"}; !slices.Equal(o.Log, want) {
		t.Errorf("ran %q, want only what the calls ran: %q", o.Log, want)
	}
}

func TestSwallowedShowsTheState(t *testing.T) {
	register("job.Quiet", func(ctx context.Context, db *sql.DB, _ []json.RawMessage) error {
		var n int
		if db.QueryRowContext(ctx, "SELECT count(*) FROM job").Scan(&n) != nil {
			return nil // before any write
		}
		db.ExecContext(ctx, "INSERT INTO log (what) VALUES ('seen')")
		return nil
	})
	pl := jobPlan([]string{"INSERT INTO job (id, status) VALUES (1, 'open')"}, plotholeAction{Entry: "job.Quiet"})
	pl.Faults = true
	got := outs(runHarnessPlan(t, pl), "fault")
	if len(got) != 2 {
		t.Fatalf("faults = %+v", got)
	}
	for _, o := range got {
		if o.Fault != "swallowed" || len(o.Before) == 0 || !slices.Equal(o.Before, o.After) {
			t.Errorf("%s when statement %d fails: before %q, after %q, but the job was there all along", o.Fault, o.K, o.Before, o.After)
		}
	}
}

// Without its rule Approve lets a draft through, and Ship then breaks an invariant. Approve also
// breaks another one, rule or no rule, which says nothing about the rule and must not end the test.
func TestGuardWatchedOneCallLater(t *testing.T) {
	register("job.Approve", func(ctx context.Context, db *sql.DB, _ []json.RawMessage) error {
		if _, err := db.ExecContext(ctx, "INSERT INTO log (what) VALUES ('noise')"); err != nil {
			return err
		}
		var status string
		if err := db.QueryRowContext(ctx, "SELECT status FROM job WHERE id = 1").Scan(&status); err != nil {
			return err
		}
		if zzplothole.Guard(1, status != "ready") {
			return errors.New("not ready")
		}
		_, err := db.ExecContext(ctx, "UPDATE job SET status = 'approved' WHERE id = 1")
		return err
	})
	register("job.Ship", func(ctx context.Context, db *sql.DB, _ []json.RawMessage) error {
		_, err := db.ExecContext(ctx, "UPDATE job SET status = 'shipped' WHERE status = 'approved'")
		return err
	})
	pl := jobPlan([]string{"INSERT INTO job (id, status) VALUES (1, 'draft')"},
		plotholeAction{Entry: "job.Approve", Lead: true}, plotholeAction{Entry: "job.Ship", Lead: true})
	pl.Guards = true
	pl.Invariants = []plotholeInv{
		{Name: "quiet", SQL: "SELECT id FROM log WHERE what = 'noise'"},
		{Name: "no_draft_shipped", SQL: "SELECT id FROM job WHERE status = 'shipped'"},
	}
	for _, o := range outs(runHarnessPlan(t, pl), "guard") {
		if o.K != 1 {
			continue
		}
		if o.Fault != "caught" || len(o.Viol) != 1 || o.Viol[0].Inv != "no_draft_shipped" || o.Then == "" {
			t.Errorf("the rule is %q by %+v, then %q", o.Fault, o.Viol, o.Then)
		}
		return
	}
	t.Error("the rule was not tried")
}
