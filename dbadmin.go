package main

// Database management for the dashboard: browse tables and rows, look at a
// table's structure, run SQL, and import/export dumps, for both MySQL and
// PostgreSQL. Reads go through pure-Go drivers (typed values, NULLs, multiple
// columns without CLI escaping games); dumps and restores shell out to the
// bundled mysqldump / mysql and pg_dump / psql / pg_restore.

import (
	"bufio"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
)

const (
	cellCap    = 2000 // characters per cell sent to the browser
	queryRows  = 1000 // rows returned by the SQL runner
	maxPerPage = 500
)

var (
	dbPools   = map[string]*sql.DB{}
	dbPoolsMu sync.Mutex
)

// dbPool opens (once) a small pool to one database. engine is "mysql" or "pg".
func dbPool(engine, name string) (*sql.DB, error) {
	if !dbNameRe.MatchString(name) {
		return nil, fmt.Errorf("bad database name %q", name)
	}
	key := engine + "/" + name
	dbPoolsMu.Lock()
	defer dbPoolsMu.Unlock()
	if p := dbPools[key]; p != nil {
		return p, nil
	}
	var p *sql.DB
	var err error
	switch engine {
	case "mysql":
		p, err = sql.Open("mysql", fmt.Sprintf("root@tcp(127.0.0.1:%d)/%s?charset=utf8mb4&multiStatements=true&timeout=5s",
			getConfig().Ports.MySQL, name))
	case "pg":
		p, err = sql.Open("pgx", fmt.Sprintf("postgres://postgres@127.0.0.1:%d/%s?sslmode=disable&connect_timeout=5&default_query_exec_mode=simple_protocol",
			getConfig().Ports.Postgres, name))
	default:
		return nil, fmt.Errorf("unknown engine %q", engine)
	}
	if err != nil {
		return nil, err
	}
	p.SetMaxOpenConns(4)
	p.SetMaxIdleConns(2)
	p.SetConnMaxIdleTime(time.Minute)
	dbPools[key] = p
	return p, nil
}

// closeDBPool drops a cached pool, e.g. before the database itself is dropped.
func closeDBPool(engine, name string) {
	dbPoolsMu.Lock()
	defer dbPoolsMu.Unlock()
	if p := dbPools[engine+"/"+name]; p != nil {
		p.Close()
		delete(dbPools, engine+"/"+name)
	}
}

func quoteIdent(engine, s string) string {
	if engine == "mysql" {
		return "`" + strings.ReplaceAll(s, "`", "``") + "`"
	}
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

type dbTable struct {
	Name   string `json:"name"` // pg: schema.table unless the schema is public
	Schema string `json:"schema,omitempty"`
	Table  string `json:"table"`
	Kind   string `json:"kind"` // table | view
	Rows   int64  `json:"rows"` // estimate
	SizeMB string `json:"size_mb"`
}

func listTables(ctx context.Context, engine, name string) ([]dbTable, error) {
	p, err := dbPool(engine, name)
	if err != nil {
		return nil, err
	}
	var q string
	if engine == "mysql" {
		q = `SELECT '' AS s, table_name, IF(table_type='VIEW','view','table'), COALESCE(table_rows,0),
			ROUND(COALESCE(data_length+index_length,0)/1024/1024,2)
			FROM information_schema.tables WHERE table_schema = DATABASE() ORDER BY table_name`
	} else {
		q = `SELECT n.nspname, c.relname, CASE WHEN c.relkind IN ('v','m') THEN 'view' ELSE 'table' END,
			GREATEST(c.reltuples,0)::bigint, round(pg_total_relation_size(c.oid)/1024.0/1024.0,2)::text
			FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE c.relkind IN ('r','p','v','m') AND n.nspname NOT IN ('pg_catalog','information_schema') AND n.nspname NOT LIKE 'pg_toast%'
			ORDER BY n.nspname <> 'public', n.nspname, c.relname`
	}
	rows, err := p.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tables := []dbTable{}
	for rows.Next() {
		var t dbTable
		var size sql.NullString
		if err := rows.Scan(&t.Schema, &t.Table, &t.Kind, &t.Rows, &size); err != nil {
			return nil, err
		}
		t.SizeMB = size.String
		t.Name = t.Table
		if t.Schema != "" && t.Schema != "public" {
			t.Name = t.Schema + "." + t.Table
		}
		tables = append(tables, t)
	}
	return tables, rows.Err()
}

// findTable resolves a table name from the browser against the real list, so
// only identifiers that exist are ever spliced (quoted) into SQL.
func findTable(ctx context.Context, engine, name, table string) (dbTable, string, error) {
	tables, err := listTables(ctx, engine, name)
	if err != nil {
		return dbTable{}, "", err
	}
	for _, t := range tables {
		if t.Name == table {
			ref := quoteIdent(engine, t.Table)
			if engine == "pg" {
				ref = quoteIdent(engine, t.Schema) + "." + ref
			}
			return t, ref, nil
		}
	}
	return dbTable{}, "", fmt.Errorf("no table %q in %s", table, name)
}

// cell turns a driver value into something the browser can show: strings for
// everything (big integers and decimals stay exact), nil for NULL.
func cell(v any) any {
	var s string
	switch x := v.(type) {
	case nil:
		return nil
	case []byte:
		if utf8.Valid(x) {
			s = string(x)
		} else {
			if len(x) > cellCap/2 {
				return "0x" + hex.EncodeToString(x[:cellCap/2]) + "…"
			}
			return "0x" + hex.EncodeToString(x)
		}
	case string:
		s = x
	case time.Time:
		if x.Hour() == 0 && x.Minute() == 0 && x.Second() == 0 && x.Nanosecond() == 0 {
			s = x.Format("2006-01-02")
		} else {
			s = x.Format("2006-01-02 15:04:05")
		}
	case map[string]any, []any:
		b, _ := json.Marshal(x)
		s = string(b)
	default:
		s = fmt.Sprint(x)
	}
	if len(s) > cellCap {
		cut := cellCap
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut] + "…"
	}
	return s
}

