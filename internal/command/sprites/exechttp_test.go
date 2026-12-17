package sprites

import (
	"bytes"
	"encoding/binary"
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

// frame encodes one length-framed POST /exec frame.
func frame(id byte, payload string) string {
	var n [4]byte
	binary.BigEndian.PutUint32(n[:], uint32(len(payload)))

	return string(id) + string(n[:]) + payload
}

// framed writes a length-framed POST /exec response, as a server that
// honored frames=length does.
func framed(w http.ResponseWriter, frames ...string) {
	w.Header().Set(execFramesHeader, "length")
	_, _ = w.Write([]byte(strings.Join(frames, "")))
}

// Length framing splits frames however the reads cut them, including stream
// bytes inside the output.
func TestDemuxExecHTTP(t *testing.T) {
	big := strings.Repeat("a", 100_000)
	all := frame(1, "foo\x01\x03\n") + frame(2, "err\n") + frame(1, big) + frame(3, "\x07")

	tests := []struct {
		name           string
		reads          []string
		stdout, stderr string
		code           int
		wantErr        string
	}{
		{name: "all in one read", reads: []string{all}, stdout: "foo\x01\x03\n" + big, stderr: "err\n", code: 7},
		{name: "one byte per read", reads: strings.Split(all, ""), stdout: "foo\x01\x03\n" + big, stderr: "err\n", code: 7},
		{name: "exit zero", reads: []string{frame(1, "ok") + frame(3, "\x00")}, stdout: "ok"},
		{name: "empty frame", reads: []string{frame(1, "") + frame(3, "\x00")}},
		{name: "no exit frame", reads: []string{frame(1, "partial")}, stdout: "partial", wantErr: "no exit frame received"},
		{name: "cut inside a frame", reads: []string{frame(1, "partial")[:7]}, stdout: "pa", wantErr: "ended inside a frame"},
		{name: "malformed exit", reads: []string{frame(3, "\x00\x00")}, wantErr: "malformed exit frame"},
		{name: "unknown stream", reads: []string{frame(9, "x")}, wantErr: "unknown exec stream 9"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var r chunkReader
			for _, s := range tt.reads {
				r = append(r, []byte(s))
			}

			var stdout, stderr bytes.Buffer

			code, err := demuxExecHTTP(&r, &stdout, &stderr)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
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
	r := chunkReader{[]byte(frame(1, "Continue? [y/N] ")), []byte(frame(3, "\x00"))}

	var stdout, shown bytes.Buffer

	body := readerFunc(func(p []byte) (int, error) {
		if len(r) == 1 && shown.Len() == 0 {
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
		framed(w, frame(1, "hello\n"), frame(2, "warn\n"), frame(3, "\x02"))
	})

	e := newEnv(t, newExec(), "--sprite", "dev", "--http-post", "--dir", "/app", "-e", "A=1", "-e", "B=2", "--", "cat", "-n")
	e.in.WriteString("piped input")

	err := runExec(e.ctx, testSession(api))
	assert.Equal(t, 2, exitCode(t, err))

	assert.Equal(t, []string{"POST /v1/sprites/dev/exec?cmd=cat&cmd=-n&dir=%2Fapp&env=A%3D1&env=B%3D2&frames=length&path=cat&stdin=true"}, api.requests)
	assert.Equal(t, []string{"piped input"}, api.bodies)
	assert.Equal(t, []string{"cat", "-n"}, query["cmd"])
	assert.Equal(t, "application/octet-stream", ctype)
	assert.True(t, strings.HasPrefix(userAgent, "flyctl/"), userAgent)
	assert.Equal(t, "hello\n", e.out.String())
	assert.Equal(t, "warn\n", e.errOut.String())
}

func TestExecHTTPPostWithoutStdin(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		framed(w, frame(1, "ok"), frame(3, "\x00"))
	})

	e := newEnv(t, newExec(), "--sprite", "dev", "--http-post", "--no-stdin", "true")
	require.NoError(t, runExec(e.ctx, testSession(api)))

	assert.Equal(t, []string{"POST /v1/sprites/dev/exec?cmd=true&frames=length&path=true"}, api.requests)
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

func TestExecHTTPPostAsUser(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		framed(w, frame(1, "uid=0(root)\n"), frame(3, "\x00"))
	})

	e := newEnv(t, newExec(), "--sprite", "dev", "--http-post", "--no-stdin", "--user", "root:root", "--", "id")
	require.NoError(t, runExec(e.ctx, testSession(api)))

	assert.Equal(t, []string{"POST /v1/sprites/dev/exec?cmd=id&frames=length&path=id&user=root%3Aroot"}, api.requests)
	assert.Equal(t, "uid=0(root)\n", e.out.String())
}

// The WebSocket exec can't pass a user, so --user without --http-post is
// refused rather than running the command as the default user.
func TestExecUserNeedsHTTPPost(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--user", "root"}, "--user needs --http-post"},
		{[]string{"--user", "root", "--tty"}, "--user needs --http-post"},
		{[]string{"--http-post", "--user", " "}, "invalid --user: must not be empty"},
	} {
		e := newEnv(t, newExec(), append(append([]string{"--sprite", "dev"}, tc.args...), "id")...)
		require.ErrorContains(t, runExec(e.ctx, &session{Org: "acme"}), tc.want, tc.args)
	}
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

// A server that predates frames=length ignores it and answers unframed. That
// output can't be split reliably, so none of it is shown.
func TestExecHTTPPostRefusesUnframedResponse(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("\x01hello\n\x03\x00"))
	})

	e := newEnv(t, newExec(), "--sprite", "dev", "--http-post", "--no-stdin", "echo", "hello")
	err := runExec(e.ctx, testSession(api))
	require.ErrorContains(t, err, "does not support length-framed output")
	require.ErrorContains(t, err, "may have run")
	assert.Empty(t, e.out.String())
}

// A Sprites 1 sprite can't frame, and the API refuses before the command
// runs.
func TestExecHTTPPostExplainsFramedExecUnsupported(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":"framed_exec_unsupported","message":"Use WebSocket exec for this Sprite."}}`))
	})

	e := newEnv(t, newExec(), "--sprite", "dev", "--http-post", "--no-stdin", "true")
	err := runExec(e.ctx, testSession(api))
	require.ErrorContains(t, err, "--http-post works only with Sprites 2 sprites")
}
