package run

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	zzplothole "__PLOTHOLE_MODULE__/zzplothole"
)

func TestFaultEndsTheTransaction(t *testing.T) {
	rec := &plotholeRec{plotholeRecBase: newPlotholeRecBase(nil), inTx: map[uint32]bool{7: true}}
	rec.log, rec.faultAt = []string{"UpdateJob"}, 1
	(&plotholePGTracer{rec: rec}).fault(nil, 7)
	if !rec.faulted || rec.txOpen() || rec.anyInTx() {
		t.Errorf("faulted=%v, open transactions=%v: the connection is gone, and its transaction with it", rec.faulted, rec.inTx)
	}
}

// jobDB creates a template database with an empty table job.
func jobDB(t *testing.T, name string) {
	t.Helper()
	ctx, dsn := context.Background(), os.Getenv("PLOTHOLE_PG_ADMIN_DSN")
	t.Cleanup(func() { os.Setenv("PLOTHOLE_PG_ADMIN_DSN", dsn) }) // a run takes it out
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		admin.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		admin.Close(ctx)
	})
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Database = name
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, "CREATE SCHEMA plothole_det; CREATE SEQUENCE plothole_det.uuid_seq; CREATE TABLE job (id INT PRIMARY KEY, status TEXT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	conn.Close(ctx) // a template database cannot be in use
}

// Toggle empties the table, and called again fills it. The empty database it leaves is a state like
// any other: the repeated call and the retry start from it.
func TestEmptyDatabaseIsAState(t *testing.T) {
	name := fmt.Sprintf("plothole_empty_%d", os.Getpid())
	jobDB(t, name)
	zzplothole.Register("job.Toggle", func(ctx context.Context, _ *sql.DB, pg any, _ []json.RawMessage) error {
		db := pg.(*pgxpool.Pool)
		tag, err := db.Exec(ctx, "DELETE FROM job")
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			if _, err := db.Exec(ctx, "INSERT INTO job (id, status) VALUES (1, 'open')"); err != nil {
				return err
			}
		}
		_, err = db.Exec(ctx, "SELECT 1")
		return err
	})
	out := runHarnessPlan(t, plotholePlan{
		Engine: "postgres", PGTemplateDB: name, PGPrefix: name + "_w", TopoTables: []string{"job"}, LockTimeout: "2000ms",
		TablePKs:    map[string][]string{"job": {"id"}},
		StateTables: map[string][]string{"job": {"status"}}, FocusTables: map[string][]string{"job": {"status"}}, RootTables: map[string][]string{"job": {"status"}},
		Seeds:   []plotholeSeed{{Name: "s", Stmts: []string{"INSERT INTO job (id, status) VALUES (1, 'open')"}, Initial: true}},
		Actions: []plotholeAction{{Entry: "job.Toggle", Idempotent: true}},
		Depth:   1, MaxStates: 100, ReachDepth: 1, ReachStates: 10, ClockActionIdx: -1, Workers: 1, TimeoutMS: 5000, Faults: true,
	})
	repeated, saved := 0, 0
	for _, o := range out {
		switch {
		case o.Type == "seed_error":
			t.Fatal(o.Err)
		case o.Type == "idempotency" && o.Changed:
			repeated++
		case o.Type == "fault" && o.Fault == "saved":
			saved++
		}
	}
	if repeated == 0 || saved == 0 {
		t.Errorf("from the empty database: %d repeated calls and %d retries were judged", repeated, saved)
	}
}

func TestRaceShowsTheState(t *testing.T) {
	name := fmt.Sprintf("plothole_race_%d", os.Getpid())
	jobDB(t, name)
	zzplothole.Register("job.Claim", func(ctx context.Context, _ *sql.DB, pg any, _ []json.RawMessage) error {
		db := pg.(*pgxpool.Pool)
		var n int
		if err := db.QueryRow(ctx, "-- name: CountTaken :one\nSELECT count(*) FROM job WHERE status = 'taken'").Scan(&n); err != nil || n > 0 {
			return err
		}
		b := &pgx.Batch{}
		b.Queue("-- name: AddTaken :exec\nINSERT INTO job (id, status) SELECT max(id) + 1, 'taken' FROM job")
		return db.SendBatch(ctx, b).Close()
	})
	var got []plotholeOut
	for _, o := range runHarnessPlan(t, plotholePlan{
		Engine: "postgres", PGTemplateDB: name, PGPrefix: name + "_w", TopoTables: []string{"job"}, LockTimeout: "2000ms",
		TablePKs:    map[string][]string{"job": {"id"}},
		StateTables: map[string][]string{"job": {"status"}}, FocusTables: map[string][]string{"job": {"status"}}, RootTables: map[string][]string{"job": {"status"}},
		Seeds:      []plotholeSeed{{Name: "s", Stmts: []string{"INSERT INTO job (id, status) VALUES (1, 'open')"}, Initial: true}},
		Actions:    []plotholeAction{{Entry: "job.Claim"}},
		Invariants: []plotholeInv{{Name: "one_taken", SQL: "SELECT max(id) FROM job WHERE status = 'taken' HAVING count(*) > 1"}},
		Depth:      1, MaxStates: 100, ReachDepth: 1, ReachStates: 10, RaceStates: 1, ClockActionIdx: -1, Workers: 1, TimeoutMS: 5000,
	}) {
		if o.Type == "race" {
			got = append(got, o)
		}
	}
	if len(got) != 1 {
		t.Fatalf("races = %+v", got)
	}
	if o := got[0]; o.Paused != "a batch of 1" || len(o.Before) != 1 || !strings.Contains(strings.Join(o.After, " "), "status=taken×2") {
		t.Errorf("paused before %q, before %q, after %q", o.Paused, o.Before, o.After)
	}
}
