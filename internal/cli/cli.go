package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/sh-lucas/plothole/internal/plothole"
)

const usage = `plothole — semantic state analysis for Go + sqlc modules (SQLite via modernc for now)

usage:
  plothole entries   -C DIR                     entrypoints that write state, with their writes
  plothole writers   -C DIR TABLE[.COLUMN]      who writes a table/column, with value and call site
  plothole seeds     -C DIR -inv FILE           inspect the generated pre-state space
  plothole check     -C DIR -inv FILE [flags]   check invariants by running the real code

invariants file: blocks of
  -- name: some_rule
  -- one-line description
  SELECT <id> FROM ... WHERE <the rule is broken>;
each query must return 0 rows when the rule holds (a "violation query"); the first column
identifies the offending row. The tables and CHECK-domain columns the queries mention define the
state space the tool enumerates, so mention the columns that matter.

check runs, against SQLite copies of the schema, every exported entrypoint that writes a table
the invariants mention, with generated arguments, and re-checks the invariants after every commit:
  1. reachability: breadth-first from initial states (root row as the project's INSERTs create
     it, no dependent rows), up to -reach steps and -reach-states expanded states;
  2. one step from every small "legal" pre-state (all invariants hold) not reached in 1;
  3. interleavings: from -race reachable states, request A pauses before one of its statements
     outside a transaction, request B runs to the end, A resumes.
report: VIOLATED (reachable) comes with the call sequence from an initial state; VIOLATED (only
from legal pre-states ...) may be unreachable in practice; RACE lists violations that neither
sequential order produces; HOLDS is "no run broke it" within that scope; COVERAGE says which
entrypoints mostly fail on validation (they were barely exercised).

flags for check:
`

