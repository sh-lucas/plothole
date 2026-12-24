package plothole

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

var reSafePGDB = regexp.MustCompile(`^plothole_[a-z0-9]+_[a-z0-9_]+$`)

func pgAssertSafeDB(name string) error {
	if !reSafePGDB.MatchString(name) {
		return fmt.Errorf("refusing to manage non-ephemeral postgres database %q", name)
	}
	return nil
}

func pgQuoteIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

func pgRunID() (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// pgRunEnv manages ephemeral Postgres databases (plothole_<runid>_*) for a single run.
// It never modifies the target database specified in AdminDSN.
type pgRunEnv struct {
	RunID      string
	Prefix     string
	TemplateDB string
	AdminDSN   string
	adminCfg   *pgx.ConnConfig
}

// NewPGRunEnv creates an ephemeral template database plothole_<runid>_tmpl, installs
// deterministic UUID overrides (plothole_det.gen_random_uuid), applies schemaFiles,
// introspects the schema, and closes all connections to the template DB so workers can clone it.
func NewPGRunEnv(ctx context.Context, adminDSN string, schemaFiles []string) (*pgRunEnv, *Schema, error) {
	if strings.TrimSpace(adminDSN) == "" {
		return nil, nil, fmt.Errorf("postgres admin DSN is empty")
	}
	cfg, err := pgx.ParseConfig(adminDSN)
	if err != nil {
		return nil, nil, fmt.Errorf("parse postgres DSN: %w", err)
	}
	runID, err := pgRunID()
	if err != nil {
		return nil, nil, err
	}
	prefix := "plothole_" + runID
	tmplDB := prefix + "_tmpl"
	if err := pgAssertSafeDB(tmplDB); err != nil {
		return nil, nil, err
	}
	env := &pgRunEnv{
		RunID:      runID,
		Prefix:     prefix,
		TemplateDB: tmplDB,
		AdminDSN:   adminDSN,
		adminCfg:   cfg,
	}

	if err := env.createDB(ctx, tmplDB, ""); err != nil {
		return nil, nil, fmt.Errorf("create template db %s: %w", tmplDB, err)
	}
	cleanupOnErr := true
	defer func() {
		if cleanupOnErr {
			env.Cleanup()
		}
	}()

	tCfg := cfg.Copy()
	tCfg.Database = tmplDB
	if tCfg.RuntimeParams == nil {
		tCfg.RuntimeParams = map[string]string{}
	}
	tCfg.RuntimeParams["search_path"] = "public, plothole_det, pg_catalog"
	conn, err := pgx.ConnectConfig(ctx, tCfg)
	if err != nil {
		return nil, nil, fmt.Errorf("connect template db %s: %w", tmplDB, err)
	}

	setupSQL := `
CREATE SCHEMA IF NOT EXISTS plothole_det;
CREATE SEQUENCE IF NOT EXISTS plothole_det.uuid_seq START 100001;
CREATE OR REPLACE FUNCTION plothole_det.gen_random_uuid() RETURNS uuid
LANGUAGE sql VOLATILE AS $$
	SELECT ('00000000-0000-4000-8000-' || lpad(nextval('plothole_det.uuid_seq')::text, 12, '0'))::uuid;
$$;
SET search_path TO public, plothole_det, pg_catalog;
`
	if _, err := conn.Exec(ctx, setupSQL); err != nil {
		conn.Close(ctx)
		return nil, nil, fmt.Errorf("setup plothole_det in %s: %w", tmplDB, err)
	}
	if _, err := conn.Exec(ctx, fmt.Sprintf("ALTER DATABASE %s SET search_path TO public, plothole_det, pg_catalog", pgQuoteIdent(tmplDB))); err != nil {
		conn.Close(ctx)
		return nil, nil, fmt.Errorf("alter template db search_path: %w", err)
	}
	for i, f := range schemaFiles {
		if strings.TrimSpace(f) == "" {
			continue
		}
		if _, err := conn.Exec(ctx, f); err != nil {
			conn.Close(ctx)
			return nil, nil, fmt.Errorf("postgres schema file %d: %w", i, err)
		}
	}
	schema, err := LoadPostgresSchema(ctx, conn, schemaFiles)
	if err != nil {
		conn.Close(ctx)
		return nil, nil, err
	}
	if _, err := conn.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS pre"); err != nil {
		conn.Close(ctx)
		return nil, nil, fmt.Errorf("create pre schema: %w", err)
	}
	for _, name := range schema.Order {
		if t := schema.Tables[name]; t != nil && !t.View {
			q := fmt.Sprintf("CREATE TABLE IF NOT EXISTS pre.%s (LIKE public.%s)", pgQuoteIdent(name), pgQuoteIdent(name))
			if _, err := conn.Exec(ctx, q); err != nil {
				conn.Close(ctx)
				return nil, nil, fmt.Errorf("create pre.%s: %w", name, err)
			}
		}
	}
	// Close connection cleanly so subsequent CREATE DATABASE ... WITH TEMPLATE succeeds.
	if err := conn.Close(ctx); err != nil {
		return nil, nil, fmt.Errorf("close template db: %w", err)
	}
	cleanupOnErr = false
	return env, schema, nil
}

