package mpgutil

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/require"
)

func TestScripts(t *testing.T) {
	file := filepath.Join(t.TempDir(), "notes.sql")
	require.NoError(t, os.WriteFile(file, []byte("insert into notes values (1);\n"), 0o600))

	got, err := PsqlOptions{Commands: []string{"select 1", ""}}.scripts(nil)
	require.NoError(t, err)
	require.Equal(t, []string{"select 1", ""}, got)

	got, err = PsqlOptions{Files: []string{file, "-"}}.scripts(strings.NewReader("select 2;"))
	require.NoError(t, err)
	require.Equal(t, []string{"insert into notes values (1);\n", "select 2;"}, got)

	_, err = PsqlOptions{Files: []string{filepath.Join(t.TempDir(), "missing.sql")}}.scripts(nil)
	require.ErrorContains(t, err, "failed to read SQL file")

	_, err = PsqlOptions{Commands: []string{"select 1;\n  \\copy notes to 'x.csv'"}}.scripts(nil)
	require.ErrorContains(t, err, "line 2: `\\copy notes to 'x.csv'` is a psql meta-command")

	for _, sql := range []string{"COPY notes FROM STDIN;", "copy notes (id)\n  from stdin with csv", "copy (select 1) to stdout"} {
		_, err = PsqlOptions{Commands: []string{sql}}.scripts(nil)
		require.ErrorContains(t, err, "need psql installed", sql)
	}
	_, err = PsqlOptions{Commands: []string{"copy notes from '/tmp/notes.csv'; select 'stdin'"}}.scripts(nil)
	require.NoError(t, err)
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
