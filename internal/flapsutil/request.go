package flapsutil

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	clientsignals "github.com/superfly/client-signals/go"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/buildinfo"
	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/internal/requestauth"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/internal/uiex/mpg"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

// sendRequest calls a Machines API route that fly-go has no method for. The
// client builds the request, so the base URL and the credentials are the ones
// its own methods use, and failures are *flaps.FlapsError like theirs. path
// is the escaped path after /v1, with any query string. A 2xx body is decoded
// into out unless out is nil.
func sendRequest(ctx context.Context, client FlapsClient, method, path string, out any) error {
	_, err := sendRequestWithBody(ctx, client, method, path, nil, out)
	return err
}

// errResponseNotDecoded reports that a request got a 2xx answer, so it went
// through, but its body couldn't be decoded.
var errResponseNotDecoded = errors.New("failed decoding response")

// sendRequestWithBody is sendRequest with in as the request's JSON body, unless
// in is nil. It returns the HTTP status even if the body is unreadable,
// or zero if no response arrived.
func sendRequestWithBody(ctx context.Context, client FlapsClient, method, path string, in, out any) (int, error) {
	req, err := client.NewRequest(ctx, method, path, in, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", buildinfo.UserAgent())

	signals := clientsignals.DetectOnce()
	transport := signals.WrapTransport(tracing.NewTransport(requestauth.Transport(nil)))
	httpClient, err := fly.NewHTTPClient(logger.MaybeFromContext(ctx), otelhttp.NewTransport(transport))
	if err != nil {
		return 0, fmt.Errorf("can't set up HTTP client: %w", err)
	}

	res, err := httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()

	body, err := io.ReadAll(res.Body)
	if err != nil {
		return res.StatusCode, fmt.Errorf("failed to read response body: %w", err)
	}

	if res.StatusCode < 200 || res.StatusCode > 299 {
		return res.StatusCode, &flaps.FlapsError{
			OriginalError:      apiError(res.StatusCode, body),
			ResponseStatusCode: res.StatusCode,
			ResponseBody:       body,
			FlyRequestId:       res.Header.Get("fly-request-id"),
		}
	}

	if out == nil {
		return res.StatusCode, nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return res.StatusCode, fmt.Errorf("%w: %w", errResponseNotDecoded, err)
	}

	return res.StatusCode, nil
}

// apiError is the API's own error message when the body has one, and
// otherwise the status with a short, redacted snippet of the body.
func apiError(status int, body []byte) error {
	var payload struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &payload) == nil && strings.TrimSpace(payload.Error) != "" {
		return errors.New(payload.Error)
	}

	return fmt.Errorf("the API returned status %d: %s", status, mpg.ResponseSnippet(status, body))
}
