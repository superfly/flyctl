package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/graphql"

	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/jsoncontract"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/iostreams"
)

func TestClassify(t *testing.T) {
	flapsErr := func(status int) error {
		return &flaps.FlapsError{OriginalError: errors.New("boom"), ResponseStatusCode: status}
	}

	cases := []struct {
		name string
		err  error
		want flyerr.Code
	}{
		{"explicit code wins", flyerr.WithCode(flapsErr(500), flyerr.CodeConflict), flyerr.CodeConflict},
		{"usage", usageError{errors.New("unknown flag: --nope")}, flyerr.CodeUsage},
		{"non interactive sentinel", prompt.ErrNonInteractive, flyerr.CodeNeedsInput},
		{"non interactive named", fmt.Errorf("wrap: %w", prompt.NonInteractiveError("app name must be specified")), flyerr.CodeNeedsInput},
		{"no token", fly.ErrNoAuthToken, flyerr.CodeUnauthenticated},
		{"not found sentinel", fly.ErrNotFound, flyerr.CodeNotFound},
		{"deadline", fmt.Errorf("deploy: %w", context.DeadlineExceeded), flyerr.CodeTimeout},
		{"canceled", context.Canceled, flyerr.CodeCanceled},
		{"abort", flyerr.ErrAbort, flyerr.CodeCanceled},
		{"graphql unchanged", &graphql.GraphQLError{Message: "x", Extensions: graphql.GraphQLErrorExtensions{Code: "UNCHANGED"}}, flyerr.CodeUnchanged},
		{"graphql unauthorized", &graphql.GraphQLError{Message: "x", Extensions: graphql.GraphQLErrorExtensions{Code: "UNAUTHORIZED"}}, flyerr.CodeUnauthenticated},
		{"api 401", &fly.ApiError{Message: "401", Status: 401}, flyerr.CodeUnauthenticated},
		{"flaps 403", flapsErr(http.StatusForbidden), flyerr.CodeForbidden},
		{"flaps 404", fmt.Errorf("get machine: %w", flapsErr(http.StatusNotFound)), flyerr.CodeNotFound},
		{"flaps 409", flapsErr(http.StatusConflict), flyerr.CodeConflict},
		{"flaps 429", flapsErr(http.StatusTooManyRequests), flyerr.CodeRateLimited},
		{"flaps 503", flapsErr(http.StatusServiceUnavailable), flyerr.CodeServerError},
		{"plain", errors.New("something broke"), flyerr.CodeError},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, newErrorEnvelope(tc.err).Error.Code)
		})
	}
}

func TestErrorEnvelopeFields(t *testing.T) {
	err := flyerr.GenericErr{
		Err:      "\x1b[31mapp not found\x1b[0m",
		Descript: "The app may have been deleted.",
		Suggest:  "Run `fly apps list` to see your apps.",
	}
	err2 := fmt.Errorf("status: %w", flyerr.WithCode(err, flyerr.CodeNotFound))

	var buf bytes.Buffer
	writeErrorEnvelope(&buf, err2)

	out := buf.String()
	assert.Equal(t, 1, strings.Count(out, "\n"), "envelope is a single line")
	require.NoError(t, jsoncontract.Check(buf.Bytes()))

	var got map[string]map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &got))

	assert.Equal(t, map[string]any{
		"code":        "not_found",
		"message":     "status: app not found",
		"description": "The app may have been deleted.",
		"suggestion":  "Run `fly apps list` to see your apps.",
		"retryable":   false,
	}, got["error"])
}

func TestErrorEnvelopeRetryableAndStatus(t *testing.T) {
	env := newErrorEnvelope(&flaps.FlapsError{
		OriginalError:      errors.New("upstream unavailable"),
		ResponseStatusCode: http.StatusBadGateway,
		FlyRequestId:       "req-123",
	})

	assert.Equal(t, flyerr.CodeServerError, env.Error.Code)
	assert.True(t, env.Error.Retryable)
	assert.Equal(t, http.StatusBadGateway, env.Error.HTTPStatus)
}

