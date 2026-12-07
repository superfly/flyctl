package sprites

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/iostreams"
)

// Stream IDs that frame the body of a POST /exec response.
const (
	execHTTPStdout = 0x01
	execHTTPExit   = 0x03
)

// runExecHTTP runs a command with POST /exec instead of the exec WebSocket,
// as the sprite CLI's --http-post does: the command and its options go in
// the query, stdin is the request body, and the response body carries the
// output and exit status. It returns an ExitCodeError for a non-zero status.
func runExecHTTP(ctx context.Context, s *session, name string, opts remoteOptions) error {
	io := iostreams.FromContext(ctx)

	q := url.Values{}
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

// demuxExecHTTP writes the POST /exec body's stdout and stderr frames and
// returns its exit code. Frames are <stream id><payload> with no length
// prefix, so frames merged within one Read can't be split; only the exit
// frame, always the body's last 2 bytes, is found reliably. This is the
// sprite CLI's decoder, kept byte for byte compatible with it.
func demuxExecHTTP(body io.Reader, stdout, stderr io.Writer) (int, error) {
	buf := make([]byte, 32*1024)
	exitCode := -1
	out := stderr

	var held []byte // a tail that may yet be <<3, code>>

	flush := func() {
		if len(held) > 0 {
			_, _ = out.Write(held)
			held = held[:0]
		}
	}

	frameStart := true

	for {
		n, rerr := body.Read(buf)
		data := buf[:n]

		if n > 0 && frameStart {
			flush()

			id := data[0]
			data = data[1:]

			switch id {
			case execHTTPStdout:
				out = stdout
			case execHTTPExit:
				exitCode = 255
				if len(data) > 0 {
					exitCode = int(data[0])
				}
				data = nil
			default:
				out = stderr
			}
		}

		if n > 0 {
			// A full Read most likely cut a frame; one that exactly fills
			// buf can't be told apart without a length prefix.
			frameStart = n < len(buf)
		}

		held = append(held, data...)

		k := len(held)
		switch {
		case k >= 2 && held[k-2] == execHTTPExit:
			k -= 2
		case k >= 1 && held[k-1] == execHTTPExit:
			k--
		}

		if k > 0 {
			_, _ = out.Write(held[:k])
			held = append(held[:0], held[k:]...)
		}

		if rerr == nil {
			continue
		}

		if rerr == io.EOF && len(held) == 2 && held[0] == execHTTPExit {
			return int(held[1]), nil
		}

		flush()

		if !errors.Is(rerr, io.EOF) {
			return 1, rerr
		}

		if exitCode < 0 {
			return 1, errors.New("no exit frame received")
		}

		return exitCode, nil
	}
}
