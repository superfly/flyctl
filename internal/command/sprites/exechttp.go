package sprites

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	sprites "github.com/superfly/sprites-go"

	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/iostreams"
)

// Stream IDs that frame the body of a POST /exec response.
const (
	execHTTPStdout = 0x01
	execHTTPStderr = 0x02
	execHTTPExit   = 0x03
)

// execFramesHeader is set to "length" by a server that honored frames=length.
// One that predates it ignores the parameter and frames output without
// lengths, which can't be split reliably.
const execFramesHeader = "Sprites-Exec-Frames"

// runExecHTTP runs a command with POST /exec instead of the exec WebSocket,
// as the sprite CLI's --http-post does: the command and its options go in
// the query, stdin is the request body, and the response body carries the
// output and exit status, length-framed. It returns an ExitCodeError for a
// non-zero status, and an error without output when the server can't frame.
func runExecHTTP(ctx context.Context, s *session, name string, opts remoteOptions) error {
	io := iostreams.FromContext(ctx)

	q := url.Values{"frames": {"length"}}
	for i, arg := range opts.args {
		q.Add("cmd", arg)
		if i == 0 {
			q.Set("path", arg)
		}
	}
	for _, pair := range opts.env {
		q.Add("env", pair)
	}
	if opts.dir != "" {
		q.Set("dir", opts.dir)
	}
	if opts.user != "" {
		q.Set("user", opts.user)
	}
	if opts.stdin != nil {
		q.Set("stdin", "true")
	}

	endpoint := s.APIURL + "/v1/sprites/" + url.PathEscape(name) + "/exec?" + q.Encode()
	client := sessionHTTPClient(ctx)

	var resp *http.Response

	// Only a request that provably never reached the sprite is retried: the
	// connection could not be made, so no response came back. A 502 or 503
	// is not retried, unlike on the WebSocket path, because POST /exec sends
	// no response until the command first writes or exits, so a proxy error
	// can arrive after it started. Nothing is retried with stdin, which the
	// first attempt may have consumed.
	for attempt, delay := 1, startRetryDelay; ; attempt, delay = attempt+1, min(delay*2, startRetryMaxDelay) {
		var err error

		resp, err = postExec(ctx, client, s.Token, endpoint, opts.stdin)
		if err == nil {
			break
		}

		if ctx.Err() != nil {
			return &flyerr.ExitCodeError{Code: interruptedExitCode}
		}

		// Refused before the command ran.
		var apiErr *sprites.APIError
		if errors.As(err, &apiErr) && apiErr.ErrorCode == "framed_exec_unsupported" {
			return errors.New("--http-post works only with Sprites 2 sprites; run the command without it")
		}

		// withSession reruns a command whose saved token was rejected, but
		// stdin may already have gone out with the rejected request, and a
		// rerun would get what is left of it. Forget the token instead.
		if opts.stdin != nil && s.cached && isUnauthorized(err) {
			if err := forgetToken(ctx, s); err != nil {
				return err
			}

			return errors.New("the saved Sprites token was rejected and has been forgotten; run the command again, since stdin may already have been sent")
		}

		var urlErr *url.Error
		if opts.stdin != nil || attempt >= startAttempts() || !errors.As(err, &urlErr) || !isTransient(err) {
			return err
		}

		fmt.Fprintf(io.ErrOut, "Connection failed (%v), retrying in %s...\n", err, delay)

		select {
		case <-ctx.Done():
			return &flyerr.ExitCodeError{Code: interruptedExitCode}
		case <-time.After(delay):
		}
	}
	defer resp.Body.Close()

	// The old unframed output misroutes anything but small output, so it is
	// discarded rather than decoded.
	if resp.Header.Get(execFramesHeader) != "length" {
		return errors.New("the Sprites API does not support length-framed output for --http-post yet, so the output was discarded; the command may have run anyway. Run it without --http-post")
	}

	code, err := demuxExecHTTP(resp.Body, io.Out, io.ErrOut)
	switch {
	case err != nil && ctx.Err() != nil:
		return &flyerr.ExitCodeError{Code: interruptedExitCode}
	case err != nil:
		return err
	case code != 0:
		return &flyerr.ExitCodeError{Code: code}
	}

	return nil
}

// postExec sends one POST /exec request and returns the response when the
// command was accepted. Any other status becomes an error that keeps the
// API's details, so rate limits are explained and a rejected token renewed.
func postExec(ctx context.Context, client *http.Client, token, endpoint string, stdin io.Reader) (*http.Response, error) {
	// The client closes a request's body; this keeps it from closing the
	// process's stdin.
	var body io.Reader = http.NoBody
	if stdin != nil {
		body = io.NopCloser(stdin)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/octet-stream")

	resp, err := client.Do(req)
	if err != nil {
		// The query holds the command and its environment, which may be
		// secret, so the URL in the error stops before it.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			urlErr.URL, _, _ = strings.Cut(urlErr.URL, "?")
		}

		return nil, err
	}

	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()

		return nil, fmt.Errorf("http exec failed: status %d: %w", resp.StatusCode, apiError(resp))
	}

	return resp, nil
}

// demuxExecHTTP writes the stdout and stderr frames of a length-framed
// POST /exec body (frames=length) and returns its exit code. Each frame is
// <stream id><4-byte big-endian length><payload>, and the exit frame's
// payload is one byte of status.
func demuxExecHTTP(body io.Reader, stdout, stderr io.Writer) (int, error) {
	var hdr [5]byte

	for {
		if _, err := io.ReadFull(body, hdr[:]); err != nil {
			return 1, frameReadError(err, "no exit frame received")
		}

		id, n := hdr[0], int64(binary.BigEndian.Uint32(hdr[1:]))

		var out io.Writer
		switch id {
		case execHTTPStdout:
			out = stdout
		case execHTTPStderr:
			out = stderr
		case execHTTPExit:
			if n != 1 {
				return 1, fmt.Errorf("malformed exit frame (length %d)", n)
			}

			var code [1]byte
			if _, err := io.ReadFull(body, code[:]); err != nil {
				return 1, frameReadError(err, "exec response ended inside the exit frame")
			}

			return int(code[0]), nil
		default:
			return 1, fmt.Errorf("unknown exec stream %d", id)
		}

		if _, err := io.CopyN(out, body, n); err != nil {
			return 1, frameReadError(err, "exec response ended inside a frame")
		}
	}
}

// frameReadError turns an early end of the POST /exec body into msg and
// passes any other read error through.
func frameReadError(err error, msg string) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return errors.New(msg)
	}

	return err
}
