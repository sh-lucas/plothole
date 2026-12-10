// Package replay re-executes the reachable traces of a plothole JSON report against a fresh
// Postgres database with the same controlled clock, and checks that each one really ends in
// the reported violation. It is driven by TestReachTracesReplay in cmd/plothole
// (PLOTHOLE_REPORT points at the report, PLOTHOLE_PG_DSN at an admin connection) and skips
// otherwise.
package replay

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"pgbilling/billing"
)

type report struct {
	Violations []struct {
		Invariant string `json:"invariant"`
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

var stepRe = regexp.MustCompile(`^(billing\.Service|plothole)\.(\w+)\((.*)\)$`)

func TestReplay(t *testing.T) {
	path, dsn := os.Getenv("PLOTHOLE_REPORT"), os.Getenv("PLOTHOLE_PG_DSN")
	if path == "" || dsn == "" {
		t.Skip("PLOTHOLE_REPORT or PLOTHOLE_PG_DSN not set")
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
	ctx := context.Background()
	pool := freshDB(t, dsn, string(schema))
	n := 0
	for _, v := range rep.Violations {
		for _, by := range v.By {
			for i, ex := range by.Examples {
				if !ex.Reachable {
					continue
				}
				n++
				steps := append(append([]string(nil), ex.Trace...), ex.Call+"("+ex.Args+")")
				t.Run(fmt.Sprintf("%s/%s#%d", v.Invariant, strings.TrimPrefix(ex.Call, "billing.Service."), i), func(t *testing.T) {
					if ex.Seed != "i0" {
						t.Fatalf("seed %q: replay only knows the initial state i0 (one customer)", ex.Seed)
					}
					if _, err := pool.Exec(ctx, `TRUNCATE invoice, subscription, customer RESTART IDENTITY CASCADE`); err != nil {
						t.Fatal(err)
					}
					if _, err := pool.Exec(ctx, `INSERT INTO customer DEFAULT VALUES`); err != nil {
						t.Fatal(err)
					}
					base := time.Now().UTC().Truncate(time.Second)
					clock := 0
					svc := billing.NewService(pool, func() time.Time { return base.Add(time.Duration(clock) * 24 * time.Hour) })
					for j, st := range steps {
						if err := call(svc, st, &clock); err != nil {
							t.Fatalf("step %d %s: %v\ntrace: %s", j+1, st, err, strings.Join(steps, " → "))
						}
					}
					var rows int
					q := fmt.Sprintf("SELECT COUNT(*) FROM (%s) v", strings.TrimSuffix(strings.TrimSpace(invs[v.Invariant]), ";"))
					if err := pool.QueryRow(ctx, q).Scan(&rows); err != nil {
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

func freshDB(t *testing.T, dsn, schema string) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	name := fmt.Sprintf("replay_billing_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Database = name
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		if c, err := pgx.Connect(ctx, dsn); err == nil {
			c.Exec(ctx, "DROP DATABASE IF EXISTS "+name)
			c.Close(ctx)
		}
	})
	if _, err := pool.Exec(ctx, schema); err != nil {
		t.Fatal(err)
	}
	return pool
}

// call invokes one trace step such as "billing.Service.Bill(1)" or "plothole.AdvanceClock(+24h)".
func call(svc *billing.Service, step string, clock *int) error {
	m := stepRe.FindStringSubmatch(step)
	if m == nil {
		return fmt.Errorf("unparsable step")
	}
	if m[1] == "plothole" {
		if m[2] != "AdvanceClock" || m[3] != "+24h" {
			return fmt.Errorf("unknown plothole step")
		}
		*clock++
		return nil
	}
	meth := reflect.ValueOf(svc).MethodByName(m[2])
	if !meth.IsValid() {
		return fmt.Errorf("no method %s", m[2])
	}
	in := []reflect.Value{reflect.ValueOf(context.Background())}
	if m[3] != "" {
		for k, a := range strings.Split(m[3], ", ") {
			pv := reflect.New(meth.Type().In(k + 1))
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
