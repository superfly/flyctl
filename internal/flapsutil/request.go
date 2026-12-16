package flapsutil

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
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
	res, err := doRequest(ctx, client, method, path, nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()

	body, err := io.ReadAll(res.Body)
	if err != nil {
		return fmt.Errorf("failed to read response body: %w", err)
	}

	if res.StatusCode < 200 || res.StatusCode > 299 {
		return &flaps.FlapsError{
			OriginalError:      apiError(res.StatusCode, body),
			ResponseStatusCode: res.StatusCode,
			ResponseBody:       body,
			FlyRequestId:       res.Header.Get("fly-request-id"),
		}
	}

	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("failed decoding response: %w", err)
	}

	return nil
}

func doRequest(ctx context.Context, client FlapsClient, method, path string, in any) (*http.Response, error) {
	req, err := client.NewRequest(ctx, method, path, in, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", buildinfo.UserAgent())

	signals := clientsignals.DetectOnce()
	transport := signals.WrapTransport(tracing.NewTransport(requestauth.Transport(nil)))
	httpClient, err := fly.NewHTTPClient(logger.MaybeFromContext(ctx), otelhttp.NewTransport(transport))
	if err != nil {
		return nil, fmt.Errorf("can't set up HTTP client: %w", err)
	}

	return httpClient.Do(req)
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
