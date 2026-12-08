package sprites

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sprites "github.com/superfly/sprites-go"

	"github.com/superfly/flyctl/internal/spritestate"
)

// chunkReader returns one slice per Read, splitting a slice that doesn't fit,
// like net/http's chunked reader does with coalesced or oversized chunks.
type chunkReader [][]byte

func (r *chunkReader) Read(p []byte) (int, error) {
	if len(*r) == 0 {
		return 0, io.EOF
	}

	n := copy(p, (*r)[0])
	if (*r)[0] = (*r)[0][n:]; len((*r)[0]) == 0 {
		*r = (*r)[1:]
	}

	return n, nil
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// The decoder matches the sprite CLI's, including what it cannot tell apart.
func TestDemuxExecHTTP(t *testing.T) {
	big := strings.Repeat("a", 100_000)

	tests := []struct {
		name           string
		reads          []string
		stdout, stderr string
		code           int
		wantErr        bool
	}{
		{name: "stdout and exit in one read", reads: []string{"\x01traced\n\x03\x00"}, stdout: "traced\n"},
		// No length prefix, so the second chunk's id byte can't be told apart from output.
		{name: "two stdout chunks in one read", reads: []string{"\x01foo\n\x01bar\n\x03\x00"}, stdout: "foo\n\x01bar\n"},
		{name: "error then exit in one read", reads: []string{"\x02sprite stopped\n\x03\x01"}, stderr: "sprite stopped\n", code: 1},
		{name: "exit in its own read", reads: []string{"\x01out\n", "\x02err\n", "\x03\x07"}, stdout: "out\n", stderr: "err\n", code: 7},
		{name: "exit with no payload", reads: []string{"\x01out\n", "\x03"}, stdout: "out\n", code: 255},
		{name: "chunk larger than the read buffer", reads: []string{"\x01" + big, "\x03\x00"}, stdout: big},
		{name: "0x03 in output before the next frame", reads: []string{"\x01a\x03", "\x02b\x03\x00"}, stdout: "a\x03", stderr: "b"},
		{name: "no exit frame", reads: []string{"\x01partial\x03"}, stdout: "partial\x03", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var r chunkReader
			for _, s := range tt.reads {
				r = append(r, []byte(s))
			}

			var stdout, stderr bytes.Buffer

			code, err := demuxExecHTTP(&r, &stdout, &stderr)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.code, code)
			}

			assert.Equal(t, tt.stdout, stdout.String())
			assert.Equal(t, tt.stderr, stderr.String())
		})
	}
}

// A prompt must show before the command waits on stdin, not when the next
// frame arrives.
func TestDemuxExecHTTPWritesOutputBeforeNextRead(t *testing.T) {
	r := chunkReader{[]byte("\x01Continue? [y/N] "), []byte("\x03\x00")}

	var stdout, shown bytes.Buffer

	body := readerFunc(func(p []byte) (int, error) {
		if len(r) == 1 {
			shown.Write(stdout.Bytes())
		}

		return r.Read(p)
	})

	code, err := demuxExecHTTP(body, &stdout, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Equal(t, "Continue? [y/N] ", shown.String())
}

func TestExecHTTPPost(t *testing.T) {
	var (
		query     url.Values
		userAgent string
		ctype     string
	)

	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		query, userAgent, ctype = r.URL.Query(), r.Header.Get("User-Agent"), r.Header.Get("Content-Type")
		// Frames written separately can reach the client merged, which the
		// decoder can't split (see TestDemuxExecHTTP), so stdout and the exit
		// frame, which is always found, are all this sends.
		_, _ = w.Write([]byte("\x01hello\n\x03\x02"))
	})

	e := newEnv(t, newExec(), "--sprite", "dev", "--http-post", "--dir", "/app", "-e", "A=1", "-e", "B=2", "--", "cat", "-n")
	e.in.WriteString("piped input")

	err := runExec(e.ctx, testSession(api))
	assert.Equal(t, 2, exitCode(t, err))

	assert.Equal(t, []string{"POST /v1/sprites/dev/exec?cmd=cat&cmd=-n&dir=%2Fapp&env=A%3D1&env=B%3D2&path=cat&stdin=true"}, api.requests)
	assert.Equal(t, []string{"piped input"}, api.bodies)
	assert.Equal(t, []string{"cat", "-n"}, query["cmd"])
	assert.Equal(t, "application/octet-stream", ctype)
	assert.True(t, strings.HasPrefix(userAgent, "flyctl/"), userAgent)
	assert.Equal(t, "hello\n", e.out.String())
	assert.Empty(t, e.errOut.String())
}