func TestJSONErrorsWanted(t *testing.T) {
	newCmd := func(withSharedFlag bool, args ...string) *cobra.Command {
		cmd := &cobra.Command{Use: "x", RunE: func(*cobra.Command, []string) error { return nil }}
		if withSharedFlag {
			flag.Add(cmd, flag.JSONOutput())
		} else {
			// Like `fly launch --json`, which picks a config file format.
			flag.Add(cmd, flag.Bool{Name: "json", Description: "Generate configuration in JSON format"})
		}
		require.NoError(t, cmd.ParseFlags(args))
		return cmd
	}

	t.Setenv("FLY_JSON", "")

	assert.True(t, jsonErrorsWanted(newCmd(true, "--json"), nil, nil))
	assert.True(t, jsonErrorsWanted(newCmd(true, "-j"), nil, nil))
	assert.False(t, jsonErrorsWanted(newCmd(true), nil, nil))
	assert.False(t, jsonErrorsWanted(newCmd(false, "--json"), nil, nil), "format-selecting --json isn't JSON output")

	unparsed := &cobra.Command{Use: "x"}
	assert.True(t, jsonErrorsWanted(unparsed, []string{"nosuch", "--json"}, nil))
	assert.True(t, jsonErrorsWanted(nil, []string{"-j"}, nil))
	assert.False(t, jsonErrorsWanted(unparsed, []string{"ssh", "--", "--json"}, nil), "args after -- belong to the subprocess")

	// `--bogus -j` fails parsing before -j is read.
	parsedJ := newCmd(true)
	assert.True(t, jsonErrorsWanted(parsedJ, []string{"--bogus", "-j"}, usageError{errors.New("unknown flag: --bogus")}))

	t.Setenv("FLY_JSON", "1")
	assert.True(t, jsonErrorsWanted(newCmd(true), nil, nil))
}

func TestRunUnknownCommandJSON(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("FLY_JSON", "")

	ios, _, stdout, stderr := iostreams.Test()
	code := Run(context.Background(), ios, "definitely-not-a-command", "--json")

	assert.Equal(t, 1, code)
	assert.Empty(t, stdout.String(), "stdout stays data-only in JSON mode")

	var got errorEnvelope
	require.NoError(t, json.Unmarshal(stderr.Bytes(), &got), "stderr: %s", stderr.String())
	assert.Equal(t, flyerr.CodeUsage, got.Error.Code)
}

func TestRunUnknownFlagJSON(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("FLY_JSON", "1")

	ios, _, _, stderr := iostreams.Test()
	code := Run(context.Background(), ios, "version", "--no-such-flag")

	assert.Equal(t, 1, code)

	var got errorEnvelope
	require.NoError(t, json.Unmarshal(stderr.Bytes(), &got), "stderr: %s", stderr.String())
	assert.Equal(t, flyerr.CodeUsage, got.Error.Code)
	assert.Contains(t, got.Error.Message, "no-such-flag")
}

func TestRunBadFlagBeforeJSONFlag(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("FLY_JSON", "")

	ios, _, stdout, stderr := iostreams.Test()
	code := Run(context.Background(), ios, "version", "--no-such-flag", "--json")

	assert.Equal(t, 1, code)
	assert.Empty(t, stdout.String(), "no usage block on stdout in JSON mode")

	var got errorEnvelope
	require.NoError(t, json.Unmarshal(stderr.Bytes(), &got), "stderr: %s", stderr.String())
	assert.Equal(t, flyerr.CodeUsage, got.Error.Code)
}

func TestRunHumanErrorsUnchanged(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("FLY_JSON", "")

	ios, _, _, stderr := iostreams.Test()
	code := Run(context.Background(), ios, "version", "--no-such-flag")

	assert.Equal(t, 1, code)
	assert.True(t, strings.HasPrefix(stderr.String(), "Error: "), "stderr: %s", stderr.String())
}