func scanAll(rows *sql.Rows, limit int) (cols []string, out [][]any, truncated bool, err error) {
	cols, err = rows.Columns()
	if err != nil {
		return
	}
	out = [][]any{}
	for rows.Next() {
		if len(out) >= limit {
			truncated = true
			break
		}
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err = rows.Scan(ptrs...); err != nil {
			return
		}
		for i := range vals {
			vals[i] = cell(vals[i])
		}
		out = append(out, vals)
	}
	if err == nil {
		err = rows.Err()
	}
	return
}

type dbColumn struct {
	Name     string  `json:"name"`
	Type     string  `json:"type"`
	Nullable bool    `json:"nullable"`
	Default  *string `json:"default"`
	Key      string  `json:"key"`
	Extra    string  `json:"extra"`
}

func tableColumns(ctx context.Context, p *sql.DB, engine string, t dbTable) ([]dbColumn, error) {
	var rows *sql.Rows
	var err error
	if engine == "mysql" {
		rows, err = p.QueryContext(ctx, `SELECT column_name, column_type, is_nullable='YES', column_default, column_key, extra
			FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ? ORDER BY ordinal_position`, t.Table)
	} else {
		rows, err = p.QueryContext(ctx, `SELECT a.attname, format_type(a.atttypid, a.atttypmod), NOT a.attnotnull,
			pg_get_expr(d.adbin, d.adrelid),
			CASE WHEN EXISTS (SELECT 1 FROM pg_index i WHERE i.indrelid = c.oid AND i.indisprimary AND a.attnum = ANY(i.indkey)) THEN 'PRI'
			     WHEN EXISTS (SELECT 1 FROM pg_index i WHERE i.indrelid = c.oid AND i.indisunique AND a.attnum = ANY(i.indkey)) THEN 'UNI' ELSE '' END,
			CASE WHEN a.attidentity <> '' THEN 'identity' ELSE '' END
			FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace
			LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
			WHERE n.nspname = $1 AND c.relname = $2 AND a.attnum > 0 AND NOT a.attisdropped ORDER BY a.attnum`, t.Schema, t.Table)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := []dbColumn{}
	for rows.Next() {
		var c dbColumn
		var def sql.NullString
		if err := rows.Scan(&c.Name, &c.Type, &c.Nullable, &def, &c.Key, &c.Extra); err != nil {
			return nil, err
		}
		if def.Valid {
			c.Default = &def.String
		}
		cols = append(cols, c)
	}
	return cols, rows.Err()
}

// ---------- HTTP ----------

func registerDBAdmin(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/dbx/{engine}/{db}/tables", func(w http.ResponseWriter, r *http.Request) {
		t, err := listTables(r.Context(), r.PathValue("engine"), r.PathValue("db"))
		reply(w, t, err)
	})
	mux.HandleFunc("GET /api/dbx/{engine}/{db}/rows", apiDBRows)
	mux.HandleFunc("GET /api/dbx/{engine}/{db}/structure", apiDBStructure)
	mux.HandleFunc("POST /api/dbx/{engine}/{db}/query", apiDBQuery)
	mux.HandleFunc("POST /api/dbx/{engine}/{db}/table", apiDBTableAction)
	mux.HandleFunc("GET /api/dbx/{engine}/{db}/export", apiDBExport)
	mux.HandleFunc("POST /api/dbx/{engine}/{db}/import", apiDBImport)
}

