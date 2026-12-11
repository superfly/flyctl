package mpgutil

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/require"
)

func TestScripts(t *testing.T) {
	file := filepath.Join(t.TempDir(), "notes.sql")
	require.NoError(t, os.WriteFile(file, []byte("insert into notes values (1);\n"), 0o600))

	got, err := PsqlOptions{Commands: []string{"select 1", ""}}.scripts(nil)
	require.NoError(t, err)
	require.Equal(t, []script{{{sql: "select 1"}}, {{sql: ""}}}, got)

	got, err = PsqlOptions{Files: []string{file, "-"}}.scripts(strings.NewReader("select 2;"))
	require.NoError(t, err)
	require.Equal(t, []script{{{sql: "insert into notes values (1);\n"}}, {{sql: "select 2;"}}}, got)

	_, err = PsqlOptions{Files: []string{filepath.Join(t.TempDir(), "missing.sql")}}.scripts(nil)
	require.ErrorContains(t, err, "failed to read SQL file")

	_, err = PsqlOptions{Commands: []string{"select 1;\n  \\copy notes to 'x.csv'"}}.scripts(nil)
	require.ErrorContains(t, err, "line 2: `\\copy notes to 'x.csv'` is a psql meta-command")
	_, err = PsqlOptions{Commands: []string{"select 'a\nb';\n/* x\ny */\n\\d notes"}}.scripts(nil)
	require.ErrorContains(t, err, "line 5: `\\d notes` is a psql meta-command")
	// The message names the meta-command, not the end of a string or
	// comment that closes on its line.
	for _, sql := range []string{"select 'a\n' \\d notes", "/* c\n*/ \\d notes", "select $$é\n$$\t\\d notes"} {
		_, err = PsqlOptions{Commands: []string{sql}}.scripts(nil)
		require.ErrorContains(t, err, "line 2: `\\d notes` is a psql meta-command", sql)
	}
	// A trailing escape in an unterminated E'' string doesn't panic.
	_, err = PsqlOptions{Commands: []string{"select E'abc\\"}}.scripts(nil)
	require.NoError(t, err)

	// A line that starts with a backslash inside a string, a dollar-quoted
	// body or a comment isn't a meta-command.
	for _, sql := range []string{
		"create function f() returns text as $$\n\\d+ $$ language sql;",
		"select E'a\n\\\\server\\\\share';",
		"select 'a\n\\b';",
		"/*\n\\d\n*/ select 1;",
	} {
		_, err = PsqlOptions{Commands: []string{sql}}.scripts(nil)
		require.NoError(t, err, sql)
	}

	for _, sql := range []string{"COPY notes FROM STDIN;", "copy notes (id)\n  from stdin with csv", "copy (select 1) to stdout"} {
		_, err = PsqlOptions{Commands: []string{sql}}.scripts(nil)
		require.ErrorContains(t, err, "need psql installed", sql)
	}
	_, err = PsqlOptions{Commands: []string{"copy notes from '/tmp/notes.csv'; select 'stdin'"}}.scripts(nil)
	require.NoError(t, err)

	// A ';' inside a string or comment doesn't end the COPY statement.
	for _, sql := range []string{
		"COPY (select string_agg(x, ';') from t) TO STDOUT",
		"copy (select $$;$$) to stdout",
		"copy (select 1 /* ; */) to stdout",
		"copy (select E'\\';') to stdout",
	} {
		_, err = PsqlOptions{Commands: []string{sql}}.scripts(nil)
		require.ErrorContains(t, err, "need psql installed", sql)
	}
	// Nor do "from stdin" and "to stdout" inside strings, identifiers or comments.
	for _, sql := range []string{
		"copy notes from '/tmp/x; from stdin'",
		`copy notes ("to stdout") from '/tmp/x.csv'`,
		"copy notes from '/tmp/x.csv' -- to stdout",
		"copy notes from $q$ to stdout $q$",
	} {
		_, err = PsqlOptions{Commands: []string{sql}}.scripts(nil)
		require.NoError(t, err, sql)
	}
}

