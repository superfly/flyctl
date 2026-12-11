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
// manages transactions itself. Rows after COPY ... FROM STDIN, up to a line
// holding only \. as in pg_dump output, are loaded too: a file with them is
// sent as several queries inside BEGIN and COMMIT, so it still succeeds or
// fails as a whole unless it commits itself. Other psql meta-commands (\copy, \i,
// \set...), except pg_dump's \restrict and \unrestrict, and COPY whose
// data isn't inline are rejected before connecting.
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
	for _, s := range scripts {
		if err := ctx.Err(); err != nil {
			runErr = err
			break
		}
		var scriptResults []statementResult
		err := execScript(queryCtx, ctx, conn, s, func(res statementResult) {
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

// copyFromStdinStatement matches a whole COPY ... FROM STDIN statement, as
// pg_dump writes before each table's rows.
var copyFromStdinStatement = regexp.MustCompile(`(?is)^\s*copy\b[^;]*\bfrom\s+stdin\b[^;]*;$`)

// script is one --command or --file, split into the SQL to send as simple
// queries and the COPY ... FROM STDIN statements whose rows follow them
// inline, as in pg_dump output.
type script []scriptPart

// scriptPart is SQL to run as one simple query or, when copy is set, one
// COPY ... FROM STDIN statement and its rows, in COPY's text or CSV format.
type scriptPart struct {
	sql  string
	copy bool
	data string
}

// hasCopy reports whether the script loads rows with COPY.
func (s script) hasCopy() bool {
	for _, part := range s {
		if part.copy {
			return true
		}
	}

	return false
}

// scripts returns the SQL to run: each --command, or each --file's contents
// ("-" reads stdin), rejecting psql meta-commands the builtin client can't run.
func (o PsqlOptions) scripts(stdin io.Reader) ([]script, error) {
	texts := append([]string(nil), o.Commands...)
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
		texts = append(texts, string(data))
	}

	scripts := make([]script, 0, len(texts))
	for _, text := range texts {
		s, err := parseScript(text)
		if err != nil {
			return nil, err
		}
		scripts = append(scripts, s)
	}

	return scripts, nil
}

// parseScript splits text at each COPY ... FROM STDIN statement that is
// followed by its rows and a line holding only \. (as in pg_dump output),
// and checks the SQL around them with checkSQL. The rows aren't checked:
// they may start with \N (NULL) or hold quotes and semicolons. A script
// without such rows is one part, the whole text.
func parseScript(text string) (script, error) {
	var parts script
	pos, line := 0, 1 // start of the text not yet in parts, and its line
	for {
		rest := text[pos:]
		copyStart, copyEnd, dataStart := nextCopy(rest)
		if copyStart < 0 {
			break
		}

		dataEnd, after, ok := copyDataEnd(rest, dataStart)
		if !ok {
			return nil, fmt.Errorf("line %d: the COPY ... FROM STDIN rows starting here have no closing line holding only \\.", line+strings.Count(rest[:dataStart], "\n"))
		}
		sql, err := checkSQL(rest[:copyStart], line)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(sqlCode(sql)) != "" {
			parts = append(parts, scriptPart{sql: sql})
		}
		parts = append(parts, scriptPart{sql: strings.TrimSpace(rest[copyStart:copyEnd]), copy: true, data: rest[dataStart:dataEnd]})
		pos += after
		line += strings.Count(rest[:after], "\n")
	}

	sql, err := checkSQL(text[pos:], line)
	if err != nil {
		return nil, err
	}
	if len(parts) == 0 || strings.TrimSpace(sqlCode(sql)) != "" {
		parts = append(parts, scriptPart{sql: sql})
	}

	return parts, nil
}

// nextCopy finds the first COPY ... FROM STDIN statement in text whose rows
// start on the next line. It returns where the statement starts and ends
// and where its rows start, or copyStart -1 if there is none. It reads text
// only up to that statement: the rows after it aren't SQL.
func nextCopy(text string) (copyStart, copyEnd, dataStart int) {
	copyStart = -1
	stmtStart := 0
	scanSQL(text, func(code string, i int) bool {
		start := skipRestrictLines(code, stmtStart)
		stmtStart = i + 1
		if !copyFromStdinStatement.MatchString(code[start : i+1]) {
			return false
		}
		// The rows start on the next line. Without them, this COPY
		// expects its data from stdin, which checkSQL rejects.
		lineEnd := strings.IndexByte(text[i+1:], '\n')
		if lineEnd < 0 || strings.TrimSpace(text[i+1:i+1+lineEnd]) != "" {
			return false
		}
		copyStart, copyEnd, dataStart = start, i+1, i+1+lineEnd+1

		return true
	})

	return copyStart, copyEnd, dataStart
}

// skipRestrictLines returns where the statement starting at code[start]
// really starts, past blank space and pg_dump's \restrict and \unrestrict
// lines, which aren't part of it.
func skipRestrictLines(code string, start int) int {
	for {
		trimmed := strings.TrimLeftFunc(code[start:], unicode.IsSpace)
		start = len(code) - len(trimmed)
		if !isRestrictLine(trimmed) {
			return start
		}
		n := strings.IndexByte(trimmed, '\n')
		if n < 0 {
			return len(code)
		}
		start += n + 1
	}
}

// isRestrictLine reports whether line starts with pg_dump's \restrict or
// \unrestrict meta-command.
func isRestrictLine(line string) bool {
	command, _, _ := strings.Cut(strings.TrimSpace(firstLine(line)), " ")

	return command == `\restrict` || command == `\unrestrict`
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// copyDataEnd finds the line holding only \. that ends COPY rows starting
// at text[start]. It returns where the rows end and where the text after
// that line starts.
func copyDataEnd(text string, start int) (dataEnd, after int, ok bool) {
	for lineStart := start; lineStart < len(text); {
		lineEnd, next := len(text), len(text)
		if n := strings.IndexByte(text[lineStart:], '\n'); n >= 0 {
			lineEnd, next = lineStart+n, lineStart+n+1
		}
		if strings.TrimRight(text[lineStart:lineEnd], "\r") == `\.` {
			return lineStart, next, true
		}
		lineStart = next
	}

	return 0, 0, false
}

// checkSQL rejects psql meta-commands in sql, which starts on line
// firstLine of its script, and COPY that would need psql to send or print
// its data. pg_dump's \restrict and \unrestrict lines are allowed: they only
// guard psql's own meta-commands, which the built-in client never runs. It
// returns sql with them blanked out.
func checkSQL(sql string, firstLine int) (string, error) {
	// Check SQL code only: a line inside a string, a dollar-quoted function
	// body or a comment can start with a backslash too. sqlCode keeps every
	// byte's position, so the meta-command is at the same line and column in
	// sql.
	code := sqlCode(sql)
	lines := strings.Split(sql, "\n")
	codeLines := strings.Split(code, "\n")
	for n, line := range codeLines {
		trimmed := strings.TrimLeftFunc(line, unicode.IsSpace)
		if !strings.HasPrefix(trimmed, `\`) {
			continue
		}
		col := len(line) - len(trimmed)
		meta := strings.TrimSpace(lines[n][col:])
		if isRestrictLine(meta) {
			// Keep what's before the backslash: it can close a string or
			// comment from the line before.
			lines[n] = lines[n][:col] + strings.Repeat(" ", len(lines[n])-col)
			codeLines[n] = line[:col] + strings.Repeat(" ", len(line)-col)
			continue
		}

		return "", fmt.Errorf("line %d: `%s` is a psql meta-command, which needs psql installed; flyctl's built-in client runs only SQL", firstLine+n, meta)
	}
	// The built-in client neither sends COPY data it wasn't given inline
	// (the server would wait forever) nor prints it.
	if copyStdio.MatchString(strings.Join(codeLines, "\n")) {
		return "", errors.New("COPY ... FROM STDIN and COPY ... TO STDOUT need psql installed; with flyctl's built-in client, use INSERT and SELECT, or put the rows on the lines after COPY ... FROM STDIN; and end them with a line holding only \\. as pg_dump does")
	}

	return strings.Join(lines, "\n"), nil
}

// sqlCode blanks out the string literals, quoted identifiers, dollar-quoted
// strings and comments in sql, so a check for keywords and semicolons sees
// only SQL code: a ';' or "stdin" inside a string doesn't count. Every
// blanked byte becomes a space, except newlines, which stay, so each byte of
// the result is at the same offset, line and column as in sql.
func sqlCode(sql string) string {
	return scanSQL(sql, nil)
}

// scanSQL is sqlCode, calling onSemicolon (if set) with the code so far at
// each ';' in SQL code, at sql[i]. It stops there when onSemicolon returns
// true, so the text after it isn't read.
func scanSQL(sql string, onSemicolon func(code string, i int) bool) string {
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
			if c == ';' && onSemicolon != nil && onSemicolon(b.String(), i) {
				return b.String()
			}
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
// A script without COPY rows goes to the server as one simple query. One
// with them is sent in pieces, so it runs in a transaction to keep its
// statements succeeding or failing together, as in one query. ctx runs the
// statements; once stop is done (Ctrl+C), no further piece is sent and the
// transaction rolls back instead of committing.
func execScript(ctx, stop context.Context, conn *pgconn.PgConn, s script, emit func(statementResult)) error {
	if !s.hasCopy() {
		return execSQL(ctx, conn, s[0].sql, emit)
	}

	if err := conn.Exec(ctx, "BEGIN").Close(); err != nil {
		return err
	}
	rollback := func(err error) error {
		_ = conn.Exec(ctx, "ROLLBACK").Close()
		return err
	}
	for _, part := range s {
		// A cancel request that arrives between two pieces finds nothing
		// running, so the server ignores it: check here as well.
		if err := stop.Err(); err != nil {
			return rollback(err)
		}
		var err error
		if part.copy {
			var tag pgconn.CommandTag
			if tag, err = conn.CopyFrom(ctx, strings.NewReader(part.data), part.sql); err == nil {
				emit(statementResult{Command: tag.String(), RowsAffected: tag.RowsAffected()})
			}
		} else {
			err = execSQL(ctx, conn, part.sql, emit)
		}
		if err != nil {
			return rollback(err)
		}
	}
	if err := stop.Err(); err != nil {
		return rollback(err)
	}

	return conn.Exec(ctx, "COMMIT").Close()
}

// execSQL sends sql as one simple query and calls emit for each statement's
// result.
func execSQL(ctx context.Context, conn *pgconn.PgConn, sql string, emit func(statementResult)) error {
	mrr := conn.Exec(ctx, sql)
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
		msg += "\nflyctl's built-in client runs each command or file in one transaction. Run this statement on its own with --command, or install psql and leave out --json to run a file statement by statement."
	}
	if done > 0 {
		msg += fmt.Sprintf("\nThe %d earlier statement(s) in the same command or file were rolled back, unless it committed them itself.", done)
	}

	return errors.New(msg)
}
