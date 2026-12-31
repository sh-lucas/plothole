package plothole

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const CurrentConfigVersion = 1

// Config represents a plothole.yaml configuration file.
type Config struct {
	Version    int                `yaml:"version"`
	Module     string             `yaml:"module"`
	Engine     string             `yaml:"engine"`
	Postgres   PostgresCfg        `yaml:"postgres"`
	Invariants string             `yaml:"invariants"`
	Hooks      string             `yaml:"hooks"`
	Entries    EntriesCfg         `yaml:"entries"`
	Seeds      SeedsCfg           `yaml:"seeds"`
	Inputs     map[string][][]any `yaml:"inputs"`
	State      StateCfg           `yaml:"state"`
	Search     SearchCfg          `yaml:"search"`
	Checks     ChecksCfg          `yaml:"checks"`
	Policy     PolicyCfg          `yaml:"policy"`
	Output     OutputCfg          `yaml:"output"`

	// Derived metadata (not serialized).
	Path                string        `yaml:"-"`
	Dir                 string        `yaml:"-"`
	TimeoutDuration     time.Duration `yaml:"-"`
	LockTimeoutDuration time.Duration `yaml:"-"`
}

// PostgresCfg holds Postgres-specific harness settings.
// Note: plain-text DSNs are intentionally disallowed; only an environment variable name is accepted.
type PostgresCfg struct {
	DSNEnv       string `yaml:"dsn_env"`
	MaxWorkers   int    `yaml:"max_workers"`
	IntraTxRaces *bool  `yaml:"intra_tx_races"`
	LockTimeout  string `yaml:"lock_timeout"`
}

type SeedsCfg struct {
	ColumnValues map[string][]string `yaml:"column_values"`
	Files        []string            `yaml:"files"`
	OnlyFiles    bool                `yaml:"only_files"`
}

type StateCfg struct {
	LogTables      []string             `yaml:"log_tables"`
	NumericBuckets map[string][]float64 `yaml:"numeric_buckets"`
}

type EntriesCfg struct {
	Include string `yaml:"include"`
	Exclude string `yaml:"exclude"`
}

type SearchCfg struct {
	ReachDepth  *int   `yaml:"reach_depth"`
	ReachStates *int   `yaml:"reach_states"`
	MaxSeeds    *int   `yaml:"max_seeds"`
	MaxRuns     *int   `yaml:"max_runs"`
	ArgVariants *int   `yaml:"arg_variants"`
	RaceStates  *int   `yaml:"race_states"`
	Synthesize  *bool  `yaml:"synthesize"`
	Faults      *bool  `yaml:"faults"`
	NoLegal     bool   `yaml:"no_legal"`
	Workers     int    `yaml:"workers"`
	Timeout     string `yaml:"timeout"`
}

type ChecksCfg struct {
	Idempotency []string `yaml:"idempotency"`
	Clock       ClockCfg `yaml:"clock"`
}

type ClockCfg struct {
	Step         string        `yaml:"step"`
	MaxSteps     *int          `yaml:"max_steps"`
	StepDuration time.Duration `yaml:"-"`
}

type PolicyCfg struct {
	FailOn []string `yaml:"fail_on"`
	Ignore []string `yaml:"ignore"`
}

// OutputFormats are the formats of a check report.
var OutputFormats = []string{"text", "json", "markdown"}

type OutputCfg struct {
	Format       string `yaml:"format"`
	ArtifactsDir string `yaml:"artifacts_dir"`
}

func intPtr(v int) *int    { return &v }
func boolPtr(v bool) *bool { return &v }

// ResolveEngine resolves "auto" (or empty) against sqlc.yaml sets.
func ResolveEngine(cfgEngine string, p *Project) string {
	e := strings.ToLower(strings.TrimSpace(cfgEngine))
	if e == "postgres" || e == "postgresql" {
		return "postgres"
	}
	if e == "sqlite" {
		return "sqlite"
	}
	if p != nil {
		for _, s := range p.Sets {
			se := strings.ToLower(strings.TrimSpace(s.Engine))
			if se == "postgresql" || se == "postgres" {
				return "postgres"
			}
		}
	}
	return "sqlite"
}