// Run executes the plothole CLI with args (excluding argv[0]) and returns an exit code.
func Run(args []string, stdout, stderr io.Writer) int {
	if stdout == nil {
		stdout = os.Stdout
	}
	if stderr == nil {
		stderr = os.Stderr
	}
	if len(args) < 1 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	cmd := args[0]
	switch cmd {
	case "entries", "writers", "seeds", "check":
	case "-h", "--help", "help":
		fmt.Fprint(stderr, usage)
		return 0
	default:
		fmt.Fprint(stderr, usage)
		return 2
	}

	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("C", ".", "module directory (with go.mod and sqlc.yaml)")
	inv := fs.String("inv", "", "invariants file (-- name: blocks of violation queries)")
	only := fs.String("only", "", "comma-separated invariant names to check")
	maxRuns := fs.Int("max-runs", 400000, "max runs per invariant")
	workers := fs.Int("workers", 0, "harness workers (default: NumCPU)")
	keep := fs.Bool("keep", false, "keep the generated harness and plan")
	maxSeeds := fs.Int("max-seeds", 2000, "max pre-states")
	out := fs.String("work", "", "work directory for the harness (kept)")
	timeout := fs.Duration("timeout", 30*time.Minute, "time budget for the runs; when spent, the report covers what was done")
	verbose := fs.Bool("v", false, "verbose")
	reach := fs.Int("reach", 10, "reachability search depth from initial states (0 = off)")
	entries := fs.String("entries", "", "regexp: only run entrypoints whose key (pkg.Type.Method) matches")
	noLegal := fs.Bool("no-legal", false, "skip phase 2 (one step from legal pre-states that were not reached): faster, reachable results only")
	argv := fs.Int("args", 16, "max argument lists tried per entrypoint (one field varied at a time)")
	race := fs.Int("race", 40, "reachable states used for the interleaving search (0 = off)")
	reachMax := fs.Int("reach-states", 800, "max states expanded by the reachability search")
	fs.Usage = func() {
		fmt.Fprint(stderr, usage)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	fail := func(err error) int {
		fmt.Fprintln(stderr, "plothole:", err)
		return 1
	}

	// Validate command-specific required args before loading/analyzing the module.
	switch cmd {
	case "writers":
		if fs.NArg() < 1 {
			return fail(fmt.Errorf("writers needs TABLE[.COLUMN]"))
		}
	case "seeds":
		if *inv == "" {
			return fail(fmt.Errorf("seeds needs -inv FILE"))
		}
	case "check":
		if *inv == "" {
			return fail(fmt.Errorf("check needs -inv FILE"))
		}
	}

	t0 := time.Now()
	if cmd == "seeds" && os.Getenv("PLOTHOLE_FAST") != "" {
		p, err := plothole.LoadProject(*dir)
		if err != nil {
			return fail(err)
		}
		if err := plothole.InspectSeeds(stdout, &plothole.Analysis{P: p}, *inv); err != nil {
			return fail(err)
		}
		return 0
	}

	p, err := plothole.LoadProject(*dir)
	if err != nil {
		return fail(err)
	}
	a, err := plothole.Analyze(p)
	if err != nil {
		return fail(err)
	}
	if *verbose {
		fmt.Fprintf(stderr, "loaded %d module packages, %d queries, %d entrypoints in %s\n", len(a.ModPkgs), len(p.Queries), len(a.Entries), time.Since(t0).Round(time.Millisecond))
	}

	switch cmd {
	case "entries":
		printEntries(stdout, a)
	case "writers":
		printWriters(stdout, a, fs.Arg(0))
	case "seeds":
		if err := plothole.InspectSeeds(stdout, a, *inv); err != nil {
			return fail(err)
		}
	case "check":
		opts := plothole.CheckOpts{
			InvFile:     *inv,
			Only:        *only,
			MaxRuns:     *maxRuns,
			MaxSeeds:    *maxSeeds,
			Workers:     *workers,
			Keep:        *keep,
			Verbose:     *verbose,
			Out:         *out,
			Timeout:     *timeout,
			Reach:       *reach,
			ReachMax:    *reachMax,
			Race:        *race,
			Entries:     *entries,
			NoLegal:     *noLegal,
			ArgVariants: *argv,
			Stdout:      stdout,
			Stderr:      stderr,
		}
		if err := plothole.RunCheck(a, opts); err != nil {
			return fail(err)
		}
	}
	return 0
}

func printEntries(w io.Writer, a *plothole.Analysis) {
	for _, e := range a.Entries {
		var ws []string
		for _, q := range e.Writes {
			ws = append(ws, q.DML.Table+"("+strings.Join(q.DML.Columns(), ",")+")")
		}
		sort.Strings(ws)
		ws = dedupe(ws)
		fmt.Fprintf(w, "%s  writes: %s\n", e.Key, strings.Join(ws, " "))
	}
}

func printWriters(w io.Writer, a *plothole.Analysis, target string) {
	table, col, _ := strings.Cut(strings.ToLower(target), ".")
	type row struct{ val, site, query string }
	byEntry := map[string][]row{}
	for _, e := range a.Entries {
		for _, s := range e.Sites {
			d := s.Query.DML
			if d == nil || d.Table != table {
				continue
			}
			val := ""
			if col != "" {
				found := false
				for _, as := range d.Set {
					if strings.TrimPrefix(as.Col, "upsert:") == col {
						found = true
						val = as.Val.Text
						if as.Val.Kind == "const" {
							val = "'" + val + "'"
						}
					}
				}
				if !found && d.Kind != "DELETE" {
					continue
				}
				if d.Kind == "DELETE" {
					val = "(delete)"
				}
			}
			byEntry[e.Key] = append(byEntry[e.Key], row{val, s.Pos, s.Query.Name})
		}
	}
	keys := make([]string, 0, len(byEntry))
	for k := range byEntry {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintln(w, k)
		seen := map[string]bool{}
		for _, r := range byEntry[k] {
			line := fmt.Sprintf("  %-28s %s  %s", r.query, r.val, r.site)
			if !seen[line] {
				seen[line] = true
				fmt.Fprintln(w, line)
			}
		}
	}
}

func dedupe(ss []string) []string {
	var out []string
	for i, s := range ss {
		if i == 0 || s != ss[i-1] {
			out = append(out, s)
		}
	}
	return out
}