func apiDBRows(w http.ResponseWriter, r *http.Request) {
	engine, name, q := r.PathValue("engine"), r.PathValue("db"), r.URL.Query()
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	t, ref, err := findTable(ctx, engine, name, q.Get("t"))
	if err != nil {
		reply(w, nil, err)
		return
	}
	p, _ := dbPool(engine, name)
	cols, err := tableColumns(ctx, p, engine, t)
	if err != nil {
		reply(w, nil, err)
		return
	}
	per, _ := strconv.Atoi(q.Get("per"))
	if per <= 0 || per > maxPerPage {
		per = 50
	}
	page, _ := strconv.Atoi(q.Get("page"))
	if page < 1 {
		page = 1
	}

	// Free-text search: any column whose text form contains the needle.
	where, args := "", []any{}
	if needle := strings.TrimSpace(q.Get("q")); needle != "" && len(cols) > 0 {
		var ors []string
		for _, c := range cols {
			if engine == "mysql" {
				ors = append(ors, "CAST("+quoteIdent(engine, c.Name)+" AS CHAR) LIKE ?")
			} else {
				ors = append(ors, quoteIdent(engine, c.Name)+"::text ILIKE $1")
			}
		}
		where = " WHERE " + strings.Join(ors, " OR ")
		like := "%" + strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(needle) + "%"
		if engine == "mysql" {
			for range cols {
				args = append(args, like)
			}
		} else {
			args = []any{like}
		}
	}
	order := ""
	if s := q.Get("sort"); s != "" {
		for _, c := range cols {
			if c.Name == s {
				dir := " ASC"
				if q.Get("dir") == "desc" {
					dir = " DESC"
				}
				order = " ORDER BY " + quoteIdent(engine, c.Name) + dir
			}
		}
	}

	var total int64
	if err := p.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+ref+where, args...).Scan(&total); err != nil {
		reply(w, nil, err)
		return
	}
	rows, err := p.QueryContext(ctx, fmt.Sprintf("SELECT * FROM %s%s%s LIMIT %d OFFSET %d", ref, where, order, per, (page-1)*per), args...)
	if err != nil {
		reply(w, nil, err)
		return
	}
	defer rows.Close()
	names, data, _, err := scanAll(rows, per)
	reply(w, map[string]any{"columns": names, "meta": cols, "rows": data, "total": total, "page": page, "per": per, "kind": t.Kind}, err)
}

func apiDBStructure(w http.ResponseWriter, r *http.Request) {
	engine, name := r.PathValue("engine"), r.PathValue("db")
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	t, ref, err := findTable(ctx, engine, name, r.URL.Query().Get("t"))
	if err != nil {
		reply(w, nil, err)
		return
	}
	p, _ := dbPool(engine, name)
	cols, err := tableColumns(ctx, p, engine, t)
	if err != nil {
		reply(w, nil, err)
		return
	}
	type index struct {
		Name    string `json:"name"`
		Columns string `json:"columns"`
		Unique  bool   `json:"unique"`
	}
	idx := []index{}
	var rows *sql.Rows
	if engine == "mysql" {
		rows, err = p.QueryContext(ctx, `SELECT index_name, GROUP_CONCAT(column_name ORDER BY seq_in_index SEPARATOR ', '), MIN(non_unique)=0
			FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = ? GROUP BY index_name ORDER BY index_name <> 'PRIMARY', index_name`, t.Table)
	} else {
		rows, err = p.QueryContext(ctx, `SELECT ic.relname, pg_get_indexdef(i.indexrelid), i.indisunique
			FROM pg_index i JOIN pg_class ic ON ic.oid = i.indexrelid JOIN pg_class c ON c.oid = i.indrelid JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1 AND c.relname = $2 ORDER BY NOT i.indisprimary, ic.relname`, t.Schema, t.Table)
	}
	if err == nil {
		for rows.Next() {
			var x index
			if rows.Scan(&x.Name, &x.Columns, &x.Unique) == nil {
				idx = append(idx, x)
			}
		}
		rows.Close()
	}
	ddl := ""
	if engine == "mysql" {
		var n string
		stmt := "SHOW CREATE TABLE "
		if t.Kind == "view" {
			stmt = "SHOW CREATE VIEW "
			var a, b string
			p.QueryRowContext(ctx, stmt+ref).Scan(&n, &ddl, &a, &b)
		} else {
			p.QueryRowContext(ctx, stmt+ref).Scan(&n, &ddl)
		}
	} else if t.Kind == "view" {
		p.QueryRowContext(ctx, "SELECT 'CREATE VIEW ' || $1 || E' AS\n' || pg_get_viewdef($1::regclass, true)", ref).Scan(&ddl)
	}
	reply(w, map[string]any{"columns": cols, "indexes": idx, "ddl": ddl, "kind": t.Kind, "table": t}, nil)
}

