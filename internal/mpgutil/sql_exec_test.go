package mpgutil

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/require"
)

// fakePostgres is a Postgres server that answers every simple query with
// success, except one containing "fail", and accepts COPY ... FROM STDIN.
// It records what it was sent, one entry per query, with COPY rows after
// the statement.
type fakePostgres struct {
	mu   sync.Mutex
	sent []string
}

func (f *fakePostgres) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.sent...)
}

func (f *fakePostgres) record(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, s)
}

// connect starts the server and returns a connection to it.
func (f *fakePostgres) connect(t *testing.T) *pgconn.PgConn {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })

	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		f.serve(pgproto3.NewBackend(c, c))
	}()

	conn, err := pgconn.Connect(context.Background(), fmt.Sprintf("postgres://u@%s/db?sslmode=disable", ln.Addr()))
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close(context.Background()) })

	return conn
}

func (f *fakePostgres) serve(b *pgproto3.Backend) {
	if _, err := b.ReceiveStartupMessage(); err != nil {
		return
	}
	b.Send(&pgproto3.AuthenticationOk{})
	b.Send(&pgproto3.BackendKeyData{ProcessID: 1, SecretKey: []byte{0, 0, 0, 1}})
	b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	if b.Flush() != nil {
		return
	}

	for {
		msg, err := b.Receive()
		if err != nil {
			return
		}
		q, ok := msg.(*pgproto3.Query)
		if !ok {
			return // Terminate
		}
		sql := strings.TrimSpace(q.String)
		switch {
		case strings.Contains(sql, "fail"):
			f.record(sql)
			b.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: "23505", Message: "duplicate key"})
		case strings.HasPrefix(strings.ToUpper(sql), "COPY"):
			b.Send(&pgproto3.CopyInResponse{ColumnFormatCodes: []uint16{0}})
			if b.Flush() != nil {
				return
			}
			var rows strings.Builder
		copyLoop:
			for {
				msg, err := b.Receive()
				if err != nil {
					return
				}
				switch m := msg.(type) {
				case *pgproto3.CopyData:
					rows.Write(m.Data)
				case *pgproto3.CopyDone:
					break copyLoop
				default:
					return
				}
			}
			f.record(sql + "\n" + rows.String())
			b.Send(&pgproto3.CommandComplete{CommandTag: fmt.Appendf(nil, "COPY %d", strings.Count(rows.String(), "\n"))})
		default:
			f.record(sql)
			command, _, _ := strings.Cut(sql, " ")
			b.Send(&pgproto3.CommandComplete{CommandTag: []byte(strings.ToUpper(strings.TrimSuffix(command, ";")))})
		}
		b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		if b.Flush() != nil {
			return
		}
	}
}

func TestExecScriptCopy(t *testing.T) {
	s, err := parseScript("create table t (x int);\ncopy t from stdin;\n1\n2\n\\.\nselect 1;\n")
	require.NoError(t, err)

	f := &fakePostgres{}
	var results []string
	err = execScript(context.Background(), context.Background(), f.connect(t), s, func(r statementResult) {
		results = append(results, r.Command)
	})
	require.NoError(t, err)
	require.Equal(t, []string{"BEGIN", "create table t (x int);", "copy t from stdin;\n1\n2\n", "select 1;", "COMMIT"}, f.log())
	require.Equal(t, []string{"CREATE", "COPY 2", "SELECT"}, results)
}

func TestExecScriptCopyRollsBack(t *testing.T) {
	s, err := parseScript("copy t from stdin;\n1\n\\.\nselect fail;\n")
	require.NoError(t, err)

	f := &fakePostgres{}
	err = execScript(context.Background(), context.Background(), f.connect(t), s, func(statementResult) {})
	require.ErrorContains(t, err, "duplicate key")
	require.Equal(t, []string{"BEGIN", "copy t from stdin;\n1\n", "select fail;", "ROLLBACK"}, f.log())
}

// A Ctrl+C between two pieces stops the rest and rolls back, rather than
// committing what the user tried to stop.
func TestExecScriptCopyStops(t *testing.T) {
	s, err := parseScript("copy a from stdin;\n1\n\\.\ncopy b from stdin;\n2\n\\.\n")
	require.NoError(t, err)

	f := &fakePostgres{}
	stop, cancel := context.WithCancel(context.Background())
	defer cancel()
	err = execScript(context.Background(), stop, f.connect(t), s, func(statementResult) { cancel() })
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, []string{"BEGIN", "copy a from stdin;\n1\n", "ROLLBACK"}, f.log())
}

// Without COPY rows a script is still one query, with no BEGIN or COMMIT
// around it, as before.
func TestExecScriptWithoutCopy(t *testing.T) {
	s, err := parseScript("insert into t values (1);\n")
	require.NoError(t, err)

	f := &fakePostgres{}
	err = execScript(context.Background(), context.Background(), f.connect(t), s, func(statementResult) {})
	require.NoError(t, err)
	require.Equal(t, []string{"insert into t values (1);"}, f.log())
}
