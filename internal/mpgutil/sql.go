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
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/superfly/flyctl/internal/tracing"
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
// A command or file's results are kept until all of its statements have
// run: if one fails, the earlier ones roll back with it, so their results
// are left out rather than shown as if they took effect. Without --json,
// results print as aligned tables and command tags, like psql, after each
// command or file. With --json, a JSON array with one object per statement
// is written at the end, and also when a command or file fails, listing the
// ones that finished before it (they are committed); then the error is
// returned.
//
// Ctrl+C sends Postgres a cancel request and waits for the running statement
// to stop, so it doesn't go on to commit after flyctl exits.
func RunBuiltin(ctx context.Context, connectURL string, options PsqlOptions) error {
	ios := iostreams.FromContext(ctx)

	scripts, err := options.scripts(ios.In)
	if err != nil {
		return tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorMPGSQLInput)
	}

	conn, err := pgconn.Connect(ctx, connectURL)
	if err != nil {
		return tracing.WithWorkflowErrorFallback(fmt.Errorf("failed to connect to the database: %w", err), tracing.WorkflowErrorMPGConnection)
	}
	defer conn.Close(context.WithoutCancel(ctx))

	// pgconn's own reaction to a canceled context only drops the connection,
	// which leaves the statement running on the server. Run statements
	// without ctx's cancellation and send a cancel request instead, waiting
	// for it to finish before returning: the proxy it goes through stops as
	// soon as this function returns.
	queryCtx := context.WithoutCancel(ctx)
	cancelDone := make(chan struct{})
	stopCancel := context.AfterFunc(ctx, func() {
		defer close(cancelDone)
		cancelQuery(conn)
	})
	defer func() {
		if !stopCancel() {
			<-cancelDone
		}
	}()

	var (
		results []statementResult
		runErr  error
	)
	for _, script := range scripts {
		if err := ctx.Err(); err != nil {
			runErr = err
			break
		}
		var scriptResults []statementResult
		err := execScript(queryCtx, conn, script, func(res statementResult) {
			scriptResults = append(scriptResults, res)
		})
		if err != nil {
			runErr = tracing.WithWorkflowErrorFallback(scriptError(err, len(scriptResults)), tracing.WorkflowErrorMPGSQLExecution)
			break
		}
		if options.JSON {
			results = append(results, scriptResults...)
			continue
		}
		for _, res := range scriptResults {
			printResult(ios.Out, res)
		}
	}

	if !options.JSON {
		return runErr
	}
	if results == nil {
		results = []statementResult{}
	}
	out, err := json.MarshalIndent(results, "", "  ")
	if err != nil {
		return errors.Join(runErr, tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorMPGPsqlIO))
	}
	if _, err := fmt.Fprintf(ios.Out, "%s\n", out); err != nil {
		return errors.Join(runErr, tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorMPGPsqlIO))
	}

	return runErr
}

// cancelTimeout bounds how long Ctrl+C waits for the server to stop a
// statement before flyctl gives up on the connection.
const cancelTimeout = 10 * time.Second

