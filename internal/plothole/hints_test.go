package plothole

import (
	"context"
	"os"
	"regexp"
	"strings"
	"testing"
)

func TestParseCheckHints(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	for _, tc := range []struct {
		def, col string
		want     colHint
	}{
		{`CHECK ((amount > 0))`, "amount", colHint{Min: f(1)}},
		{`CHECK (((amount)::numeric > (0)::numeric))`, "amount", colHint{Min: f(1)}},
		{`CHECK (((duration_minutes >= 1) AND (duration_minutes <= 1440)))`, "duration_minutes", colHint{Min: f(1), Max: f(1440)}},
		{`CREATE TABLE t (n INTEGER CHECK (n BETWEEN 2 AND 9))`, "n", colHint{Min: f(2), Max: f(9)}},
		{`CHECK ((currency ~ '^[A-Z]{3}$'::text))`, "currency", colHint{Pattern: "^[A-Z]{3}$"}},
		{`CHECK (((currency)::text ~ '^[A-Z]{3}$'::text))`, "currency", colHint{Pattern: "^[A-Z]{3}$"}},
		{`CHECK ((char_length(code) = 4))`, "code", colHint{MinLen: 4, MaxLen: 4}},
		{`CHECK ((length(btrim(name)) > 2))`, "name", colHint{MinLen: 3}},
		{`CHECK (0 < qty)`, "qty", colHint{Min: f(1)}},
		{`CHECK (NOT (amount > 0))`, "amount", colHint{}},
		{`CREATE TABLE t (n INTEGER DEFAULT 5, m INTEGER)`, "n", colHint{}},
	} {
		got := parseCheckHints(tc.def)[tc.col]
		same := func(a, b *float64) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
		if !same(got.Min, tc.want.Min) || !same(got.Max, tc.want.Max) || got.MinLen != tc.want.MinLen || got.MaxLen != tc.want.MaxLen || got.Pattern != tc.want.Pattern {
			t.Errorf("%s: %s = %+v, want %+v", tc.def, tc.col, got, tc.want)
		}
	}
}

func TestSamplePattern(t *testing.T) {
	for _, p := range []string{`^[A-Z]{3}$`, `^\+[1-9][0-9]{7,14}$`, `^(open|closed)$`, `^[a-z0-9]+(-[a-z0-9]+)*$`, `^#[0-9a-fA-F]{6}$`} {
		seen := map[string]bool{}
		for n := 1; n <= 3; n++ {
			s, ok := samplePattern(p, n)
			if !ok || !regexp.MustCompile(p).MatchString(s) {
				t.Errorf("samplePattern(%q, %d) = %q, %v", p, n, s, ok)
			}
			seen[s] = true
		}
		if !strings.Contains(p, "|") && len(seen) != 3 {
			t.Errorf("samplePattern(%q): rows share values %v", p, seen)
		}
	}
	if s, ok := samplePattern(`^a(?!b)`, 1); ok {
		t.Errorf("unsupported pattern sampled as %q", s)
	}
}

// Postgres refuses what column types do not tell: identity columns, bounded amounts and
// constraints that only fire at COMMIT.
func TestSeedGenDeferredAndIdentityPG(t *testing.T) {
	dsn := os.Getenv("PLOTHOLE_PG_DSN")
	if dsn == "" {
		t.Skip("PLOTHOLE_PG_DSN not set")
	}
	const base = `
		CREATE TABLE head (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, state text NOT NULL CHECK (state IN ('a','b')), qty int NOT NULL CHECK (qty > 3), twice int GENERATED ALWAYS AS (qty * 2) STORED);
		CREATE TABLE line (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, head_id bigint NOT NULL REFERENCES head(id), kind text NOT NULL CHECK (kind IN ('x','y')));
		CREATE FUNCTION need_line() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
			IF NOT EXISTS (SELECT 1 FROM line WHERE head_id = NEW.id) THEN RAISE EXCEPTION 'head without line'; END IF; RETURN NULL; END $$;`
	inv := `SELECT h.id FROM head h JOIN line l ON l.head_id = h.id WHERE h.state = 'a' AND l.kind = 'nope'`
	gen := func(schema string) ([]Seed, *SeedSpace) {
		t.Helper()
		env, s, err := NewPGRunEnv(context.Background(), dsn, []string{schema})
		if err != nil {
			t.Fatal(err)
		}
		defer env.Cleanup()
		db, closeDB, err := env.OpenSeedDB(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer closeDB()
		g := &SeedGen{S: s, Invs: []*Invariant{{Name: "i", SQL: inv, Refs: Refs(inv)}}, Dialect: "postgres", Now: "2026-01-01 00:00:00", MaxChildren: 2, MaxSeeds: 100, MaxCand: 1000}
		seeds, sp, err := g.Initials(db)
		if err != nil {
			t.Fatal(err)
		}
		return seeds, sp
	}

	seeds, sp := gen(base)
	if sp.Legal == 0 || sp.Refused != "" {
		t.Fatalf("identity and bounded columns: legal=%d refused=%q", sp.Legal, sp.Refused)
	}
	if all := strings.Join(seeds[0].Stmts, "\n"); !strings.Contains(all, "OVERRIDING SYSTEM VALUE") || strings.Contains(all, "twice") || !strings.Contains(all, ",4)") {
		t.Errorf("unexpected seed:\n%s", all)
	}

	seeds, sp = gen(base + `CREATE CONSTRAINT TRIGGER t AFTER INSERT ON head DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION need_line();`)
	if len(seeds) == 0 || !seeds[0].Initial || seeds[0].Name != "empty" {
		t.Fatalf("a head without lines cannot be committed, so the search must start empty; got %+v", seeds)
	}
	for _, s := range seeds[1:] {
		if !strings.Contains(strings.Join(s.Stmts, "\n"), `"line"`) {
			t.Errorf("seed %s would be refused at COMMIT: %v", s.Name, s.Stmts)
		}
	}
}