// ResolveConfigPath locates plothole.yaml or plothole.yml in the current directory when path is empty.
func ResolveConfigPath(path string) (string, error) {
	if path != "" {
		abs, err := filepath.Abs(path)
		if err != nil {
			return "", err
		}
		if _, err := os.Stat(abs); err != nil {
			return "", fmt.Errorf("config %s: %w", path, err)
		}
		return abs, nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for _, name := range []string{"plothole.yaml", "plothole.yml"} {
		cand := filepath.Join(cwd, name)
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand, nil
		}
	}
	return "", fmt.Errorf("plothole.yaml not found in %s (run `plothole init` or pass -c FILE)", cwd)
}

// LoadConfig reads, defaults, and strictly validates a plothole.yaml configuration file.
func LoadConfig(path string) (*Config, error) {
	resolved, err := ResolveConfigPath(path)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(resolved)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", resolved, err)
	}
	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("config %s: empty file", resolved)
		}
		return nil, fmt.Errorf("config %s: %w", resolved, err)
	}
	cfg.Path = resolved
	cfg.Dir = filepath.Dir(resolved)
	if err := cfg.applyDefaultsAndValidate(); err != nil {
		return nil, fmt.Errorf("config %s: %w", resolved, err)
	}
	return &cfg, nil
}

