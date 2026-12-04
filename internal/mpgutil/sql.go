package mpgutil

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/superfly/flyctl/iostreams"
)

// statementResult is the outcome of one SQL statement run by RunBuiltin.
type statementResult struct {
	Command      string
	RowsAffected int64
	Columns      []string
	Rows         []row
}

// MarshalJSON includes columns and rows only for statements that return
// rows, and then always, so a query that matches nothing has "rows": [].
func (r statementResult) MarshalJSON() ([]byte, error) {
	type result struct {
		Command      string    `json:"command"`
		RowsAffected int64     `json:"rows_affected"`
		Columns      *[]string `json:"columns,omitempty"`
		Rows         *[]row    `json:"rows,omitempty"`
	}
	out := result{Command: r.Command, RowsAffected: r.RowsAffected}
	if len(r.Columns) > 0 {
		rows := r.Rows
		if rows == nil {
			rows = []row{}
		}
		out.Columns, out.Rows = &r.Columns, &rows
	}
	return json.Marshal(out)
}

// row is one result row. It marshals as a JSON object whose keys keep the
// column order (and any repeated column names) of the query.
type row struct {
	columns []string
	values  []any
}

func (r row) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, name := range r.columns {
		if i > 0 {
			buf.WriteByte(',')
		}
		key, err := json.Marshal(name)
		if err != nil {
			return nil, err
		}
		value, err := json.Marshal(r.values[i])
		if err != nil {
			return nil, err
		}
		buf.Write(key)
		buf.WriteByte(':')
		buf.Write(value)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// RunBuiltin runs the --command and --file SQL with flyctl's own Postgres
// client instead of psql. It's used for --json, and when psql isn't
// installed. Each command or file is sent as one simple query, as psql -c
// does: a file's statements run in one implicit transaction unless the file
// manages transactions itself. psql meta-commands (\copy, \i, \set...) and
// COPY ... FROM STDIN or TO STDOUT are rejected before connecting.
//
// Without --json, results print as aligned tables and command tags, like
// psql. With --json, nothing prints until every statement succeeds; then a
// JSON array with one object per statement is written.
func RunBuiltin(ctx context.Context, connectURL string, options PsqlOptions) error {
	ios := iostreams.FromContext(ctx)

	scripts, err := options.scripts(ios.In)
	if err != nil {
		return err
	}

	conn, err := pgconn.Connect(ctx, connectURL)
	if err != nil {
		return fmt.Errorf("failed to connect to the database: %w", err)
	}
	defer conn.Close(context.WithoutCancel(ctx))

	var results []statementResult
	for _, script := range scripts {
		err := execScript(ctx, conn, script, func(res statementResult) {
			if options.JSON {
				results = append(results, res)
			} else {
				printResult(ios.Out, res)
			}
		})
		if err != nil {
			return sqlError(err)
		}
	}

	if !options.JSON {
		return nil
	}
	if results == nil {
		results = []statementResult{}
	}
	out, err := json.MarshalIndent(results, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(ios.Out, "%s\n", out)
	return err
}

var copyStdio = regexp.MustCompile(`(?is)\bcopy\b[^;]*\b(from\s+stdin|to\s+stdout)\b`)

// scripts returns the SQL to run: each --command, or each --file's contents
// ("-" reads stdin), rejecting psql meta-commands the builtin client can't run.
func (o PsqlOptions) scripts(stdin io.Reader) ([]string, error) {
	scripts := append([]string(nil), o.Commands...)
	for _, file := range o.Files {
		var (
			data []byte
			err  error
		)
		if file == "-" {
			data, err = io.ReadAll(stdin)
		} else {
			data, err = os.ReadFile(file)
		}
		if err != nil {
			return nil, fmt.Errorf("failed to read SQL file: %w", err)
		}
		scripts = append(scripts, string(data))
	}

	for _, script := range scripts {
		for n, line := range strings.Split(script, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), `\`) {
				return nil, fmt.Errorf("line %d: `%s` is a psql meta-command, which needs psql installed; flyctl's built-in client runs only SQL", n+1, strings.TrimSpace(line))
			}
		}
		// The built-in client neither sends COPY data (the server would wait
		// forever) nor prints it.
		if copyStdio.MatchString(script) {
			return nil, errors.New("COPY ... FROM STDIN and COPY ... TO STDOUT need psql installed; with flyctl's built-in client, use INSERT and SELECT instead")
		}
	}

	return scripts, nil
}

// execScript runs one script and calls emit for each statement's result.
func execScript(ctx context.Context, conn *pgconn.PgConn, script string, emit func(statementResult)) error {
	mrr := conn.Exec(ctx, script)
	for mrr.NextResult() {
		rr := mrr.ResultReader()

		var res statementResult
		fields := rr.FieldDescriptions()
		oids := make([]uint32, len(fields))
		for i, fd := range fields {
			res.Columns = append(res.Columns, fd.Name)
			oids[i] = fd.DataTypeOID
		}

		for rr.NextRow() {
			values := make([]any, len(oids))
			for i, raw := range rr.Values() {
				values[i] = jsonValue(oids[i], raw)
			}
			res.Rows = append(res.Rows, row{columns: res.Columns, values: values})
		}

		tag, err := rr.Close()
		if err != nil {
			mrr.Close()
			return err
		}
		res.Command = tag.String()
		res.RowsAffected = tag.RowsAffected()
		emit(res)
	}
	return mrr.Close()
}

// jsonValue converts a text-format Postgres value to the closest JSON value.
// Numbers keep their exact text; NaN and infinities stay strings.
func jsonValue(oid uint32, raw []byte) any {
	if raw == nil {
		return nil
	}
	text := string(raw)

	switch oid {
	case pgtype.BoolOID:
		return text == "t"
	case pgtype.Int2OID, pgtype.Int4OID, pgtype.Int8OID, pgtype.OIDOID,
		pgtype.Float4OID, pgtype.Float8OID, pgtype.NumericOID:
		if _, err := strconv.ParseFloat(text, 64); err == nil && !strings.ContainsAny(text, "aAiI") {
			return json.Number(text)
		}
	case pgtype.JSONOID, pgtype.JSONBOID:
		if json.Valid(raw) {
			return json.RawMessage(text)
		}
	}
	return text
}

// printResult writes a statement's result the way psql does: an aligned
// table and row count for queries, the command tag otherwise.
func printResult(w io.Writer, res statementResult) {
	if len(res.Columns) == 0 {
		fmt.Fprintln(w, res.Command)
		return
	}

	cells := make([][]string, len(res.Rows))
	widths := make([]int, len(res.Columns))
	for i, name := range res.Columns {
		widths[i] = utf8.RuneCountInString(name)
	}
	for r, row := range res.Rows {
		cells[r] = make([]string, len(row.values))
		for i, v := range row.values {
			cells[r][i] = displayValue(v)
			widths[i] = max(widths[i], utf8.RuneCountInString(cells[r][i]))
		}
	}

	line := func(values []string) {
		parts := make([]string, len(values))
		for i, v := range values {
			parts[i] = " " + v + strings.Repeat(" ", widths[i]-utf8.RuneCountInString(v)) + " "
		}
		fmt.Fprintln(w, strings.TrimRight(strings.Join(parts, "|"), " "))
	}

	line(res.Columns)
	rules := make([]string, len(widths))
	for i, width := range widths {
		rules[i] = strings.Repeat("-", width+2)
	}
	fmt.Fprintln(w, strings.Join(rules, "+"))
	for _, values := range cells {
		line(values)
	}

	if len(res.Rows) == 1 {
		fmt.Fprintln(w, "(1 row)")
	} else {
		fmt.Fprintf(w, "(%d rows)\n", len(res.Rows))
	}
	fmt.Fprintln(w)
}

func displayValue(v any) string {
	switch v := v.(type) {
	case nil:
		return ""
	case bool:
		if v {
			return "t"
		}
		return "f"
	case json.Number:
		return string(v)
	case json.RawMessage:
		return string(v)
	default:
		return fmt.Sprint(v)
	}
}

// sqlError adds the server's detail and hint to a Postgres error.
func sqlError(err error) error {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return err
	}

	msg := fmt.Sprintf("%s: %s", pgErr.Severity, pgErr.Message)
	if pgErr.Detail != "" {
		msg += "\nDETAIL: " + pgErr.Detail
	}
	if pgErr.Hint != "" {
		msg += "\nHINT: " + pgErr.Hint
	}
	return errors.New(msg)
}
