// Package replay re-executes the reachable traces of a plothole JSON report against a fresh
// database and checks that each one really ends in the reported violation. It is driven by
// TestReachTracesReplay in cmd/plothole (PLOTHOLE_REPORT points at the report) and skips
// otherwise.
package replay

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"marketplace/market"

	_ "modernc.org/sqlite"
)

type report struct {
	Violations []struct {
		Invariant string `json:"invariant"`
		Reachable bool   `json:"reachable"`
		By        []struct {
			Examples []struct {
				Reachable bool     `json:"reachable"`
				Seed      string   `json:"seed"`
				Trace     []string `json:"trace"`
				Call      string   `json:"call"`
				Args      string   `json:"args"`
			} `json:"examples"`
		} `json:"by"`
	} `json:"violations"`
}

var stepRe = regexp.MustCompile(`^market\.Service\.(\w+)\((.*)\)$`)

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
				steps := append(append([]string(nil), ex.Trace...), ex.Call+"("+ex.Args+")")
				t.Run(fmt.Sprintf("%s/%s#%d", v.Invariant, strings.TrimPrefix(ex.Call, "market.Service."), i), func(t *testing.T) {
					if ex.Seed != "i0" {
						t.Fatalf("seed %q: replay only knows the initial state i0 (one draft listing)", ex.Seed)
					}
					db := freshDB(t, string(schema))
					if _, err := db.Exec(`INSERT INTO listing (id, status) VALUES (1, 'draft')`); err != nil {
						t.Fatal(err)
					}
					svc := market.NewService(db)
					for j, st := range steps {
						if j == len(steps)-1 {
							snapshotPre(t, db)
						}
						if err := call(svc, st); err != nil {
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
	for _, tab := range []string{"listing", "offer", "escrow"} {
		if _, err := db.Exec(fmt.Sprintf(`DROP TABLE IF EXISTS pre.%[1]s; CREATE TABLE pre.%[1]s AS SELECT * FROM main.%[1]s`, tab)); err != nil {
			t.Fatal(err)
		}
	}
}

// call invokes one trace step such as "market.Service.Fund(2)" with its integer arguments.
func call(svc *market.Service, step string) error {
	m := stepRe.FindStringSubmatch(step)
	if m == nil {
		return fmt.Errorf("unparsable step")
	}
	meth := reflect.ValueOf(svc).MethodByName(m[1])
	if !meth.IsValid() {
		return fmt.Errorf("no method %s", m[1])
	}
	in := []reflect.Value{reflect.ValueOf(context.Background())}
	if m[2] != "" {
		for k, a := range strings.Split(m[2], ", ") {
			pt := meth.Type().In(k + 1)
			pv := reflect.New(pt)
			if err := json.Unmarshal([]byte(a), pv.Interface()); err != nil {
				return fmt.Errorf("arg %q: %w", a, err)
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