func (c *Config) applyDefaultsAndValidate() error {
	if c.Version != CurrentConfigVersion {
		return fmt.Errorf("unsupported version %d (expected %d)", c.Version, CurrentConfigVersion)
	}
	if c.Module == "" {
		c.Module = "."
	}
	c.Module = resolveRel(c.Dir, c.Module)
	if c.Invariants != "" {
		c.Invariants = resolveRel(c.Dir, c.Invariants)
	}
	if c.Hooks != "" {
		c.Hooks = resolveRel(c.Dir, c.Hooks)
		if err := checkHooksDir(c.Hooks, c.Module); err != nil {
			return fmt.Errorf("hooks: %w", err)
		}
	}
	if c.Output.ArtifactsDir != "" {
		c.Output.ArtifactsDir = resolveRel(c.Dir, c.Output.ArtifactsDir)
	}

	if c.Engine == "" {
		c.Engine = "auto"
	}
	c.Engine = strings.ToLower(strings.TrimSpace(c.Engine))
	switch c.Engine {
	case "auto", "sqlite", "postgres":
	default:
		return fmt.Errorf("engine: invalid value %q (valid: auto, sqlite, postgres)", c.Engine)
	}

	if c.Postgres.DSNEnv == "" {
		c.Postgres.DSNEnv = "PLOTHOLE_PG_DSN"
	}
	c.Postgres.DSNEnv = strings.TrimSpace(c.Postgres.DSNEnv)
	if !reConfigIdent.MatchString(c.Postgres.DSNEnv) {
		return fmt.Errorf("postgres.dsn_env: invalid env var name %q", c.Postgres.DSNEnv)
	}
	if c.Postgres.MaxWorkers < 0 {
		return fmt.Errorf("postgres.max_workers must be >= 0")
	}
	if c.Postgres.MaxWorkers == 0 {
		c.Postgres.MaxWorkers = 4
	}
	if c.Postgres.IntraTxRaces == nil {
		c.Postgres.IntraTxRaces = boolPtr(true)
	}
	if c.Postgres.LockTimeout == "" {
		c.Postgres.LockTimeout = "2s"
	}
	ltDur, err := time.ParseDuration(c.Postgres.LockTimeout)
	if err != nil {
		return fmt.Errorf("postgres.lock_timeout: %w", err)
	}
	if ltDur <= 0 {
		return fmt.Errorf("postgres.lock_timeout must be > 0")
	}
	c.LockTimeoutDuration = ltDur

	if c.Entries.Include != "" {
		if _, err := regexp.Compile(c.Entries.Include); err != nil {
			return fmt.Errorf("entries.include: %w", err)
		}
	}
	if c.Entries.Exclude != "" {
		if _, err := regexp.Compile(c.Entries.Exclude); err != nil {
			return fmt.Errorf("entries.exclude: %w", err)
		}
	}

	if c.Search.ReachDepth == nil {
		c.Search.ReachDepth = intPtr(10)
	}
	if c.Search.ReachStates == nil {
		c.Search.ReachStates = intPtr(800)
	}
	if c.Search.MaxSeeds == nil {
		c.Search.MaxSeeds = intPtr(2000)
	}
	if c.Search.MaxRuns == nil {
		c.Search.MaxRuns = intPtr(400000)
	}
	if c.Search.ArgVariants == nil {
		c.Search.ArgVariants = intPtr(16)
	}
	if c.Search.RaceStates == nil {
		c.Search.RaceStates = intPtr(40)
	}
	if *c.Search.ReachDepth < 0 {
		return fmt.Errorf("search.reach_depth must be >= 0")
	}
	if *c.Search.ReachStates < 0 {
		return fmt.Errorf("search.reach_states must be >= 0")
	}
	if *c.Search.MaxSeeds <= 0 {
		return fmt.Errorf("search.max_seeds must be > 0")
	}
	if *c.Search.MaxRuns <= 0 {
		return fmt.Errorf("search.max_runs must be > 0")
	}
	if *c.Search.ArgVariants <= 0 {
		return fmt.Errorf("search.arg_variants must be > 0")
	}
	if *c.Search.RaceStates < 0 {
		return fmt.Errorf("search.race_states must be >= 0")
	}
	if c.Search.Workers < 0 {
		return fmt.Errorf("search.workers must be >= 0")
	}
	if c.Search.Timeout == "" {
		c.Search.Timeout = "30m"
	}
	dur, err := time.ParseDuration(c.Search.Timeout)
	if err != nil {
		return fmt.Errorf("search.timeout: %w", err)
	}
	if dur < 0 {
		return fmt.Errorf("search.timeout must be >= 0")
	}
	c.TimeoutDuration = dur

	if len(c.Checks.Idempotency) > 0 {
		norm := make([]string, len(c.Checks.Idempotency))
		for i, pat := range c.Checks.Idempotency {
			pat = strings.TrimSpace(pat)
			if pat == "" {
				return fmt.Errorf("checks.idempotency[%d]: empty pattern", i)
			}
			if _, err := regexp.Compile(pat); err != nil {
				return fmt.Errorf("checks.idempotency[%d] (%q): %w", i, pat, err)
			}
			norm[i] = pat
		}
		c.Checks.Idempotency = norm
	}

	c.Checks.Clock.Step = strings.TrimSpace(c.Checks.Clock.Step)
	if c.Checks.Clock.Step != "" {
		cd, err := time.ParseDuration(c.Checks.Clock.Step)
		if err != nil {
			return fmt.Errorf("checks.clock.step: %w", err)
		}
		if cd <= 0 {
			return fmt.Errorf("checks.clock.step must be > 0")
		}
		c.Checks.Clock.StepDuration = cd
		if c.Checks.Clock.MaxSteps == nil {
			c.Checks.Clock.MaxSteps = intPtr(2)
		}
	}
	if c.Checks.Clock.MaxSteps != nil && *c.Checks.Clock.MaxSteps < 0 {
		return fmt.Errorf("checks.clock.max_steps must be >= 0")
	}

	if c.Policy.FailOn == nil {
		c.Policy.FailOn = []string{"reachable", "race", "partial", "idempotency", "fault"}
	}
	validFailOn := map[string]bool{"reachable": true, "race": true, "legal": true, "partial": true, "idempotency": true, "fault": true, "stuck": true, "weak": true, "uncovered": true}
	for i, f := range c.Policy.FailOn {
		f = strings.ToLower(strings.TrimSpace(f))
		if !validFailOn[f] {
			return fmt.Errorf("policy.fail_on: invalid value %q (valid: reachable, race, legal, partial, idempotency, fault, stuck, weak, uncovered)", f)
		}
		c.Policy.FailOn[i] = f
	}
	for i, ig := range c.Policy.Ignore {
		c.Policy.Ignore[i] = strings.TrimSpace(ig)
	}

	if c.Output.Format == "" {
		c.Output.Format = "text"
	}
	c.Output.Format = strings.ToLower(strings.TrimSpace(c.Output.Format))
	if !slices.Contains(OutputFormats, c.Output.Format) {
		return fmt.Errorf("output.format: invalid value %q (valid: %s)", c.Output.Format, strings.Join(OutputFormats, ", "))
	}

	if len(c.Seeds.Files) > 0 {
		norm := make([]string, len(c.Seeds.Files))
		for i, f := range c.Seeds.Files {
			f = strings.TrimSpace(f)
			if f == "" {
				return fmt.Errorf("seeds.files[%d]: empty path", i)
			}
			norm[i] = resolveRel(c.Dir, f)
		}
		c.Seeds.Files = norm
	}

	if len(c.Seeds.ColumnValues) > 0 {
		norm := make(map[string][]string, len(c.Seeds.ColumnValues))
		for k, vals := range c.Seeds.ColumnValues {
			nk, err := validateTableCol(k)
			if err != nil {
				return fmt.Errorf("seeds.column_values[%q]: %w", k, err)
			}
			if _, dup := norm[nk]; dup {
				return fmt.Errorf("seeds.column_values: duplicate key %q", nk)
			}
			if len(vals) == 0 {
				return fmt.Errorf("seeds.column_values[%q]: must have at least one value", k)
			}
			norm[nk] = append([]string(nil), vals...)
		}
		c.Seeds.ColumnValues = norm
	}

	if len(c.State.LogTables) > 0 {
		norm := make([]string, len(c.State.LogTables))
		for i, t := range c.State.LogTables {
			t = strings.ToLower(strings.TrimSpace(t))
			if !reConfigIdent.MatchString(t) {
				return fmt.Errorf("state.log_tables[%d]: invalid table name %q", i, c.State.LogTables[i])
			}
			norm[i] = t
		}
		c.State.LogTables = norm
	}

	if len(c.State.NumericBuckets) > 0 {
		norm := make(map[string][]float64, len(c.State.NumericBuckets))
		for k, ts := range c.State.NumericBuckets {
			nk, err := validateTableCol(k)
			if err != nil {
				return fmt.Errorf("state.numeric_buckets[%q]: %w", k, err)
			}
			if _, dup := norm[nk]; dup {
				return fmt.Errorf("state.numeric_buckets: duplicate key %q", nk)
			}
			if len(ts) == 0 {
				return fmt.Errorf("state.numeric_buckets[%q]: must have at least one threshold", k)
			}
			cp := make([]float64, len(ts))
			for i, v := range ts {
				if math.IsNaN(v) || math.IsInf(v, 0) {
					return fmt.Errorf("state.numeric_buckets[%q]: threshold must be finite", k)
				}
				cp[i] = v
			}
			sort.Float64s(cp)
			dedup := cp[:0]
			for _, v := range cp {
				if len(dedup) == 0 || dedup[len(dedup)-1] != v {
					dedup = append(dedup, v)
				}
			}
			norm[nk] = dedup
		}
		c.State.NumericBuckets = norm
	}

	if len(c.Inputs) > 0 {
		for k, lists := range c.Inputs {
			if strings.TrimSpace(k) == "" {
				return fmt.Errorf("inputs: empty entrypoint key")
			}
			for i, combo := range lists {
				for j, arg := range combo {
					if _, err := json.Marshal(arg); err != nil {
						return fmt.Errorf("inputs[%q][%d][%d]: %w", k, i, j, err)
					}
				}
			}
		}
	}

	return nil
}

