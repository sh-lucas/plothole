package plothole

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/mod/modfile"
	"gopkg.in/yaml.v3"
)

// Project is what the tool knows about a Go + sqlc module without any configuration:
// the module path, the sqlc query sets and the schema files.
type Project struct {
	Dir        string
	ModulePath string
	Sets       []*SQLCSet
	Queries    map[string]*Query // key: generated package path + "." + query name
	SchemaSQL  []string          // schema files, in apply order
	Hooks      map[string]string // external hook files: the path in the module each stands for -> the file
}

// SQLCSet is one entry of sqlc.yaml (sql: [...]).
type SQLCSet struct {
	Engine  string
	Queries []string
	Schema  []string
	OutDir  string
	PkgPath string
}

// Query is a named sqlc query.
type Query struct {
	Name    string
	Cmd     string
	SQL     string
	PkgPath string
	File    string
	Line    int
	DML     []*DML // everything the statement writes; none for reads
	Reads   []string
}

func (q *Query) Key() string { return q.PkgPath + "." + q.Name }

func LoadProject(dir string) (*Project, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	p := &Project{Dir: abs, Queries: map[string]*Query{}}
	mod, err := os.ReadFile(filepath.Join(abs, "go.mod"))
	if err != nil {
		return nil, fmt.Errorf("go.mod: %w", err)
	}
	p.ModulePath = modfile.ModulePath(mod)
	if p.ModulePath == "" {
		return nil, fmt.Errorf("go.mod: missing module directive")
	}
	if err := p.loadSQLC(); err != nil {
		return nil, err
	}
	return p, nil
}

func asList(v any) []string {
	switch x := v.(type) {
	case string:
		return []string{x}
	case []any:
		var out []string
		for _, e := range x {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func (p *Project) loadSQLC() error {
	var raw []byte
	var err error
	for _, n := range []string{"sqlc.yaml", "sqlc.yml", "sqlc.json"} {
		raw, err = os.ReadFile(filepath.Join(p.Dir, n))
		if err == nil {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("sqlc config not found in %s", p.Dir)
	}
	var cfg struct {
		SQL []map[string]any `yaml:"sql"`
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return fmt.Errorf("sqlc config: %w", err)
	}
	schemaSeen := map[string]bool{}
	for _, e := range cfg.SQL {
		s := &SQLCSet{}
		s.Engine, _ = e["engine"].(string)
		s.Queries = asList(e["queries"])
		s.Schema = asList(e["schema"])
		if gen, ok := e["gen"].(map[string]any); ok {
			if g, ok := gen["go"].(map[string]any); ok {
				s.OutDir, _ = g["out"].(string)
			}
		}
		if s.OutDir == "" {
			continue
		}
		cleanOut := filepath.ToSlash(filepath.Clean(s.OutDir))
		if cleanOut == "." {
			s.PkgPath = p.ModulePath
		} else {
			s.PkgPath = p.ModulePath + "/" + cleanOut
		}
		p.Sets = append(p.Sets, s)
		for _, q := range s.Queries {
			files, err := expandSQLPaths(filepath.Join(p.Dir, q))
			if err != nil {
				return err
			}
			for _, f := range files {
				qs, err := parseQueryFile(f, s.PkgPath)
				if err != nil {
					return err
				}
				for _, qq := range qs {
					rel, _ := filepath.Rel(p.Dir, qq.File)
					qq.File = rel
					p.Queries[qq.Key()] = qq
				}
			}
		}
		for _, sc := range s.Schema {
			files, err := expandSQLPaths(filepath.Join(p.Dir, sc))
			if err != nil {
				return err
			}
			for _, f := range files {
				if !schemaSeen[f] {
					schemaSeen[f] = true
					p.SchemaSQL = append(p.SchemaSQL, f)
				}
			}
		}
	}
	return nil
}

func expandSQLPaths(path string) ([]string, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return []string{path}, nil
	}
	ents, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		lower := strings.ToLower(e.Name())
		if strings.HasSuffix(lower, ".sql") && !strings.HasSuffix(lower, ".down.sql") {
			out = append(out, filepath.Join(path, e.Name()))
		}
	}
	sort.Strings(out)
	return out, nil
}

var reQueryName = regexp.MustCompile(`^--\s*name:\s*(\w+)\s+:(\w+)`)

func parseQueryFile(path, pkg string) ([]*Query, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []*Query
	var cur *Query
	var body []string
	flush := func() {
		if cur != nil {
			cur.SQL = strings.TrimSpace(strings.Join(body, "\n"))
			cur.DML, cur.Reads = ParseStatement(cur.SQL)
			out = append(out, cur)
		}
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	ln := 0
	for sc.Scan() {
		ln++
		line := sc.Text()
		if m := reQueryName.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			flush()
			cur = &Query{Name: m[1], Cmd: m[2], PkgPath: pkg, File: path, Line: ln}
			body = nil
			continue
		}
		if cur != nil {
			body = append(body, line)
		}
	}
	flush()
	return out, sc.Err()
}

// SchemaSQLText returns the schema files' contents with goose/dbmate "down" sections removed.
func (p *Project) SchemaSQLText() ([]string, error) {
	var out []string
	for _, f := range p.SchemaSQL {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		out = append(out, stripDown(string(b)))
	}
	return out, nil
}

func stripDown(s string) string {
	lines := strings.Split(s, "\n")
	var keep []string
	down := false
	for _, l := range lines {
		t := strings.ToLower(strings.TrimSpace(l))
		if strings.HasPrefix(t, "-- +goose down") || strings.HasPrefix(t, "-- migrate:down") {
			down = true
		}
		if strings.HasPrefix(t, "-- +goose up") || strings.HasPrefix(t, "-- migrate:up") {
			down = false
		}
		if !down {
			keep = append(keep, l)
		}
	}
	return strings.Join(keep, "\n")
}
