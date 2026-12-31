package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/sh-lucas/plothole/internal/plothole"
)

const usage = `plothole — semantic state analysis for Go + sqlc modules

usage:
  plothole init      [-C DIR] [-force]          generate a starter plothole.yaml for a Go + sqlc module
  plothole entries   [-c FILE]                  entrypoints that write state, with their writes
  plothole writers   [-c FILE] TABLE[.COLUMN]   who writes a table/column, with value and call site
  plothole seeds     [-c FILE]                  inspect the generated pre-state space
  plothole args      [-c FILE] [-entries RE]    which arguments each entrypoint accepts, and why it refuses the rest
  plothole guards    [-c FILE] [-entries RE]    which rules of the code no invariant would miss
  plothole check     [-c FILE] [overrides]      check invariants by running the real code

config:
  Reads plothole.yaml (or plothole.yml) in the current directory unless -c FILE is given.

exit codes:
  0  ok (no violations matching policy.fail_on)
  1  invariant violation / race / partial failure matching policy.fail_on
  2  usage, config, build, or harness infrastructure error

flags:
`

// Run executes the plothole CLI with args (excluding argv[0]) and returns an exit code:
// 0 = ok, 1 = policy failure (violations/races), 2 = usage/config/infra error.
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
	case "init", "entries", "writers", "seeds", "args", "guards", "check":
	case "-h", "--help", "help":
		fmt.Fprint(stderr, usage)
		return 0
	default:
		fmt.Fprint(stderr, usage)
		return 2
	}

	failErr := func(err error) int {
		fmt.Fprintln(stderr, "plothole:", err)
		return 2
	}

	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, usage)
		fs.PrintDefaults()
	}

	if cmd == "init" {
		dir := fs.String("C", ".", "module directory (containing go.mod and sqlc.yaml)")
		force := fs.Bool("force", false, "overwrite existing plothole.yaml")
		if err := fs.Parse(args[1:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return 2
		}
		if fs.NArg() > 0 {
			return failErr(fmt.Errorf("init takes no positional arguments (got %q)", strings.Join(fs.Args(), " ")))
		}
		cfgPath, invCreated, err := plothole.InitConfig(*dir, *force)
		if err != nil {
			return failErr(err)
		}
		fmt.Fprintf(stdout, "created %s\n", cfgPath)
		if invCreated {
			fmt.Fprintln(stdout, "created invariants.sql")
		}
		return 0
	}

	cfgFlag := fs.String("c", "", "path to plothole.yaml (default: ./plothole.yaml or ./plothole.yml)")
	verbose := fs.Bool("v", false, "verbose progress on stderr")

	var (
		only        *string
		format      *string
		reach       *int
		reachStates *int
		maxRuns     *int
		workers     *int
		timeout     *time.Duration
		keep        *bool
		work        *string
		entriesRe   *string
	)
	if cmd == "args" || cmd == "guards" || cmd == "check" {
		entriesRe = fs.String("entries", "", "override: regexp of entrypoints to include")
	}
	if cmd == "args" {
		format = fs.String("format", "text", "output format (text or json)")
		timeout = fs.Duration("timeout", time.Minute, "time budget for learning arguments")
	}
	if cmd == "guards" {
		format = fs.String("format", "text", "output format (text or json)")
		timeout = fs.Duration("timeout", 3*time.Minute, "time budget")
		keep = fs.Bool("keep", false, "keep generated harness directory")
	}
	if cmd == "check" {
		only = fs.String("only", "", "override: comma-separated invariant names to check")
		format = fs.String("format", "", "override: output format (text, json or markdown)")
		reach = fs.Int("reach", 0, "override: reachability search depth (0 = off)")
		reachStates = fs.Int("reach-states", 0, "override: max states expanded by reachability")
		maxRuns = fs.Int("max-runs", 0, "override: max runs budget")
		workers = fs.Int("workers", 0, "override: harness workers (0 = NumCPU)")
		timeout = fs.Duration("timeout", 0, "override: time budget for the run")
		keep = fs.Bool("keep", false, "keep generated harness directory")
		work = fs.String("work", "", "override: artifacts directory for generated harness and results")
	}

	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	if cmd == "writers" {
		if fs.NArg() != 1 {
			return failErr(fmt.Errorf("writers needs exactly one TABLE[.COLUMN] argument (place flags like -c before it)"))
		}
	} else if fs.NArg() > 0 {
		return failErr(fmt.Errorf("%s takes no positional arguments (got %q; place flags before arguments)", cmd, strings.Join(fs.Args(), " ")))
	}

	cfg, err := plothole.LoadConfig(*cfgFlag)
	if err != nil {
		return failErr(err)
	}

	if (cmd == "seeds" || cmd == "args" || cmd == "guards" || cmd == "check") && cfg.Invariants == "" {
		return failErr(fmt.Errorf("%s requires `invariants` in %s", cmd, cfg.Path))
	}

	t0 := time.Now()
	if cmd == "seeds" && os.Getenv("PLOTHOLE_FAST") != "" {
		p, err := cfg.LoadProject()
		if err != nil {
			return failErr(err)
		}
		if err := plothole.InspectSeeds(stdout, &plothole.Analysis{P: p}, cfg.CheckOpts()); err != nil {
			return failErr(err)
		}
		return 0
	}

	p, err := cfg.LoadProject()
	if err != nil {
		return failErr(err)
	}
	a, err := plothole.Analyze(p)
	if err != nil {
		return failErr(err)
	}
	if *verbose {
		fmt.Fprintf(stderr, "loaded %d module packages, %d queries, %d entrypoints in %s\n", len(a.ModPkgs), len(p.Queries), len(a.Entries), time.Since(t0).Round(time.Millisecond))
	}

	switch cmd {
	case "entries":
		printEntries(stdout, a)
		return 0
	case "writers":
		printWriters(stdout, a, fs.Arg(0))
		return 0
	case "seeds":
		if err := plothole.InspectSeeds(stdout, a, cfg.CheckOpts()); err != nil {
			return failErr(err)
		}
		return 0
	case "guards":
		opts := cfg.CheckOpts()
		opts.Guards, opts.Verbose, opts.Stderr, opts.Timeout, opts.Keep = true, *verbose, stderr, *timeout, *keep
		opts.NoLegal, opts.Faults = true, false
		if *entriesRe != "" {
			opts.Entries = *entriesRe
		}
		rep, err := plothole.RunCheck(a, opts)
		if err != nil {
			return failErr(err)
		}
		if *format == "json" {
			if err := plothole.FormatJSON(stdout, rep); err != nil {
				return failErr(err)
			}
			return 0
		}
		plothole.FormatGuards(stdout, rep, *verbose)
		return 0
	case "args":
		opts := cfg.CheckOpts()
		opts.ArgsOnly, opts.Verbose, opts.Stderr = true, *verbose, stderr
		opts.Timeout = *timeout * 5 / 2 // learning gets 2/5 of a check's budget
		if *entriesRe != "" {
			opts.Entries = *entriesRe
		}
		rep, err := plothole.RunCheck(a, opts)
		if err != nil {
			return failErr(err)
		}
		if *format == "json" {
			if err := plothole.FormatJSON(stdout, rep); err != nil {
				return failErr(err)
			}
			return 0
		}
		plothole.FormatArguments(stdout, rep)
		return 0
	case "check":
		setFlags := map[string]bool{}
		fs.Visit(func(f *flag.Flag) { setFlags[f.Name] = true })

		opts := cfg.CheckOpts()
		opts.Verbose = *verbose
		opts.Stderr = stderr
		outFmt := cfg.Output.Format

		if setFlags["entries"] {
			opts.Entries = *entriesRe
		}
		if setFlags["only"] {
			opts.Only = *only
		}
		if setFlags["format"] {
			f := strings.ToLower(strings.TrimSpace(*format))
			if !slices.Contains(plothole.OutputFormats, f) {
				return failErr(fmt.Errorf("-format must be one of %s, got %q", strings.Join(plothole.OutputFormats, ", "), *format))
			}
			outFmt = f
		}
		if setFlags["reach"] {
			if *reach < 0 {
				return failErr(fmt.Errorf("-reach must be >= 0"))
			}
			opts.Reach = *reach
		}
		if setFlags["reach-states"] {
			if *reachStates < 0 {
				return failErr(fmt.Errorf("-reach-states must be >= 0"))
			}
			opts.ReachMax = *reachStates
		}
		if setFlags["max-runs"] {
			if *maxRuns <= 0 {
				return failErr(fmt.Errorf("-max-runs must be > 0"))
			}
			opts.MaxRuns = *maxRuns
		}
		if setFlags["workers"] {
			if *workers < 0 {
				return failErr(fmt.Errorf("-workers must be >= 0"))
			}
			opts.Workers = *workers
		}
		if setFlags["timeout"] {
			if *timeout < 0 {
				return failErr(fmt.Errorf("-timeout must be >= 0"))
			}
			opts.Timeout = *timeout
		}
		if setFlags["keep"] {
			opts.Keep = *keep
		}
		if setFlags["work"] {
			opts.Out = *work
		}

		rep, err := plothole.RunCheck(a, opts)
		if err != nil {
			return failErr(err)
		}
		var fmtErr error
		switch outFmt {
		case "json":
			fmtErr = plothole.FormatJSON(stdout, rep)
		case "markdown":
			fmtErr = plothole.FormatMarkdown(stdout, rep)
		default:
			fmtErr = plothole.FormatText(stdout, rep)
		}
		if fmtErr != nil {
			return failErr(fmtErr)
		}
		if rep.Failed {
			return 1
		}
		if rep.HasInfraError() {
			return 2
		}
		return 0
	}
	return 0
}

func printEntries(w io.Writer, a *plothole.Analysis) {
	for _, e := range a.Entries {
		var ws []string
		for _, q := range e.Writes {
			for _, d := range q.DML {
				ws = append(ws, d.Table+"("+strings.Join(d.Columns(), ",")+")")
			}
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
			for _, d := range s.Query.DML {
				if d.Table != table {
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