var reConfigIdent = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

func validateTableCol(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	parts := strings.Split(s, ".")
	if len(parts) != 2 || !reConfigIdent.MatchString(parts[0]) || !reConfigIdent.MatchString(parts[1]) {
		return "", fmt.Errorf("expected table.col format")
	}
	return strings.ToLower(parts[0]) + "." + strings.ToLower(parts[1]), nil
}

func resolveRel(baseDir, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Clean(filepath.Join(baseDir, p))
}

// CheckOptsFromConfig converts a validated Config into CheckOpts.
func (c *Config) CheckOpts() CheckOpts {
	return CheckOpts{
		Engine:         c.Engine,
		Postgres:       c.Postgres,
		InvFile:        c.Invariants,
		MaxRuns:        *c.Search.MaxRuns,
		MaxSeeds:       *c.Search.MaxSeeds,
		Workers:        c.Search.Workers,
		Out:            c.Output.ArtifactsDir,
		Timeout:        c.TimeoutDuration,
		Reach:          *c.Search.ReachDepth,
		ReachMax:       *c.Search.ReachStates,
		Race:           *c.Search.RaceStates,
		Entries:        c.Entries.Include,
		EntriesExclude: c.Entries.Exclude,
		NoLegal:        c.Search.NoLegal,
		Synthesize:     c.Search.Synthesize == nil || *c.Search.Synthesize,
		Faults:         c.Search.Faults == nil || *c.Search.Faults,
		ArgVariants:    *c.Search.ArgVariants,
		Checks:         c.Checks,
		Policy:         c.Policy,
		ColumnValues:   c.Seeds.ColumnValues,
		SeedFiles:      append([]string(nil), c.Seeds.Files...),
		OnlySeedFiles:  c.Seeds.OnlyFiles,
		ExplicitInputs: c.Inputs,
		LogTables:      c.State.LogTables,
		NumericBuckets: c.State.NumericBuckets,
	}
}

