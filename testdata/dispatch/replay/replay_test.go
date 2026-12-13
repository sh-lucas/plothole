// Package replay re-executes the reachable traces of a plothole JSON report against a fresh
// database and checks that each one really ends in the reported violation. It is driven by
// TestReachTracesReplay in cmd/plothole (PLOTHOLE_REPORT points at the report) and skips
// otherwise.
package replay

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"dispatch/api"
	"dispatch/auth"
	"dispatch/jobs"

	_ "modernc.org/sqlite"
)

type report struct {
	Violations []struct {
		Invariant string `json:"invariant"`
		Reachable bool   `json:"reachable"`
		By        []struct {
			Examples []struct {
				Reachable bool                       `json:"reachable"`
				Seed      string                     `json:"seed"`
				Trace     []string                   `json:"trace"`
				Call      string                     `json:"call"`
				Args      string                     `json:"args"`
				Ctx       map[string]json.RawMessage `json:"ctx"`
			} `json:"examples"`
		} `json:"by"`
	} `json:"violations"`
}

var (
	stepRe        = regexp.MustCompile(`^(jobs\.Service|api\.Handler)\.(\w+)\((.*)\)$`)
	seedJobStatus = map[string]string{
		"i0": "open",
		"i1": "offered",
		"i2": "assigned",
		"i3": "started",
		"i4": "done",
		"i5": "paid",
	}
)

func formatStep(entry, args string, ctx map[string]json.RawMessage) string {
	s := entry + "(" + args + ")"
	if len(ctx) == 0 {
		return s
	}
	names := make([]string, 0, len(ctx))
	for k := range ctx {
		names = append(names, k)
	}
	sort.Strings(names)
	var as []string
	for _, k := range names {
		var compact bytes.Buffer
		val := string(ctx[k])
		if json.Compact(&compact, ctx[k]) == nil {
			val = compact.String()
		}
		as = append(as, k+"="+val)
	}
	return s + " as " + strings.Join(as, " ")
}

func TestReplay(t *testing.T) {
	path := os.Getenv("PLOTHOLE_REPORT")
	if path == "" {
		t.Skip("PLOTHOLE_REPORT not set")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rep report
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatal(err)
	}
	invs := parseInvariants(t, "../invariants.sql")
	schema, err := os.ReadFile("../db/schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, v := range rep.Violations {
		for _, by := range v.By {
			for i, ex := range by.Examples {
				if !ex.Reachable {
					continue
				}
				n++
				steps := append(append([]string(nil), ex.Trace...), formatStep(ex.Call, ex.Args, ex.Ctx))
				t.Run(fmt.Sprintf("%s/%s#%d", v.Invariant, ex.Call, i), func(t *testing.T) {
					status, ok := seedJobStatus[ex.Seed]
					if !ok {
						t.Fatalf("seed %q: replay only knows initial states i0..i5", ex.Seed)
					}
					db := freshDB(t, string(schema))
					if _, err := db.Exec(`INSERT INTO worker (id, name) VALUES (1, 'name1'), (2, 'name2')`); err != nil {
						t.Fatal(err)
					}
					if _, err := db.Exec(`INSERT INTO job (id, status) VALUES (1, ?)`, status); err != nil {
						t.Fatal(err)
					}
					svc := jobs.NewService(db)
					h := api.NewHandler(svc)
					for j, st := range steps {
						if j == len(steps)-1 {
							snapshotPre(t, db)
						}
						if err := call(svc, h, st); err != nil {
							t.Fatalf("step %d %s: %v\ntrace: %s", j+1, st, err, strings.Join(steps, " → "))
						}
					}
					var rows int
					q := fmt.Sprintf("SELECT COUNT(*) FROM (%s)", strings.TrimSuffix(strings.TrimSpace(invs[v.Invariant]), ";"))
					if err := db.QueryRow(q).Scan(&rows); err != nil {
						t.Fatal(err)
					}
					if rows == 0 {
						t.Fatalf("%s holds after replaying %s", v.Invariant, strings.Join(steps, " → "))
					}
				})
			}
		}
	}
	if n == 0 {
		t.Fatal("report has no reachable examples to replay")
	}
}

func freshDB(t *testing.T, schema string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1) // one connection: the in-memory database and the ATTACH live on it
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`PRAGMA foreign_keys = ON`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(schema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`ATTACH DATABASE ':memory:' AS pre`); err != nil {
		t.Fatal(err)
	}
	return db
}

// snapshotPre copies every table into the pre schema, as plothole does before the checked call.
func snapshotPre(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, tab := range []string{"worker", "job", "offer", "job_event"} {
		if _, err := db.Exec(fmt.Sprintf(`DROP TABLE IF EXISTS pre.%[1]s; CREATE TABLE pre.%[1]s AS SELECT * FROM main.%[1]s`, tab)); err != nil {
			t.Fatal(err)
		}
	}
}

// call invokes one trace step such as `jobs.Service.Offer(1)` or
// `api.Handler.Pay({"JobID":1}) as auth.ctxKey={"ID":1,"Kind":"worker"}`.
func call(svc *jobs.Service, h *api.Handler, step string) error {
	ctx := context.Background()
	callPart := step
	if left, right, ok := strings.Cut(step, ") as "); ok {
		callPart = left + ")"
		for _, tok := range strings.Fields(right) {
			k, raw, ok := strings.Cut(tok, "=")
			if !ok {
				return fmt.Errorf("bad ctx token %q", tok)
			}
			if k == "auth.ctxKey" {
				var p auth.Principal
				if err := json.Unmarshal([]byte(raw), &p); err != nil {
					return fmt.Errorf("ctx %s=%s: %w", k, raw, err)
				}
				ctx = auth.With(ctx, p)
			}
		}
	}
	m := stepRe.FindStringSubmatch(callPart)
	if m == nil {
		return fmt.Errorf("unparsable step %q", step)
	}
	var recv any = svc
	if m[1] == "api.Handler" {
		recv = h
	}
	meth := reflect.ValueOf(recv).MethodByName(m[2])
	if !meth.IsValid() {
		return fmt.Errorf("no method %s.%s", m[1], m[2])
	}
	in := []reflect.Value{reflect.ValueOf(ctx)}
	if strings.TrimSpace(m[3]) != "" {
		var rawArgs []json.RawMessage
		if err := json.Unmarshal([]byte("["+m[3]+"]"), &rawArgs); err != nil {
			return fmt.Errorf("args %q: %w", m[3], err)
		}
		for k, a := range rawArgs {
			pt := meth.Type().In(k + 1)
			pv := reflect.New(pt)
			if err := json.Unmarshal(a, pv.Interface()); err != nil {
				return fmt.Errorf("arg %d %s: %w", k, a, err)
			}
			in = append(in, pv.Elem())
		}
	}
	out := meth.Call(in)
	if err, _ := out[len(out)-1].Interface().(error); err != nil {
		return err
	}
	return nil
}

func parseInvariants(t *testing.T, path string) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	var name string
	var body []string
	flush := func() {
		if name != "" {
			out[name] = strings.Join(body, "\n")
		}
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if n, ok := strings.CutPrefix(strings.TrimSpace(line), "-- name:"); ok {
			flush()
			name, body = strings.TrimSpace(n), nil
			continue
		}
		if !strings.HasPrefix(strings.TrimSpace(line), "--") {
			body = append(body, line)
		}
	}
	flush()
	return out
}
