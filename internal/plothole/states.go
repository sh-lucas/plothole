package plothole

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

// states is the database a run starts from: its schema, the entrypoints that matter to the
// invariants and the pre-states. check and seeds both get it from openStates, so what seeds shows
// is what check uses. Only check runs the code, so only it can add what refill finds missing.
type states struct {
	engine    string
	files     []string // schema SQL
	schema    *Schema
	space     *SeedSpace
	seeds     []Seed // from files first
	fileSeeds int    // how many of them
	entries   []*Entry
	inserted  map[string]bool // tables a checked entrypoint inserts into
	colValues map[string][]string
	now       time.Time
	pg        *pgRunEnv // nil on SQLite
	dsnEnv    string    // the variable that held the DSN
	gen       *SeedGen
	openDB    func() (*sql.DB, func(), error) // where the generator tries its candidates
	close     func()
}

// judged are the queries that shape the state space: every invariant, and what a promise reads.
func (s *Spec) judged() []*Invariant {
	out := slices.Clone(s.Invariants)
	for _, l := range s.Leaves {
		out = append(out, &Invariant{Name: l.Name, SQL: l.SQL, Refs: l.Refs, Promise: true})
	}
	return out
}

// openStates builds the pre-states. The caller must call close, unless it returns an error.
func (a *Analysis) openStates(o CheckOpts, spec *Spec) (st *states, err error) {
	st = &states{
		engine:    ResolveEngine(o.Engine, a.P),
		inserted:  map[string]bool{},
		colValues: map[string][]string{},
		now:       time.Now().UTC().Truncate(time.Second),
		close:     func() {},
	}
	defer func() {
		if err != nil {
			st.close()
			st = nil
		}
	}()
	for k, v := range o.ColumnValues {
		st.colValues[strings.ToLower(k)] = v
	}
	var include, exclude *regexp.Regexp
	if o.Entries != "" {
		if include, err = regexp.Compile(o.Entries); err != nil {
			return st, fmt.Errorf("entries.include: %w", err)
		}
	}
	if o.EntriesExclude != "" {
		if exclude, err = regexp.Compile(o.EntriesExclude); err != nil {
			return st, fmt.Errorf("entries.exclude: %w", err)
		}
	}
	var fromFiles []Seed
	if len(o.SeedFiles) > 0 {
		if fromFiles, err = LoadSeedFiles(o.SeedFiles); err != nil {
			return st, err
		}
	}
	if st.files, err = a.P.SchemaSQLText(); err != nil {
		return st, err
	}

	maxCand := 2000000
	if st.engine == "postgres" {
		maxCand = 20000
		if st.dsnEnv = o.Postgres.DSNEnv; st.dsnEnv == "" {
			st.dsnEnv = "PLOTHOLE_PG_DSN"
		}
		dsn := os.Getenv(st.dsnEnv)
		if strings.TrimSpace(dsn) == "" {
			return st, fmt.Errorf("postgres DSN environment variable %s is not set", st.dsnEnv)
		}
		if st.pg, st.schema, err = NewPGRunEnv(context.Background(), dsn, st.files); err != nil {
			return st, err
		}
		st.close = st.pg.Cleanup
		st.openDB = func() (*sql.DB, func(), error) { return st.pg.OpenSeedDB(context.Background()) }
	} else {
		var db *sql.DB
		if st.schema, db, err = LoadSchema(st.files); err != nil {
			return st, err
		}
		st.close = func() { db.Close() }
		st.openDB = func() (*sql.DB, func(), error) { return db, func() {}, nil }
	}

	judged := spec.judged()
	expandSpecViews(st.schema, judged, spec.Covers, spec.Leaves)
	g := &SeedGen{
		S:            st.schema,
		Invs:         judged,
		Dialect:      st.engine,
		Now:          st.now.Format("2006-01-02 15:04:05"),
		MaxChildren:  2,
		MaxSeeds:     o.MaxSeeds,
		MaxCand:      maxCand,
		Pref:         CodePrefs(a.P),
		Inserts:      a.P.inserts(),
		ColumnValues: st.colValues,
		Inserted:     st.inserted,
	}
	st.gen = g
	if st.space, err = g.Space(); err != nil {
		return st, err
	}
	cone := map[string]bool{}
	for _, ct := range st.space.Tables {
		cone[ct.T.Name] = true
	}
	addSideWrites(st.schema, a.Entries)
	for _, e := range a.Entries {
		if include != nil && !include.MatchString(e.Key) || exclude != nil && exclude.MatchString(e.Key) || !entryWritesAny(e, cone) {
			continue
		}
		st.entries = append(st.entries, e)
		for _, w := range e.Writes {
			for _, d := range w.DML {
				if d.Kind == "INSERT" {
					st.inserted[d.Table] = true
				}
			}
		}
	}
	if include != nil && len(a.Entries) > 0 && len(st.entries) == 0 {
		return st, fmt.Errorf("entries.include %q matches no entrypoint that writes what the invariants read (see plothole entries)", o.Entries)
	}
	if o.OnlySeedFiles {
		st.space, err = g.Space() // now that it knows what the entrypoints insert
	} else {
		var db *sql.DB
		var done func()
		if db, done, err = st.openDB(); err != nil {
			return st, err
		}
		st.seeds, st.space, err = g.Initials(db)
		done()
	}
	if err != nil {
		return st, err
	}
	if st.fileSeeds = len(fromFiles); st.fileSeeds > 0 {
		st.seeds = append(fromFiles, st.seeds...)
		st.space.Initial += st.fileSeeds
		st.space.Kept = len(st.seeds)
	}
	return st, nil
}

// InspectSeeds enumerates the pre-state space that check would use and prints a summary to w.
func InspectSeeds(w io.Writer, a *Analysis, o CheckOpts) error {
	spec, err := ParseSpec(o.InvFile)
	if err != nil {
		return err
	}
	t0 := time.Now()
	st, err := a.openStates(o, spec)
	if err != nil {
		return err
	}
	defer st.close()
	sp := st.space
	fmt.Fprintf(w, "root %s; catalog %v; completion %v\n", sp.Root, sp.Catalog, sp.Completion)
	for _, ct := range sp.Tables {
		var vs []string
		for _, c := range ct.Vars {
			vs = append(vs, c.Name)
		}
		fmt.Fprintf(w, "  %-22s parent=%-12s depth=%d vars=%v tuples=%d\n", ct.T.Name, ct.Parent, ct.Depth, vs, len(ct.Tuples))
	}
	fmt.Fprintf(w, "candidates %d legal %d kept %d initial %d truncated %v sampled %v in %s\n", sp.Candidates, sp.Legal, sp.Kept, sp.Initial, sp.Truncated, sp.Sampled, time.Since(t0).Round(time.Millisecond))
	if sp.Fallback {
		fmt.Fprintln(w, sp.bootstrapNote())
	}
	if len(st.seeds) > 0 && os.Getenv("PLOTHOLE_SHOW") != "" {
		for _, s := range st.seeds[len(st.seeds)/2].Stmts {
			fmt.Fprintln(w, "   ", s)
		}
	}
	return nil
}
