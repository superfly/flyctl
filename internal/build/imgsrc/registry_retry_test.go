package imgsrc

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/docker/docker/pkg/jsonmessage"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/empty"
)

func TestRegistryBlobBadGateway(t *testing.T) {
	tag := "registry.fly.io/demo:deployment-01M8SCPC83KX7AFGGTSV69RDH7"
	head := "unexpected status from HEAD request to https://registry.fly.io/v2/demo/blobs/sha256:6539b3bd89ea693e3fcbfef90ab4911c7fb3bdf64b04262488c7af42ed938bde"
	put := "failed commit: unexpected status from PUT request to https://registry.fly.io/v2/demo/blobs/uploads/session?digest=sha256%3Aabc"
	for _, tc := range []struct {
		message, tag string
		want         bool
	}{
		{head + ": 502", tag, true}, {put + ": 502 Bad Gateway", tag, true},
		{head + ": 403 Forbidden", tag, false}, {put + ": 502 Bad Gateway", "registry.fly.io/demo:latest", true},
		{head + ": 502", "registry.fly.io/other:deployment-01M8SCPC83KX7AFGGTSV69RDH7", false},
		{"unexpected status from PUT request to https://registry.fly.io/v2/demo/manifests/latest: 502", tag, false},
	} {
		if got := registryBlobRequest(&jsonmessage.JSONError{Message: tc.message}, tc.tag); got != tc.want {
			t.Errorf("%s with %s: got %t, want %t", tc.message, tc.tag, got, tc.want)
		}
	}
}

func TestPromotionDeletesOnlyStagingTagAfterSuccess(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   []string
	}{
		{"promoted", http.StatusCreated, []string{"PUT /v2/demo/manifests/custom", "DELETE /v2/demo/manifests/deployment-test"}},
		{"rejected", http.StatusForbidden, []string{"PUT /v2/demo/manifests/custom"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/v2/" {
					return
				}
				requests = append(requests, r.Method+" "+r.URL.Path)
				if r.Method == http.MethodPut {
					w.WriteHeader(tc.status)
					return
				}
				w.WriteHeader(http.StatusAccepted)
			}))
			defer server.Close()
			custom, err := name.NewTag(strings.TrimPrefix(server.URL, "http://")+"/demo:custom", name.Insecure)
			if err != nil {
				t.Fatal(err)
			}
			err = promoteManifest(t.Context(), io.Discard, custom, custom.Context().Tag("deployment-test"), empty.Image)
			if (err != nil) != (tc.status == http.StatusForbidden) {
				t.Fatalf("promotion returned %v", err)
			}
			if !slices.Equal(requests, tc.want) {
				t.Fatalf("registry requests = %v, want %v", requests, tc.want)
			}
		})
	}
}