var readQueryRe = regexp.MustCompile(`(?is)^\s*(?:(?:--[^\n]*\n|/\*.*?\*/)\s*)*(SELECT|WITH|SHOW|EXPLAIN|DESCRIBE|DESC|VALUES|TABLE|PRAGMA|CALL)\b`)

func apiDBQuery(w http.ResponseWriter, r *http.Request) {
	engine, name := r.PathValue("engine"), r.PathValue("db")
	var body struct{ SQL string }
	json.NewDecoder(r.Body).Decode(&body)
	src := strings.TrimSpace(body.SQL)
	if src == "" {
		reply(w, nil, fmt.Errorf("nothing to run"))
		return
	}
	p, err := dbPool(engine, name)
	if err != nil {
		reply(w, nil, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	start := time.Now()
	ms := func() float64 { return float64(time.Since(start).Microseconds()) / 1000 }

	if readQueryRe.MatchString(src) {
		rows, err := p.QueryContext(ctx, src)
		if err != nil {
			reply(w, nil, err)
			return
		}
		defer rows.Close()
		cols, data, truncated, err := scanAll(rows, queryRows)
		reply(w, map[string]any{"columns": cols, "rows": data, "truncated": truncated, "limit": queryRows, "ms": ms()}, err)
		return
	}
	res, err := p.ExecContext(ctx, src)
	if err != nil {
		reply(w, nil, err)
		return
	}
	n, _ := res.RowsAffected()
	reply(w, map[string]any{"affected": n, "ms": ms()}, nil)
}

func apiDBTableAction(w http.ResponseWriter, r *http.Request) {
	engine, name := r.PathValue("engine"), r.PathValue("db")
	var body struct{ Table, Action string }
	json.NewDecoder(r.Body).Decode(&body)
	t, ref, err := findTable(r.Context(), engine, name, body.Table)
	if err != nil {
		reply(w, nil, err)
		return
	}
	p, _ := dbPool(engine, name)
	var stmt string
	switch {
	case body.Action == "truncate" && t.Kind == "table":
		stmt = "TRUNCATE TABLE " + ref
	case body.Action == "drop" && t.Kind == "view":
		stmt = "DROP VIEW " + ref
	case body.Action == "drop":
		stmt = "DROP TABLE " + ref
	default:
		reply(w, nil, fmt.Errorf("can't %s a %s", body.Action, t.Kind))
		return
	}
	_, err = p.ExecContext(r.Context(), stmt)
	reply(w, nil, err)
}

// ---------- export / import ----------

func dumpCmd(engine, name string, tables []string) *exec.Cmd {
	if engine == "mysql" {
		args := []string{"-u", "root", "-h", "127.0.0.1", "-P", fmt.Sprint(getConfig().Ports.MySQL),
			"--single-transaction", "--quick", "--routines", "--triggers", "--no-tablespaces",
			"--default-character-set=utf8mb4", "--hex-blob", "--add-drop-table",
			"--set-gtid-purged=OFF", // otherwise the dump can't be loaded back into a GTID-enabled server
			name}
		return exec.Command(filepath.Join(mysqlDir(), "bin", "mysqldump.exe"), append(args, tables...)...)
	}
	args := []string{"-h", "127.0.0.1", "-p", fmt.Sprint(getConfig().Ports.Postgres), "-U", "postgres",
		"--no-owner", "--no-privileges", "--clean", "--if-exists", "-d", name}
	for _, t := range tables {
		args = append(args, "-t", t)
	}
	return exec.Command(pgBin("pg_dump"), args...)
}

// apiDBExport dumps into a temp file first so a failing dump turns into a
// readable error instead of a truncated download.
func apiDBExport(w http.ResponseWriter, r *http.Request) {
	engine, name, q := r.PathValue("engine"), r.PathValue("db"), r.URL.Query()
	if !dbNameRe.MatchString(name) || (engine != "mysql" && engine != "pg") {
		http.Error(w, "bad database", 400)
		return
	}
	var tables []string
	if t := q.Get("t"); t != "" {
		tab, _, err := findTable(r.Context(), engine, name, t)
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		tables = []string{tab.Table}
		if engine == "pg" {
			tables = []string{quoteIdent("pg", tab.Schema) + "." + quoteIdent("pg", tab.Table)}
		}
	}
	gz := q.Get("gz") == "1"

	f, err := os.CreateTemp(dir("tmp"), "export-*.sql")
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	defer os.Remove(f.Name())
	defer f.Close()
	var out io.Writer = f
	var zw *gzip.Writer
	if gz {
		zw = gzip.NewWriter(f)
		out = zw
	}
	cmd := hidden(dumpCmd(engine, name, tables))
	var stderr strings.Builder
	cmd.Stdout, cmd.Stderr = out, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		http.Error(w, "export failed: "+msg, 500)
		return
	}
	if zw != nil {
		zw.Close()
	}

	fn := name
	if len(tables) == 1 {
		fn += "." + q.Get("t")
	}
	fn += "-" + time.Now().Format("2006-01-02-1504") + ".sql"
	if gz {
		fn += ".gz"
	}
	f.Seek(0, io.SeekStart)
	st, _ := f.Stat()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, strings.ReplaceAll(fn, `"`, "")))
	w.Header().Set("Content-Length", fmt.Sprint(st.Size()))
	io.Copy(w, f)
}