func TestExecHTTPPostWithoutStdin(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("\x01ok\x03\x00"))
	})

	e := newEnv(t, newExec(), "--sprite", "dev", "--http-post", "--no-stdin", "true")
	require.NoError(t, runExec(e.ctx, testSession(api)))

	assert.Equal(t, []string{"POST /v1/sprites/dev/exec?cmd=true&path=true"}, api.requests)
	assert.Equal(t, []string{""}, api.bodies)
	assert.Equal(t, "ok", e.out.String())
}

// A connection that could not be made means the command never started, so
// it is retried, but not with stdin, which may be spent.
func TestExecHTTPPostRetriesRefusedConnection(t *testing.T) {
	fastRetries(t)

	// Take a free port, then close it so connections to it are refused
	// until the server starts listening there.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	s := &session{Org: "acme", APIURL: "http://" + addr, Token: "test-token"}
	s.Client = sprites.New(s.Token, sprites.WithBaseURL(s.APIURL), sprites.WithDisableControl())

	e := newEnv(t, newExec(), "--sprite", "dev", "--http-post", "cat")
	e.in.WriteString("input")
	require.Error(t, runExec(e.ctx, s))
	assert.NotContains(t, e.errOut.String(), "retrying")

	// isTransient recognizes a refused connection by the Unix wording.
	if runtime.GOOS == "windows" {
		return
	}

	e = newEnv(t, newExec(), "--sprite", "dev", "--http-post", "--no-stdin", "true")
	err = runExec(e.ctx, s)
	require.ErrorContains(t, err, "connection refused")
	assert.Equal(t, startAttempts()-1, strings.Count(e.errOut.String(), "retrying"))
}

// POST /exec answers only once the command writes or exits, so a 503 may
// come from a proxy after the command started, and it is not retried.
func TestExecHTTPPostDoesNotRetryUnavailable(t *testing.T) {
	fastRetries(t)

	attempts := 0
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.WriteHeader(http.StatusServiceUnavailable)
	})

	e := newEnv(t, newExec(), "--sprite", "dev", "--http-post", "--no-stdin", "true")
	err := runExec(e.ctx, testSession(api))
	require.ErrorContains(t, err, "http exec failed: status 503")
	assert.Equal(t, 1, attempts)
}

func TestExecHTTPPostReportsAPIError(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"sprite not found"}`))
	})

	e := newEnv(t, newExec(), "--sprite", "dev", "--http-post", "--no-stdin", "true")
	err := runExec(e.ctx, testSession(api))
	require.ErrorContains(t, err, "http exec failed: status 404: sprite not found")
}

func TestExecHTTPPostRejectsTTYAndTimeout(t *testing.T) {
	for flag, args := range map[string][]string{
		"--tty":     {"--tty"},
		"--timeout": {"--timeout", "1m"},
	} {
		e := newEnv(t, newExec(), append(append([]string{"--sprite", "dev", "--http-post"}, args...), "true")...)
		err := runExec(e.ctx, &session{Org: "acme"})
		require.ErrorContains(t, err, "--http-post is not supported with "+flag)
	}
}

// A rejected saved token is forgotten, not renewed and the command rerun,
// since the rejected request may already have carried some of stdin.
func TestExecHTTPPostRejectedTokenWithStdinIsNotRerun(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})

	e := newEnv(t, newExec(), "--sprite", "dev", "--http-post", "cat")
	e.in.WriteString("input")

	key := spritestate.TokenKey(api.URL, "acme")
	require.NoError(t, spritestate.Save(e.configDir, &spritestate.State{Tokens: map[string]string{key: "test-token"}}))

	s := testSession(api)
	s.cached = true

	err := runExec(e.ctx, s)
	require.ErrorContains(t, err, "has been forgotten")
	assert.False(t, isUnauthorized(err), "withSession must not rerun the command")

	st, err := spritestate.Load(e.configDir)
	require.NoError(t, err)
	assert.Empty(t, st.Tokens[key])
}

// A request that fails to connect is reported without its query, which
// carries the command's environment.
func TestExecHTTPPostErrorOmitsQuery(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {})
	s := testSession(api)
	api.Close()

	e := newEnv(t, newExec(), "--sprite", "dev", "--http-post", "-e", "API_KEY=secret", "env")
	e.in.WriteString("input")

	err := runExec(e.ctx, s)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secret")
	assert.NotContains(t, e.errOut.String(), "secret")
}

// A status other than 200 that is not an error is still a failure, reported
// with its status.
func TestExecHTTPPostUnexpectedStatus(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	e := newEnv(t, newExec(), "--sprite", "dev", "--http-post", "--no-stdin", "true")
	err := runExec(e.ctx, testSession(api))
	require.ErrorContains(t, err, "http exec failed: status 204")
}