func (e *pgRunEnv) createDB(ctx context.Context, dbName, template string) error {
	if err := pgAssertSafeDB(dbName); err != nil {
		return err
	}
	conn, err := pgx.ConnectConfig(ctx, e.adminCfg.Copy())
	if err != nil {
		return fmt.Errorf("connect admin db: %w", err)
	}
	defer conn.Close(ctx)
	var sqlText string
	if template != "" {
		if err := pgAssertSafeDB(template); err != nil {
			return err
		}
		sqlText = fmt.Sprintf("CREATE DATABASE %s WITH TEMPLATE %s", pgQuoteIdent(dbName), pgQuoteIdent(template))
	} else {
		sqlText = fmt.Sprintf("CREATE DATABASE %s", pgQuoteIdent(dbName))
	}
	if _, err := conn.Exec(ctx, sqlText); err != nil {
		return err
	}
	return nil
}

func (e *pgRunEnv) dropDB(ctx context.Context, dbName string) error {
	if err := pgAssertSafeDB(dbName); err != nil {
		return err
	}
	conn, err := pgx.ConnectConfig(ctx, e.adminCfg.Copy())
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	_, err = conn.Exec(ctx, fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", pgQuoteIdent(dbName)))
	return err
}

// OpenSeedDB clones the template DB into plothole_<runid>_seed for seed generation and
// returns a *sql.DB (via pgx/v5/stdlib) plus a cleanup function that closes and drops it.
func (e *pgRunEnv) OpenSeedDB(ctx context.Context) (*sql.DB, func(), error) {
	seedDB := e.Prefix + "_seed"
	if err := e.createDB(ctx, seedDB, e.TemplateDB); err != nil {
		return nil, nil, fmt.Errorf("create seed db %s: %w", seedDB, err)
	}
	cfg := e.adminCfg.Copy()
	cfg.Database = seedDB
	if cfg.RuntimeParams == nil {
		cfg.RuntimeParams = map[string]string{}
	}
	cfg.RuntimeParams["search_path"] = "public, plothole_det, pg_catalog"
	db := stdlib.OpenDB(*cfg)
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		_ = e.dropDB(context.Background(), seedDB)
		return nil, nil, fmt.Errorf("ping seed db %s: %w", seedDB, err)
	}
	cleanup := func() {
		db.Close()
		_ = e.dropDB(context.Background(), seedDB)
	}
	return db, cleanup, nil
}