// apiDBImport streams an uploaded dump (the raw request body) into the
// database: .sql or .sql.gz through mysql/psql, and pg_dump's custom format
// (detected by its PGDMP magic) through pg_restore.
func apiDBImport(w http.ResponseWriter, r *http.Request) {
	engine, name := r.PathValue("engine"), r.PathValue("db")
	if !dbNameRe.MatchString(name) || (engine != "mysql" && engine != "pg") {
		reply(w, nil, fmt.Errorf("bad database %q", name))
		return
	}
	start := time.Now()
	in := bufio.NewReaderSize(r.Body, 1<<20)
	if magic, _ := in.Peek(2); len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		zr, err := gzip.NewReader(in)
		if err != nil {
			reply(w, nil, fmt.Errorf("not a valid .gz file: %v", err))
			return
		}
		defer zr.Close()
		in = bufio.NewReaderSize(zr, 1<<20)
	}
	if magic, _ := in.Peek(4); string(magic) == "PK\x03\x04" {
		reply(w, nil, fmt.Errorf("zip archives aren't supported; extract the .sql file first"))
		return
	}

	var cmd *exec.Cmd
	if engine == "mysql" {
		cmd = exec.Command(filepath.Join(mysqlDir(), "bin", "mysql.exe"), "-u", "root", "-h", "127.0.0.1",
			"-P", fmt.Sprint(getConfig().Ports.MySQL), "--default-character-set=utf8mb4", "--max-allowed-packet=1G", name)
	} else if magic, _ := in.Peek(5); string(magic) == "PGDMP" {
		cmd = exec.Command(pgBin("pg_restore"), "-h", "127.0.0.1", "-p", fmt.Sprint(getConfig().Ports.Postgres),
			"-U", "postgres", "--no-owner", "--no-privileges", "-d", name)
	} else {
		cmd = exec.Command(pgBin("psql"), "-h", "127.0.0.1", "-p", fmt.Sprint(getConfig().Ports.Postgres),
			"-U", "postgres", "-d", name, "-q", "-v", "ON_ERROR_STOP=1")
	}
	cmd = hidden(cmd)
	var output strings.Builder
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, io.Discard, &output
	err := cmd.Run()
	msg := strings.TrimSpace(output.String())
	if len(msg) > 4000 {
		msg = msg[:4000] + "…"
	}
	if err != nil {
		if msg == "" {
			msg = err.Error()
		}
		reply(w, nil, fmt.Errorf("import failed: %s", msg))
		return
	}
	reply(w, map[string]any{"ok": true, "seconds": time.Since(start).Seconds(), "log": msg}, nil)
}