const initConfigTemplate = `version: 1
module: .
invariants: invariants.sql

entries:
  include: ""
  exclude: ""

search:
  reach_depth: 10
  reach_states: 800
  max_seeds: 2000
  max_runs: 400000
  arg_variants: 16
  race_states: 40
  no_legal: false
  workers: 0
  timeout: 30m

policy:
  fail_on:
    - reachable
    - race
    - partial
    - idempotency
    - fault
  ignore: []

output:
  format: text
  artifacts_dir: ""
`

const initInvariantsStub = `-- Invariants file for plothole.
-- Each block is a SQL violation query that must return 0 rows when the rule holds.
-- The first column identifies the offending row.
--
-- Example:
-- -- name: example_rule
-- -- Describe the business invariant here.
-- SELECT id FROM some_table WHERE status = 'invalid';
`

// InitConfig creates plothole.yaml (and an invariants.sql stub if missing) in dir.
func InitConfig(dir string, force bool) (cfgPath string, invCreated bool, err error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", false, err
	}
	if _, err := LoadProject(abs); err != nil {
		return "", false, fmt.Errorf("cannot initialize plothole in %s: %w", abs, err)
	}
	cfgPath = filepath.Join(abs, "plothole.yaml")
	if !force {
		if _, err := os.Stat(cfgPath); err == nil {
			return "", false, fmt.Errorf("%s already exists (pass -force to overwrite)", cfgPath)
		}
	}
	if err := os.WriteFile(cfgPath, []byte(initConfigTemplate), 0o644); err != nil {
		return "", false, err
	}
	invPath := filepath.Join(abs, "invariants.sql")
	if _, err := os.Stat(invPath); errors.Is(err, os.ErrNotExist) {
		if err := os.WriteFile(invPath, []byte(initInvariantsStub), 0o644); err != nil {
			return cfgPath, false, err
		}
		invCreated = true
	}
	return cfgPath, invCreated, nil
}