// cancelQuery asks the server to stop conn's running statement. The
// statement then fails with "canceling statement due to user request". If
// the request can't be sent, or the server doesn't answer in time, reads on
// conn time out so the caller isn't stuck waiting.
func cancelQuery(conn *pgconn.PgConn) {
	ctx, cancel := context.WithTimeout(context.Background(), cancelTimeout)
	defer cancel()
	if err := conn.CancelRequest(ctx); err != nil {
		_ = conn.Conn().SetDeadline(time.Now())
		return
	}
	_ = conn.Conn().SetDeadline(time.Now().Add(cancelTimeout))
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
		// Check SQL code only: a line inside a string, a dollar-quoted
		// function body or a comment can start with a backslash too.
		// sqlCode keeps every byte's position, so the meta-command is at the
		// same line and column in script.
		code := sqlCode(script)
		lines := strings.Split(script, "\n")
		for n, line := range strings.Split(code, "\n") {
			if trimmed := strings.TrimLeftFunc(line, unicode.IsSpace); strings.HasPrefix(trimmed, `\`) {
				meta := strings.TrimSpace(lines[n][len(line)-len(trimmed):])
				return nil, fmt.Errorf("line %d: `%s` is a psql meta-command, which needs psql installed; flyctl's built-in client runs only SQL", n+1, meta)
			}
		}
		// The built-in client neither sends COPY data (the server would wait
		// forever) nor prints it.
		if copyStdio.MatchString(code) {
			return nil, errors.New("COPY ... FROM STDIN and COPY ... TO STDOUT need psql installed; with flyctl's built-in client, use INSERT and SELECT instead")
		}
	}

	return scripts, nil
}

// sqlCode blanks out the string literals, quoted identifiers, dollar-quoted
// strings and comments in sql, so a check for keywords and semicolons sees
// only SQL code: a ';' or "stdin" inside a string doesn't count. Every
// blanked byte becomes a space, except newlines, which stay, so each byte of
// the result is at the same offset, line and column as in sql.
func sqlCode(sql string) string {
	var b strings.Builder
	blank := func(start, end int) {
		// A trailing escape in an unterminated E'...' string can step end
		// past the last byte.
		end = min(end, len(sql))
		for _, c := range []byte(sql[start:end]) {
			if c == '\n' {
				b.WriteByte('\n')
			} else {
				b.WriteByte(' ')
			}
		}
	}
	for i := 0; i < len(sql); {
		c := sql[i]
		start := i
		switch {
		case strings.HasPrefix(sql[i:], "--"):
			end := strings.IndexByte(sql[i:], '\n')
			if end < 0 {
				end = len(sql) - i
			}
			i += end
			blank(start, i)
		case strings.HasPrefix(sql[i:], "/*"):
			// Block comments nest in Postgres.
			for depth := 0; i < len(sql); {
				if strings.HasPrefix(sql[i:], "/*") {
					depth++
					i += 2
				} else if strings.HasPrefix(sql[i:], "*/") {
					depth--
					i += 2
					if depth == 0 {
						break
					}
				} else {
					i++
				}
			}
			blank(start, i)
		case c == '\'' || c == '"':
			// E'...' strings allow backslash escapes, such as \'.
			escapes := c == '\'' && i > 0 && (sql[i-1] == 'e' || sql[i-1] == 'E') && (i == 1 || !isIdentByte(sql[i-2]))
			for i++; i < len(sql); i++ {
				if escapes && sql[i] == '\\' {
					i++
					continue
				}
				if sql[i] == c {
					// A doubled quote is an escaped quote.
					if i+1 < len(sql) && sql[i+1] == c {
						i++
						continue
					}
					i++

					break
				}
			}
			blank(start, i)
		case c == '$' && (i == 0 || !isIdentByte(sql[i-1])) && dollarTag(sql[i:]) != "":
			tag := dollarTag(sql[i:])
			end := strings.Index(sql[i+len(tag):], tag)
			if end < 0 {
				i = len(sql)
			} else {
				i += len(tag) + end + len(tag)
			}
			blank(start, i)
		default:
			b.WriteByte(c)
			i++
		}
	}

	return b.String()
}

// dollarTag returns the opening $tag$ (or $$) of a dollar-quoted string at
// the start of s, or "" if there isn't one.
func dollarTag(s string) string {
	j := 1
	for j < len(s) && s[j] != '$' && isIdentByte(s[j]) {
		j++
	}
	if j >= len(s) || s[j] != '$' || (j > 1 && s[1] >= '0' && s[1] <= '9') {
		return ""
	}

	return s[:j+1]
}

// isIdentByte reports whether c can be part of an unquoted identifier.
func isIdentByte(c byte) bool {
	return c == '_' || c == '$' || c >= 0x80 ||
		(c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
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

// scriptError adds the server's detail and hint to a Postgres error, and
// says what happened to the statements of the same command or file that ran
// before the failing one (done of them).
func scriptError(err error, done int) error {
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
	// 25001 is active_sql_transaction: CREATE INDEX CONCURRENTLY, VACUUM,
	// CREATE DATABASE and the like can't share a query with other statements.
	if pgErr.Code == "25001" {
		msg += "\nflyctl's built-in client sends each command or file as one query, which Postgres runs as one transaction. Run this statement on its own with --command, or install psql and leave out --json to run a file statement by statement."
	}
	if done > 0 {
		msg += fmt.Sprintf("\nThe %d earlier statement(s) in the same command or file were rolled back, unless it committed them itself.", done)
	}

	return errors.New(msg)
}
