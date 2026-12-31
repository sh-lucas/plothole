package plothole

import (
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"
)

// Wiring hooks (PlotholeNew<Type>, PlotholeSeed, ...) may live outside the module, in the directory
// `hooks:` names. It mirrors the module: hooks/internal/store/x.go is compiled as if it were
// internal/store/x.go, through the same overlay the harness uses, and the module stays untouched.

// checkHooksDir refuses a directory that is not there, or that Go would also compile as a package
// of the module.
func checkHooksDir(hooks, module string) error {
	st, err := os.Stat(hooks)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("%s is not a directory", hooks)
	}
	hooks, module = realPath(hooks), realPath(module)
	if _, inside := relInside(hooks, module); inside {
		return fmt.Errorf("%s contains the module: put the hooks in a directory of their own", hooks)
	}
	rel, inside := relInside(module, hooks)
	if inside && !slices.ContainsFunc(strings.Split(rel, "/"), goIgnoresDir) {
		return fmt.Errorf("%s is inside the module, where ./... would compile it as a package: move it out, or under a directory Go ignores, such as _hooks", rel)
	}
	return nil
}

// goIgnoresDir reports whether ./... skips directories of that name.
func goIgnoresDir(name string) bool {
	return strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".") || name == "testdata"
}

// realPath resolves symbolic links when it can.
func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// relInside returns path relative to dir, with slashes, and whether it is dir or something in it.
func relInside(dir, path string) (string, bool) {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return "", false
	}
	rel = filepath.ToSlash(rel)
	if rel == "." {
		return "", true
	}
	return rel, rel != ".." && !strings.HasPrefix(rel, "../")
}

// LoadProject loads the module of the config, with its external hooks.
func (c *Config) LoadProject() (*Project, error) {
	p, err := LoadProject(c.Module)
	if err != nil || c.Hooks == "" {
		return p, err
	}
	if err := p.addHooks(c.Hooks); err != nil {
		return nil, fmt.Errorf("hooks: %w", err)
	}
	return p, nil
}

// addHooks maps every .go file under dir to the place in the module it stands for.
func (p *Project) addHooks(dir string) error {
	hooks := map[string]string{}
	err := fs.WalkDir(os.DirFS(dir), ".", func(rel string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(rel, ".go") {
			return err
		}
		src, target := filepath.Join(dir, filepath.FromSlash(rel)), filepath.Join(p.Dir, filepath.FromSlash(rel))
		switch {
		case strings.HasSuffix(rel, "_test.go"):
			return fmt.Errorf("%s: a _test.go file is not part of the package, so it cannot hold hooks", src)
		case d.Name() == "zz_plothole_gen.go" || slices.Contains(strings.Split(rel, "/"), "zzplothole"):
			return fmt.Errorf("%s: that name is reserved for the code plothole generates", src)
		}
		pkgDir := filepath.Dir(target)
		there, _ := os.ReadDir(pkgDir)
		if !slices.ContainsFunc(there, func(e fs.DirEntry) bool { return !e.IsDir() && strings.HasSuffix(e.Name(), ".go") }) {
			return fmt.Errorf("%s: the module has no Go package in %s (the hooks directory mirrors the module's)", src, pkgDir)
		}
		if _, err := os.Lstat(target); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%s would replace %s: a hook file only adds to the package, rename it", src, target)
		}
		// a syntax error is left to the compiler, which reports it better
		if f, err := parser.ParseFile(token.NewFileSet(), src, nil, parser.PackageClauseOnly); err == nil && f.Name.Name == "main" {
			return fmt.Errorf("%s: package main cannot be imported, so the harness would never call its hooks", src)
		}
		hooks[target] = src
		return nil
	})
	if err != nil {
		return err
	}
	if len(hooks) == 0 {
		return fmt.Errorf("%s has no .go file", dir)
	}
	p.Hooks = hooks
	return nil
}

// hookOverlay is the content of the hook files, for packages.Load.
func (p *Project) hookOverlay() (map[string][]byte, error) {
	if len(p.Hooks) == 0 {
		return nil, nil
	}
	out := map[string][]byte{}
	for target, src := range p.Hooks {
		b, err := os.ReadFile(src)
		if err != nil {
			return nil, fmt.Errorf("hooks: %w", err)
		}
		out[target] = b
	}
	return out, nil
}

// hooksCompiled fails when a hook file did not make it into any package: silently ignored, its
// absence would only show as unwired entrypoints.
func (p *Project) hooksCompiled(pkgs []*packages.Package) error {
	compiled := map[string]bool{}
	packages.Visit(pkgs, nil, func(pk *packages.Package) {
		for _, f := range pk.CompiledGoFiles {
			compiled[f] = true
		}
	})
	var left []string
	for target, src := range p.Hooks {
		if !compiled[target] {
			left = append(left, src)
		}
	}
	if len(left) == 0 {
		return nil
	}
	slices.Sort(left)
	return fmt.Errorf("hooks: not compiled into any package of the module: %s (check the //go:build line, which may only ask for the plothole tag, and the _GOOS/_GOARCH ending of the name)", strings.Join(left, ", "))
}

// hookPaths rewrites the places hook files stand for, in messages of the go command, to the files
// the person can open.
func (p *Project) hookPaths(msg string) string {
	for target, src := range p.Hooks {
		rel, _ := filepath.Rel(p.Dir, target)
		re := regexp.MustCompile(`(^|[^\w./-])(?:` + regexp.QuoteMeta(target) + `|(?:\./)?` + regexp.QuoteMeta(rel) + `)(\W|$)`)
		msg = re.ReplaceAllStringFunc(msg, func(m string) string {
			g := re.FindStringSubmatch(m)
			return g[1] + src + g[2]
		})
	}
	return msg
}
