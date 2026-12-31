package plothole

import (
	"fmt"
	"html"
	"io"
	"strings"
	"time"
)

// FormatMarkdown writes the outcome of a check for a page such as a CI job summary: the verdict, a
// table of the findings and, folded, how to reach each one.
func FormatMarkdown(w io.Writer, r *Report) error {
	verdict := "✅ passed"
	switch {
	case r.Failed:
		verdict = "❌ failed: " + strings.Join(r.FailReasons, ", ")
	case r.HasInfraError():
		verdict = "⚠️ could not check everything"
	}
	if _, err := fmt.Fprintf(w, "## plothole %s\n\n", verdict); err != nil {
		return err
	}
	return MarkdownFindings(w, r)
}

// MarkdownFindings is FormatMarkdown without the verdict.
func MarkdownFindings(w io.Writer, r *Report) error {
	s := r.Summary
	head := fmt.Sprintf("%d invariants · %d entrypoints · %d actions · %d runs · %d states reached, %d expanded · %s",
		s.Invariants, s.Entrypoints, s.Actions, s.Runs, r.Reachability.Reached, r.Reachability.Expanded,
		(time.Duration(s.TotalMS) * time.Millisecond).Round(time.Second))
	if r.Partial {
		head += " · **PARTIAL** (budget spent)"
	}
	if q := r.Reachability.Queued; q > 0 {
		head += fmt.Sprintf(" · reach budget exhausted (%d states unexpanded)", q)
	}
	fmt.Fprintf(w, "%s\n\n", head)

	type detail struct{ title, body string }
	var rows [][3]string
	var details []detail
	add := func(ignored bool, finding, rule, where string) {
		if ignored {
			finding = "IGNORED " + finding
		}
		rows = append(rows, [3]string{finding, rule, where})
	}
	explain := func(title string, lines ...string) {
		details = append(details, detail{title, strings.Join(lines, "\n")})
	}

	for _, u := range r.Unjudged {
		add(false, "NOT CHECKED", u.Invariant, "its query failed: "+oneLine(u.Err))
	}
	for _, v := range r.Violations {
		var by, lines []string
		steps := 0 // of the shortest way there
		if v.Doc != "" {
			lines = append(lines, v.Doc)
		}
		for _, b := range v.By {
			by = append(by, b.Entry)
			best := b.best()
			if best == nil {
				continue
			}
			if n := len(best.Trace) + 1; best.Reachable && (steps == 0 || n < steps) {
				steps = n
			}
			lines = append(lines, b.heading())
			for _, l := range best.lines(b.EntryPos) {
				lines = append(lines, "  "+l)
			}
		}
		finding, where := "VIOLATED (legal pre-state only)", strings.Join(by, ", ")
		if v.Reachable {
			finding = "VIOLATED (reachable)"
			if steps > 0 {
				where += fmt.Sprintf(" (%d steps)", steps)
			}
		}
		add(v.Ignored, finding, v.Invariant, where)
		if len(lines) > 0 {
			explain(v.Invariant, lines...)
		}
	}
	for _, x := range r.Races {
		add(x.Ignored, "RACE", x.Invariant, x.EntryA+" ‖ "+x.EntryB)
		explain(x.Invariant+" (race)", x.lines()...)
	}
	for _, f := range r.Faults {
		tag, what := f.verdict()
		add(false, tag, strings.Join(f.Violations, ", "), f.Entry+" when "+f.Statement+" fails")
		explain(tag+": "+what, f.lines()...)
	}
	for _, x := range r.Idempotency {
		add(false, "NON-IDEMPOTENT", strings.Join(x.Violations, ", "), x.Entry)
		explain("NON-IDEMPOTENT: "+x.heading(), x.lines()...)
	}
	for _, l := range r.Leaves {
		tag, what := l.verdict()
		add(false, tag, l.Name, what)
		if lines := l.lines(); len(lines) > 0 {
			explain(l.Name, lines...)
		}
	}
	if len(r.InitialStates) > 0 {
		var lines []string
		for _, st := range r.InitialStates {
			lines = append(lines, st.lines()...)
		}
		explain("starting states of the findings", lines...)
	}
	for _, c := range r.Covers {
		if c.Err != "" {
			add(c.Ignored, "COVER FAILED", c.Name, oneLine(c.Err))
		} else if !c.Covered {
			add(c.Ignored, "UNCOVERED", c.Name, "no reached state shows it")
		}
	}
	for _, h := range r.Holds {
		finding := "HOLDS (in scope)"
		if h.Strength == "weak" {
			finding = "HOLDS (weak)"
		}
		add(false, finding, h.Invariant, fmt.Sprintf("%d of %d writers completed from reachable states", h.ReachableEntries, h.WriterEntries))
	}

	if len(rows) > 0 {
		fmt.Fprint(w, "| finding | rule | where |\n|---|---|---|\n")
		for _, row := range rows {
			rule := "—"
			if row[1] != "" {
				rule = "<code>" + markdownCell(row[1]) + "</code>"
			}
			fmt.Fprintf(w, "| %s | %s | %s |\n", row[0], rule, markdownCell(row[2]))
		}
	}
	for _, d := range details {
		fmt.Fprintf(w, "\n<details><summary><code>%s</code></summary>\n\n```text\n%s\n```\n</details>\n", html.EscapeString(d.title), strings.ReplaceAll(d.body, "```", "'''"))
	}
	var notes []string
	for _, e := range r.HarnessErrors {
		notes = append(notes, fmt.Sprintf("harness error (%d runs): %s", e.Count, e.Message))
	}
	for _, e := range r.SeedErrors {
		notes = append(notes, "pre-state failed to load: "+e)
	}
	for _, u := range r.Unwired {
		notes = append(notes, "not run: "+u.Entry+": "+u.Reason)
	}
	notes = append(notes, r.Warnings...)
	if len(notes) > 0 {
		fmt.Fprintln(w)
	}
	for _, n := range notes {
		fmt.Fprintf(w, "- %s\n", html.EscapeString(strings.Join(strings.Fields(n), " ")))
	}
	_, err := fmt.Fprintln(w)
	return err
}

// best is the shortest example, a reachable one if there is any.
func (by ReportViolationBy) best() *ReportExample {
	var best *ReportExample
	for i := range by.Examples {
		ex := &by.Examples[i]
		if best == nil || ex.Reachable && !best.Reachable || ex.Reachable == best.Reachable && len(ex.Trace) < len(best.Trace) {
			best = ex
		}
	}
	return best
}

// markdownCell keeps text from the target from ending the cell or being read as markup.
func markdownCell(s string) string {
	s = html.EscapeString(strings.Join(strings.Fields(s), " "))
	return strings.NewReplacer("|", "&#124;", "`", "&#96;", "*", "&#42;", "[", "&#91;", `\`, "&#92;").Replace(s)
}