func TestSQLCode(t *testing.T) {
	for sql, want := range map[string]string{
		"select 'a;b', \"c;d\" from t;":          "select      ,       from t;",
		"select 'it''s'; select 2":               "select        ; select 2",
		"select e'\\'' ; select 3":               "select e     ; select 3",
		"select 1 -- ; x\nselect 2":              "select 1       \nselect 2",
		"select /* a /* b */ ; */ 1":             "select                   1",
		"select $f$ ; $$ ; $f$, $1, a$b$c":       "select               , $1, a$b$c",
		"select $$ unterminated ;":               "select                  ",
		"select 'unterminated ;":                 "select                ",
		"select \"x\"\"y\"":                      "select       ",
		"do $body$ begin perform 1; end $body$;": "do                                   ;",
		"select 'a\nb', $$\n\n$$ /* \n */ 1":     "select   \n  ,   \n\n      \n    1",
		"select E'abc\\":                         "select E     ",
	} {
		require.Equal(t, want, sqlCode(sql), sql)
		require.Len(t, sqlCode(sql), len(sql), "every byte keeps its offset")
	}
}

func TestJSONValue(t *testing.T) {
	for _, tt := range []struct {
		oid  uint32
		raw  []byte
		want string
	}{
		{pgtype.Int4OID, nil, `null`},
		{pgtype.Int8OID, []byte("9007199254740993"), `9007199254740993`},
		{pgtype.NumericOID, []byte("1.50"), `1.50`},
		{pgtype.NumericOID, []byte("NaN"), `"NaN"`},
		{pgtype.Float8OID, []byte("-Infinity"), `"-Infinity"`},
		{pgtype.Float8OID, []byte("1e+30"), `1e+30`},
		{pgtype.BoolOID, []byte("t"), `true`},
		{pgtype.BoolOID, []byte("f"), `false`},
		{pgtype.JSONBOID, []byte(`{"a": [1, 2]}`), `{"a":[1,2]}`},
		{pgtype.TextOID, []byte("42"), `"42"`},
		{pgtype.TimestamptzOID, []byte("2026-11-01 00:01:00+00"), `"2026-11-01 00:01:00+00"`},
	} {
		got, err := json.Marshal(jsonValue(tt.oid, tt.raw))
		require.NoError(t, err)
		require.Equal(t, tt.want, string(got), "oid %d value %q", tt.oid, tt.raw)
	}
}

func TestStatementResultJSON(t *testing.T) {
	columns := []string{"id", "?column?", "?column?"}
	results := []statementResult{
		{Command: "CREATE TABLE"},
		{
			Command:      "SELECT 1",
			RowsAffected: 1,
			Columns:      columns,
			Rows:         []row{{columns: columns, values: []any{json.Number("2"), "a", nil}}},
		},
	}

	got, err := json.Marshal(results)
	require.NoError(t, err)
	// Row keys keep the query's column order, repeats included.
	require.Equal(t, `[{"command":"CREATE TABLE","rows_affected":0},`+
		`{"command":"SELECT 1","rows_affected":1,"columns":["id","?column?","?column?"],`+
		`"rows":[{"id":2,"?column?":"a","?column?":null}]}]`, string(got))
}

func TestStatementResultJSONNoRows(t *testing.T) {
	got, err := json.Marshal(statementResult{Command: "SELECT 0", Columns: []string{"id"}})
	require.NoError(t, err)
	require.Equal(t, `{"command":"SELECT 0","rows_affected":0,"columns":["id"],"rows":[]}`, string(got))
}

func TestPrintResult(t *testing.T) {
	var out bytes.Buffer
	printResult(&out, statementResult{Command: "INSERT 0 2", RowsAffected: 2})

	columns := []string{"id", "title"}
	printResult(&out, statementResult{
		Command: "SELECT 2",
		Columns: columns,
		Rows: []row{
			{columns: columns, values: []any{json.Number("1"), "Harbor"}},
			{columns: columns, values: []any{json.Number("10"), nil}},
		},
	})
	printResult(&out, statementResult{Command: "SELECT 1", Columns: []string{"ok"}, Rows: []row{{values: []any{true}}}})

	require.Equal(t, `INSERT 0 2
 id | title
----+--------
 1  | Harbor
 10 |
(2 rows)

 ok
----
 t
(1 row)

`, out.String())
}

func TestScriptError(t *testing.T) {
	err := scriptError(&pgconn.PgError{Severity: "ERROR", Code: "42P01", Message: `relation "missing" does not exist`}, 2)
	require.EqualError(t, err, "ERROR: relation \"missing\" does not exist\nThe 2 earlier statement(s) in the same command or file were rolled back, unless it committed them itself.")

	err = scriptError(&pgconn.PgError{Severity: "ERROR", Code: "25001", Message: "VACUUM cannot run inside a transaction block"}, 0)
	require.ErrorContains(t, err, "Run this statement on its own with --command, or install psql")
	require.NotContains(t, err.Error(), "rolled back")

	plain := errors.New("connection reset")
	require.Equal(t, plain, scriptError(plain, 3))
}
