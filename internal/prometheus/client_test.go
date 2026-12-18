package prometheus

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/tokens"
)

func newTestClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	base, err := url.Parse(srv.URL)
	require.NoError(t, err)

	return New(srv.Client(), base, "my-org", tokens.Parse("fm2_macaroon,fo1_oauth"))
}

func TestQuery(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/prometheus/my-org/api/v1/query", r.URL.Path)
		require.Equal(t, http.MethodPost, r.Method)
		// Macaroons only, with the scheme the endpoint reads them with.
		require.Equal(t, "FlyV1 fm2_macaroon", r.Header.Get("Authorization"))
		require.NoError(t, r.ParseForm())
		require.Equal(t, `up{app="a"}`, r.PostForm.Get("query"))
		require.Equal(t, "1700000000.5", r.PostForm.Get("time"))
		w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[
			{"metric":{"instance":"m1"},"value":[1700000000.5,"1"]},
			{"metric":{"instance":"m2"},"value":[1700000000.5,"NaN"]}]}}`))
	})

	res, body, err := c.Query(context.Background(), `up{app="a"}`, time.UnixMilli(1700000000500))
	require.NoError(t, err)
	require.Contains(t, string(body), `"resultType":"vector"`)

	r, err := res.Decode()
	require.NoError(t, err)
	require.Equal(t, "vector", r.ResultType)
	require.Len(t, r.Series, 2)
	require.Equal(t, "m1", r.Series[0].Labels["instance"])
	require.Equal(t, 1.0, r.Series[0].Points[0].Value)
	require.Equal(t, time.UnixMilli(1700000000500).UTC(), r.Series[0].Points[0].Time)
	require.True(t, math.IsNaN(r.Series[1].Points[0].Value))
}

func TestQueryWithoutTimeLetsTheServerPick(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		require.False(t, r.PostForm.Has("time"))
		w.Write([]byte(`{"status":"success","data":{"resultType":"scalar","result":[1700000000,"42"]}}`))
	})

	res, _, err := c.Query(context.Background(), "42", time.Time{})
	require.NoError(t, err)
	r, err := res.Decode()
	require.NoError(t, err)
	require.Equal(t, 42.0, r.Scalar.Value)
}

func TestQueryRange(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/prometheus/my-org/api/v1/query_range", r.URL.Path)
		require.NoError(t, r.ParseForm())
		require.Equal(t, "1700000000", r.PostForm.Get("start"))
		require.Equal(t, "1700003600", r.PostForm.Get("end"))
		require.Equal(t, "30", r.PostForm.Get("step"))
		w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[
			{"metric":{"status":"200"},"values":[[1700000000,"1"],[1700000030,"2.5"]]}]}}`))
	})

	res, _, err := c.QueryRange(context.Background(), "q", time.Unix(1700000000, 0), time.Unix(1700003600, 0), 30*time.Second)
	require.NoError(t, err)
	r, err := res.Decode()
	require.NoError(t, err)
	require.Equal(t, "matrix", r.ResultType)
	require.Len(t, r.Series[0].Points, 2)
	require.Equal(t, 2.5, r.Series[0].Points[1].Value)
}

func TestErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{
			name:   "bad query",
			status: 400,
			body:   `{"status":"error","errorType":"400","error":"unparsed data: \"(\""}`,
			want:   `Prometheus rejected the query: unparsed data: "("`,
		},
		{
			name:   "OAuth token",
			status: 401,
			body:   "something went wrong resolving organization",
			want:   "your token can't read metrics for organization my-org (HTTP 401: something went wrong resolving organization)",
		},
		{
			name:   "unknown org",
			status: 404,
			body:   "organization not found",
			want:   "Prometheus has no organization my-org, or your token can't see it",
		},
		{
			name:   "overloaded",
			status: 503,
			body:   `{"status":"error","errorType":"503","error":"cannot execute query in time"}`,
			want:   "a shorter range, a larger step or fewer series",
		},
		{
			name:   "success status with an error body",
			status: 200,
			body:   `{"status":"error","error":"boom"}`,
			want:   "answered HTTP 200: boom",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				w.Write([]byte(tc.body))
			})

			_, body, err := c.Query(context.Background(), "up", time.Time{})
			require.ErrorContains(t, err, tc.want)
			require.Equal(t, tc.body, string(body))
			var apiErr *APIError
			require.True(t, errors.As(err, &apiErr))
			require.Equal(t, tc.status, apiErr.StatusCode)
		})
	}
}

func TestTimeout(t *testing.T) {
	release := make(chan struct{})
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	defer close(release)
	c.timeout = 50 * time.Millisecond

	_, _, err := c.Query(context.Background(), "up", time.Time{})
	var timeout *TimeoutError
	require.ErrorAs(t, err, &timeout)
	require.ErrorContains(t, err, "didn't answer within 50ms")
}

func TestCallerDeadlineIsNotATimeoutError(t *testing.T) {
	release := make(chan struct{})
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	defer close(release)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, _, err := c.Query(ctx, "up", time.Time{})
	var timeout *TimeoutError
	require.False(t, errors.As(err, &timeout), "got %v", err)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}
