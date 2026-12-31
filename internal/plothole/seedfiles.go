package plothole

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// LoadSeedFiles reads one or more SQL seed files into initial Seeds.
// Each file without `-- name:` headers produces one seed named `file:<basename>`.
// A file containing `-- name: <seed_name>` blocks produces one seed per block named `file:<seed_name>`.
func LoadSeedFiles(paths []string) ([]Seed, error) {
	var out []Seed
	seenNames := map[string]bool{}
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read seed file %s: %w", path, err)
		}
		text := string(raw)
		hasNamed := false
		for _, line := range strings.Split(text, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "-- name:") {
				hasNamed = true
				break
			}
		}
		if !hasNamed {
			stmts := splitSQLStatements(text)
			if len(stmts) == 0 {
				return nil, fmt.Errorf("seed file %s: contains no SQL statements", path)
			}
			base := filepath.Base(path)
			name := "file:" + base
			if seenNames[name] {
				for k := 2; ; k++ {
					cand := fmt.Sprintf("file:%s#%d", base, k)
					if !seenNames[cand] {
						name = cand
						break
					}
				}
			}
			seenNames[name] = true
			out = append(out, Seed{Name: name, Stmts: stmts, Initial: true, File: path})
			continue
		}

		var curName string
		var body []string
		flush := func() error {
			if curName == "" {
				if len(splitSQLStatements(strings.Join(body, "\n"))) > 0 {
					return fmt.Errorf("seed file %s: SQL statements before first -- name: header", path)
				}
				body = nil
				return nil
			}
			stmts := splitSQLStatements(strings.Join(body, "\n"))
			if len(stmts) == 0 {
				return fmt.Errorf("seed file %s: seed %q contains no SQL statements", path, curName)
			}
			fullName := "file:" + curName
			if seenNames[fullName] {
				return fmt.Errorf("seed file %s: duplicate seed name %q", path, curName)
			}
			seenNames[fullName] = true
			out = append(out, Seed{Name: fullName, Stmts: stmts, Initial: true, File: path})
			body = nil
			return nil
		}

		for _, line := range strings.Split(text, "\n") {
			t := strings.TrimSpace(line)
			if strings.HasPrefix(t, "-- name:") {
				if err := flush(); err != nil {
					return nil, err
				}
				fields := strings.Fields(strings.TrimPrefix(t, "-- name:"))
				if len(fields) == 0 {
					return nil, fmt.Errorf("seed file %s: empty -- name: header", path)
				}
				curName = fields[0]
				continue
			}
			body = append(body, line)
		}
		if err := flush(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// splitSQLStatements splits a SQL script into individual statements on top-level semicolons,
// respecting single/double/backtick quotes, Postgres E'...' escapes, dollar-quoted strings
// ($tag$...$tag$), line comments (-- ...), and (possibly nested) block comments (/* ... */).
func splitSQLStatements(src string) []string {
	var out []string
	n := len(src)
	start := 0
	hasCode := false

	emit := func(end int) {
		if !hasCode {
			start = end
			return
		}
		stmt := strings.TrimSpace(src[start:end])
		if stmt != "" {
			out = append(out, stmt)
		}
		start = end
		hasCode = false
	}

	i := 0
	for i < n {
		c := src[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '-' && i+1 < n && src[i+1] == '-':
			i += 2
			for i < n && src[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < n && src[i+1] == '*':
			depth := 1
			i += 2
			for i < n && depth > 0 {
				if src[i] == '/' && i+1 < n && src[i+1] == '*' {
					depth++
					i += 2
				} else if src[i] == '*' && i+1 < n && src[i+1] == '/' {
					depth--
					i += 2
				} else {
					i++
				}
			}
		case (c == 'E' || c == 'e') && i+1 < n && src[i+1] == '\'' && (i == 0 || !isIdentChar(src[i-1])):
			hasCode = true
			i += 2
			for i < n {
				if src[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if src[i] == '\'' {
					if i+1 < n && src[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
		case c == '\'':
			hasCode = true
			i++
			for i < n {
				if src[i] == '\'' {
					if i+1 < n && src[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
		case c == '"' || c == '`':
			hasCode = true
			q := c
			i++
			for i < n {
				if src[i] == q {
					if i+1 < n && src[i+1] == q {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
		case c == '$':
			if tag, ok := matchDollarTag(src, i); ok {
				hasCode = true
				i += len(tag)
				if idx := strings.Index(src[i:], tag); idx >= 0 {
					i += idx + len(tag)
				} else {
					i = n
				}
			} else {
				hasCode = true
				i++
			}
		case c == ';':
			emit(i)
			i++
			start = i
		default:
			hasCode = true
			i++
		}
	}
	emit(n)
	return out
}

func matchDollarTag(src string, pos int) (string, bool) {
	if pos >= len(src) || src[pos] != '$' {
		return "", false
	}
	if pos > 0 && isIdentChar(src[pos-1]) {
		return "", false
	}
	j := pos + 1
	if j < len(src) && src[j] == '$' {
		return "$$", true
	}
	if j >= len(src) || !isIdentStart(src[j]) {
		return "", false
	}
	j++
	for j < len(src) && isIdentChar(src[j]) {
		j++
	}
	if j < len(src) && src[j] == '$' {
		return src[pos : j+1], true
	}
	return "", false
}
