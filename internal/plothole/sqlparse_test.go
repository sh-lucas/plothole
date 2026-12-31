package plothole

import (
	"slices"
	"testing"
)

// parseOne is ParseStatement for a statement that writes to one table at most.
func parseOne(t *testing.T, sql string) (*DML, []string) {
	t.Helper()
	writes, reads := ParseStatement(sql)
	switch len(writes) {
	case 0:
		return nil, reads
	case 1:
		return writes[0], reads
	}
	t.Fatalf("%q writes %d times", sql, len(writes))
	return nil, nil
}

func TestFromList(t *testing.T) {
	for _, tc := range []struct {
		sql    string
		tables []string
	}{
		{"SELECT o.id FROM orders o, payment p WHERE p.order_id = o.id", []string{"orders", "payment"}},
		{"SELECT 1 FROM a AS x, public.b y JOIN c ON c.id = f(x.id, y.id), ONLY d", []string{"a", "b", "c", "d"}},
		{"SELECT 1 FROM a, (SELECT n, m FROM b, c WHERE n IN (1, 2)) s, d", []string{"a", "b", "c", "d"}},
		{"SELECT 1 FROM (a CROSS JOIN b), LATERAL (SELECT 1 FROM c) x", []string{"a", "b", "c"}},
		{"SELECT 1 FROM a, json_each(a.items) i, b", []string{"a", "b"}},
		{"SELECT 1 FROM (VALUES (1, 2), (3, 4)) v(x, y), a", []string{"a"}},
		{"SELECT x, y FROM a GROUP BY x, y ORDER BY y, x", []string{"a"}},
		{"SELECT 1 FROM a WHERE a.x IS DISTINCT FROM old_x AND a.y IS NOT DISTINCT FROM old_y", []string{"a"}},
		{"SELECT EXTRACT(epoch FROM created) FROM a WHERE SUBSTRING(code FROM 2) = TRIM(BOTH FROM name)", []string{"a"}},
		{"SELECT DISTINCT x FROM a, b", []string{"a", "b"}},
		{"SELECT (SELECT max(n) FROM b), id FROM a UNION SELECT 1, id FROM c, d", []string{"b", "a", "c", "d"}},
		{`SELECT "from", "to" FROM transfer`, []string{"transfer"}},
		{`SELECT w.id FROM "window" w`, []string{"window"}},
	} {
		if got := Refs(tc.sql).Tables; !slices.Equal(got, tc.tables) {
			t.Errorf("Refs(%q) = %v, want %v", tc.sql, got, tc.tables)
		}
		if _, got := ParseStatement(tc.sql); !slices.Equal(got, tc.tables) {
			t.Errorf("ParseStatement(%q) reads %v, want %v", tc.sql, got, tc.tables)
		}
	}
	r := Refs("SELECT a.id FROM account a, pre.account o WHERE o.id = a.id AND o.status = 'closed'")
	if !slices.Equal(r.Pre, []string{"account"}) || r.Alias["a"] != "account" || r.Alias["o"] != "account" {
		t.Errorf("a pre.* table after a comma: %+v", r)
	}
	if _, reads := parseOne(t, "UPDATE a SET n = b.n FROM b, c WHERE a.id = b.id"); !slices.Equal(reads, []string{"b", "c"}) {
		t.Errorf("UPDATE ... FROM b, c reads %v", reads)
	}
}

func TestStatementWritesTwice(t *testing.T) {
	const both = `WITH paid AS (UPDATE invoice SET status = 'paid' WHERE id = $1 RETURNING id),
		gone AS (DELETE FROM reminder WHERE invoice_id = $1)
	INSERT INTO payment (invoice_id) SELECT id FROM paid, clock`
	writes, reads := ParseStatement(both)
	var got []string
	for _, d := range writes {
		got = append(got, d.Kind+" "+d.Table)
	}
	if want := []string{"UPDATE invoice", "DELETE reminder", "INSERT payment"}; !slices.Equal(got, want) {
		t.Fatalf("writes %v, want %v", got, want)
	}
	if cols := writes[0].Columns(); !slices.Equal(cols, []string{"status"}) {
		t.Errorf("the UPDATE sets %v", cols)
	}
	if !slices.Contains(reads, "clock") || slices.Contains(reads, "invoice") {
		t.Errorf("reads %v", reads)
	}

	// everything that asks what a query writes sees each of them
	q := &Query{Name: "Pay", DML: writes, Reads: reads}
	p := &Project{Queries: map[string]*Query{"Pay": q}}
	if p.onlyInserts("invoice") || !p.onlyInserts("payment") || len(p.inserts()) != 1 {
		t.Errorf("onlyInserts(invoice)=%v, onlyInserts(payment)=%v, inserts=%d", p.onlyInserts("invoice"), p.onlyInserts("payment"), len(p.inserts()))
	}
	s, db, err := LoadSchema([]string{`CREATE TABLE invoice (id INTEGER PRIMARY KEY, status TEXT);
		CREATE TABLE reminder (id INTEGER PRIMARY KEY, invoice_id INTEGER REFERENCES invoice(id));
		CREATE TABLE reminder_log (id INTEGER PRIMARY KEY, reminder_id INTEGER REFERENCES reminder(id) ON DELETE CASCADE);
		CREATE TABLE payment (id INTEGER PRIMARY KEY, invoice_id INTEGER);`})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	e := &Entry{Writes: map[string]*Query{"Pay": q}}
	addSideWrites(s, []*Entry{e})
	for _, table := range []string{"invoice", "reminder", "payment", "reminder_log"} {
		if !e.WritesTable(table) {
			t.Errorf("the entrypoint does not write %s", table)
		}
	}
	if got := e.WriteTableList(); !slices.Equal(got, []string{"invoice", "payment", "reminder"}) {
		t.Errorf("WriteTableList = %v", got)
	}
}

func TestSelectWithWriteNamedColumnIsNotAWrite(t *testing.T) {
	for _, sql := range []string{
		`SELECT id, "delete" FROM permission`,
		`SELECT p.id, p.delete FROM permission p`,
		`SELECT id AS delete FROM permission`,
		`SELECT id, p.update, p.insert FROM permission p`,
		`WITH x AS (SELECT 1) SELECT id, p.delete FROM permission p`,
	} {
		writes, reads := ParseStatement(sql)
		if len(writes) != 0 {
			t.Errorf("ParseStatement(%q) writes = %+v, want none", sql, writes)
		}
		if !slices.Contains(reads, "permission") {
			t.Errorf("ParseStatement(%q) reads = %v, want permission", sql, reads)
		}
	}
	// A writing CTE followed by a SELECT mentioning a write-named column still records only the CTE write.
	writes, _ := ParseStatement(`WITH paid AS (UPDATE invoice SET status = 'paid' RETURNING id) SELECT id, p.delete FROM paid p`)
	if len(writes) != 1 || writes[0].Kind != "UPDATE" || writes[0].Table != "invoice" {
		t.Errorf("CTE UPDATE + SELECT p.delete: writes = %+v", writes)
	}
}