// ResolvedAdminDSN returns a self-contained Postgres URI built from the parsed adminCfg
// (including credentials/host/port/sslmode resolved from PG* env vars before sanitization).
func (e *pgRunEnv) ResolvedAdminDSN() string {
	if e == nil || e.adminCfg == nil {
		return ""
	}
	cfg := e.adminCfg
	host := cfg.Host
	if cfg.Port > 0 && !strings.HasPrefix(host, "/") {
		host = net.JoinHostPort(host, strconv.Itoa(int(cfg.Port)))
	}
	u := &url.URL{
		Scheme: "postgres",
		Host:   host,
		Path:   "/" + cfg.Database,
	}
	if cfg.User != "" {
		if cfg.Password != "" {
			u.User = url.UserPassword(cfg.User, cfg.Password)
		} else {
			u.User = url.User(cfg.User)
		}
	}
	q := url.Values{}
	if strings.HasPrefix(cfg.Host, "/") {
		u.Host = ""
		q.Set("host", cfg.Host)
		if cfg.Port > 0 {
			q.Set("port", strconv.Itoa(int(cfg.Port)))
		}
	}
	// Preserve explicit sslmode from the original DSN or infer from parsed TLSConfig.
	sslMode := ""
	if orig, err := url.Parse(e.AdminDSN); err == nil {
		sslMode = orig.Query().Get("sslmode")
	}
	if sslMode == "" {
		if cfg.TLSConfig == nil {
			sslMode = "disable"
		} else if cfg.TLSConfig.InsecureSkipVerify {
			sslMode = "require"
		} else {
			sslMode = "verify-full"
		}
	}
	q.Set("sslmode", sslMode)
	for k, v := range cfg.RuntimeParams {
		q.Set(k, v)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// Cleanup drops all ephemeral DBs created under this run's prefix (template, seed, and any worker DBs).
func (e *pgRunEnv) Cleanup() {
	if e == nil || e.Prefix == "" || e.adminCfg == nil {
		return
	}
	ctx := context.Background()
	conn, err := pgx.ConnectConfig(ctx, e.adminCfg.Copy())
	if err != nil {
		return
	}
	defer conn.Close(ctx)
	// a CREATE DATABASE that was running when the harness was interrupted ends after it: look twice
	e.dropAll(ctx, conn)
	time.Sleep(200 * time.Millisecond)
	e.dropAll(ctx, conn)
}

func (e *pgRunEnv) dropAll(ctx context.Context, conn *pgx.Conn) {
	escaped := strings.ReplaceAll(e.Prefix, "_", `\_`) + `\_%`
	rows, err := conn.Query(ctx, `SELECT datname FROM pg_catalog.pg_database WHERE datname LIKE $1 ESCAPE '\'`, escaped)
	var dbs []string
	if err == nil {
		for rows.Next() {
			var name string
			if rows.Scan(&name) == nil {
				dbs = append(dbs, name)
			}
		}
		rows.Close()
	}
	if len(dbs) == 0 && e.TemplateDB != "" {
		dbs = []string{e.TemplateDB}
	}
	for _, dbName := range dbs {
		if pgAssertSafeDB(dbName) == nil {
			_, _ = conn.Exec(ctx, fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", pgQuoteIdent(dbName)))
		}
	}
}

// LoadPostgresSchema introspects tables, views, columns, PKs, FKs, ENUMs, and CHECK
// constraints from the public schema of conn via pg_catalog.
func LoadPostgresSchema(ctx context.Context, conn *pgx.Conn, files []string) (*Schema, error) {
	s := &Schema{Tables: map[string]*Table{}, SQL: files}
	rows, err := conn.Query(ctx, `
		SELECT c.oid, c.relname, c.relkind::text
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p', 'v', 'm') AND NOT c.relispartition
		ORDER BY c.relname`)
	if err != nil {
		return nil, fmt.Errorf("introspect pg_class: %w", err)
	}
	type tdef struct {
		oid     uint32
		name    string
		relkind string
	}
	var defs []tdef
	for rows.Next() {
		var d tdef
		if err := rows.Scan(&d.oid, &d.name, &d.relkind); err != nil {
			rows.Close()
			return nil, err
		}
		defs = append(defs, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	enumCache := map[uint32][]string{}
	loadEnum := func(typeOID uint32) ([]string, error) {
		if vs, ok := enumCache[typeOID]; ok {
			return vs, nil
		}
		er, err := conn.Query(ctx, `
			SELECT enumlabel FROM pg_catalog.pg_enum
			WHERE enumtypid = $1
			ORDER BY enumsortorder`, typeOID)
		if err != nil {
			return nil, err
		}
		var vals []string
		for er.Next() {
			var lbl string
			if err := er.Scan(&lbl); err != nil {
				er.Close()
				return nil, err
			}
			vals = append(vals, lbl)
		}
		er.Close()
		if err := er.Err(); err != nil {
			return nil, err
		}
		enumCache[typeOID] = vals
		return vals, nil
	}

	for _, d := range defs {
		t := &Table{
			Name:   strings.ToLower(d.name),
			ByName: map[string]*Column{},
			View:   d.relkind == "v" || d.relkind == "m",
		}
		if t.View {
			if err := conn.QueryRow(ctx, `SELECT pg_catalog.pg_get_viewdef($1::oid)`, d.oid).Scan(&t.ViewSQL); err != nil {
				return nil, fmt.Errorf("introspect view %s: %w", d.name, err)
			}
		}
		cr, err := conn.Query(ctx, `
			SELECT a.attname,
			       pg_catalog.format_type(a.atttypid, a.atttypmod),
			       a.attnotnull,
			       pg_catalog.pg_get_expr(ad.adbin, ad.adrelid),
			       ty.typtype::text,
			       a.atttypid,
			       a.attidentity = 'a',
			       a.attgenerated <> ''
			FROM pg_catalog.pg_attribute a
			JOIN pg_catalog.pg_type ty ON ty.oid = a.atttypid
			LEFT JOIN pg_catalog.pg_attrdef ad ON ad.adrelid = a.attrelid AND ad.adnum = a.attnum
			WHERE a.attrelid = $1 AND a.attnum > 0 AND NOT a.attisdropped
			ORDER BY a.attnum`, d.oid)
		if err != nil {
			return nil, fmt.Errorf("introspect columns of %s: %w", d.name, err)
		}
		type colRaw struct {
			name    string
			fmtType string
			notNull bool
			dflt    sql.NullString
			typType string
			typOID  uint32
			always  bool
			comp    bool
		}
		var craws []colRaw
		for cr.Next() {
			var r colRaw
			if err := cr.Scan(&r.name, &r.fmtType, &r.notNull, &r.dflt, &r.typType, &r.typOID, &r.always, &r.comp); err != nil {
				cr.Close()
				return nil, err
			}
			craws = append(craws, r)
		}
		cr.Close()
		if err := cr.Err(); err != nil {
			return nil, err
		}

		for _, r := range craws {
			c := &Column{
				Name:    strings.ToLower(r.name),
				Type:    strings.ToUpper(r.fmtType),
				NotNull: r.notNull,
				Default: r.dflt,

				Always:   r.always,
				Computed: r.comp,
			}
			if r.typType == "e" {
				c.IsEnum = true
				vals, err := loadEnum(r.typOID)
				if err != nil {
					return nil, fmt.Errorf("load enum %s.%s: %w", d.name, r.name, err)
				}
				c.Domain = append([]string(nil), vals...)
			} else if strings.Contains(c.Type, "BOOL") {
				c.Domain = []string{"false", "true"}
			}
			t.Columns = append(t.Columns, c)
			t.ByName[c.Name] = c
		}

		if !t.View {
			// Primary key columns in exact conkey order.
			pkr, err := conn.Query(ctx, `
				SELECT a.attname, u.ord
				FROM pg_catalog.pg_constraint con
				CROSS JOIN LATERAL unnest(con.conkey) WITH ORDINALITY AS u(attnum, ord)
				JOIN pg_catalog.pg_attribute a ON a.attrelid = con.conrelid AND a.attnum = u.attnum
				WHERE con.conrelid = $1 AND con.contype = 'p'
				ORDER BY u.ord`, d.oid)
			if err != nil {
				return nil, fmt.Errorf("introspect PK of %s: %w", d.name, err)
			}
			for pkr.Next() {
				var cname string
				var ord int
				if err := pkr.Scan(&cname, &ord); err != nil {
					pkr.Close()
					return nil, err
				}
				if c := t.ByName[strings.ToLower(cname)]; c != nil {
					c.PK = true
					c.PKOrder = ord
				}
			}
			pkr.Close()
			if err := pkr.Err(); err != nil {
				return nil, err
			}

			// Foreign keys (simple and composite) preserving conkey/confkey order.
			fkr, err := conn.Query(ctx, `
				SELECT con.oid,
				       con.conname::text,
				       CASE con.confdeltype WHEN 'c' THEN 'CASCADE' WHEN 'n' THEN 'SET NULL' WHEN 'd' THEN 'SET DEFAULT' ELSE 'NO ACTION' END,
				       CASE con.confupdtype WHEN 'c' THEN 'CASCADE' WHEN 'n' THEN 'SET NULL' WHEN 'd' THEN 'SET DEFAULT' ELSE 'NO ACTION' END,
				       refc.relname,
				       array_agg(a.attname::text ORDER BY u.ord),
				       array_agg(ra.attname::text ORDER BY u.ord)
				FROM pg_catalog.pg_constraint con
				JOIN pg_catalog.pg_class refc ON refc.oid = con.confrelid
				CROSS JOIN LATERAL unnest(con.conkey, con.confkey) WITH ORDINALITY AS u(attnum, refattnum, ord)
				JOIN pg_catalog.pg_attribute a ON a.attrelid = con.conrelid AND a.attnum = u.attnum
				JOIN pg_catalog.pg_attribute ra ON ra.attrelid = con.confrelid AND ra.attnum = u.refattnum
				WHERE con.conrelid = $1 AND con.contype = 'f'
				GROUP BY con.oid, con.conname, con.confdeltype, con.confupdtype, refc.relname
				ORDER BY con.oid`, d.oid)
			if err != nil {
				return nil, fmt.Errorf("introspect FKs of %s: %w", d.name, err)
			}
			fkIdx := 0
			for fkr.Next() {
				var conOID uint32
				var conName, onDelete, onUpdate, refTable string
				var cols, refCols []string
				if err := fkr.Scan(&conOID, &conName, &onDelete, &onUpdate, &refTable, &cols, &refCols); err != nil {
					fkr.Close()
					return nil, err
				}
				fk := &FK{ID: fkIdx, Name: conName, OnDelete: onDelete, OnUpdate: onUpdate, RefTable: strings.ToLower(refTable)}
				fkIdx++
				for i := range cols {
					fk.Cols = append(fk.Cols, strings.ToLower(cols[i]))
					fk.RefCols = append(fk.RefCols, strings.ToLower(refCols[i]))
				}
				t.FKs = append(t.FKs, fk)
			}
			fkr.Close()
			if err := fkr.Err(); err != nil {
				return nil, err
			}

			// CHECK constraints (both IN (...) and Postgres = ANY (ARRAY[...])).
			ckr, err := conn.Query(ctx, `
				SELECT pg_catalog.pg_get_constraintdef(con.oid)
				FROM pg_catalog.pg_constraint con
				WHERE con.conrelid = $1 AND con.contype = 'c'
				ORDER BY con.oid`, d.oid)
			if err != nil {
				return nil, fmt.Errorf("introspect CHECKs of %s: %w", d.name, err)
			}
			for ckr.Next() {
				var def string
				if err := ckr.Scan(&def); err != nil {
					ckr.Close()
					return nil, err
				}
				t.addCheckHints(def)
				for _, cd := range parseCheckDomains(def) {
					if c := t.ByName[cd.col]; c != nil && !c.IsEnum {
						seen := map[string]bool{}
						for _, existing := range c.Domain {
							seen[existing] = true
						}
						for _, v := range cd.vals {
							if !seen[v] {
								seen[v] = true
								c.Domain = append(c.Domain, v)
							}
						}
					}
				}
			}
			ckr.Close()
			if err := ckr.Err(); err != nil {
				return nil, err
			}
		}

		s.Tables[t.Name] = t
		s.Order = append(s.Order, t.Name)
	}

	sort.Strings(s.Order)
	// Populate single-column FK shortcuts.
	for _, name := range s.Order {
		t := s.Tables[name]
		for _, fk := range t.FKs {
			if len(fk.Cols) == 1 && len(fk.RefCols) == 1 {
				if col := t.ByName[fk.Cols[0]]; col != nil {
					col.FKTable = fk.RefTable
					col.FKColumn = fk.RefCols[0]
				}
			}
		}
	}
	tr, err := conn.Query(ctx, `
		SELECT c.relname, pg_catalog.pg_get_functiondef(t.tgfoid)
		FROM pg_catalog.pg_trigger t
		JOIN pg_catalog.pg_class c ON c.oid = t.tgrelid
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND NOT t.tgisinternal AND NOT c.relispartition
		ORDER BY t.tgname`)
	if err != nil {
		return nil, fmt.Errorf("introspect pg_trigger: %w", err)
	}
	defer tr.Close()
	for tr.Next() {
		var d triggerDef
		if err := tr.Scan(&d.Table, &d.Body); err != nil {
			return nil, err
		}
		d.Table = strings.ToLower(d.Table)
		s.Triggers = append(s.Triggers, d)
	}
	return s, tr.Err()
}
