package imgsrc

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestRemoteImageReferenceValidation(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		otel.SetTracerProvider(previous)
		require.NoError(t, provider.Shutdown(context.Background()))
	})

	for _, tc := range []struct {
		ref   string
		valid bool
	}{
		{"--yes", false},
		{"--skip-start", false},
		{"UBUNTU", false},
		{"https://registry.example/app", false},
		{"busybox", true},
		{"busybox:RC1", true},
		{"localhost:5000/team/app:RC1", true},
		{"app@sha256:" + strings.Repeat("a", 64), true},
	} {
		t.Run(tc.ref, func(t *testing.T) {
			recorder.Reset()
			calls := 0
			resolver := remoteImageResolver{flyApi: &mock.Client{ResolveImageForAppFunc: func(_ context.Context, _, ref string) (*fly.Image, error) {
				calls++
				require.Equal(t, tc.ref, ref)
				return found()
			}}}
			streams, _, _, _ := iostreams.Test()
			img, _, err := resolver.Run(t.Context(), nil, streams, RefOptions{ImageRef: tc.ref}, newBuild(1, false))
			if tc.valid {
				require.NoError(t, err)
				require.NotNil(t, img)
				require.Equal(t, 1, calls)
				return
			}
			require.Zero(t, calls)
			require.ErrorContains(t, err, fmt.Sprintf("invalid image reference %q", tc.ref))
			require.Nil(t, img)
			spans := recorder.Ended()
			require.Len(t, spans, 1)
			require.Equal(t, "remote_image_resolver", spans[0].Name())
			require.Equal(t, codes.Error, spans[0].Status().Code)
		})
	}
}

func TestRemoteImagePin(t *testing.T) {
	const tag = "registry.example/app:v1"
	requested := "sha256:" + strings.Repeat("a", 64)
	cached := "sha256:" + strings.Repeat("b", 64)
	for _, tc := range []struct{ input, guest, pin string }{
		{tag, tag, ""}, // The release Machine selects the current manifest.
		{tag + "@" + requested, tag, tag + "@" + requested},
		{tag + "@" + requested, tag + "@" + requested, ""},
	} {
		t.Run(tc.input, func(t *testing.T) {
			resolver := remoteImageResolver{flyApi: &mock.Client{ResolveImageForAppFunc: func(_ context.Context, _, ref string) (*fly.Image, error) {
				require.Equal(t, tc.input, ref)
				return &fly.Image{ID: "id", Ref: tc.guest, Digest: cached, CompressedSize: "100"}, nil
			}}}
			streams, _, _, errBuf := iostreams.Test()
			img, _, err := resolver.Run(t.Context(), nil, streams, RefOptions{ImageRef: tc.input}, newBuild(1, false))
			require.NoError(t, err)
			require.Equal(t, tc.guest, img.Tag)
			require.Equal(t, cached, img.Digest)
			require.Equal(t, tc.pin, img.ImagePin())
			if strings.Contains(tc.input, "@") && requested != cached {
				require.Contains(t, errBuf.String(), "Warning:")
				require.Contains(t, errBuf.String(), requested)
				require.Contains(t, errBuf.String(), cached)
			} else {
				require.NotContains(t, errBuf.String(), "Warning:")
			}
		})
	}
}

func TestRemoteImageMatchingDigestDoesNotWarn(t *testing.T) {
	const tag = "registry.example/app:v1"
	digest := "sha256:" + strings.Repeat("a", 64)
	resolver := remoteImageResolver{flyApi: &mock.Client{ResolveImageForAppFunc: func(_ context.Context, _, ref string) (*fly.Image, error) {
		require.Equal(t, tag+"@"+digest, ref)
		return &fly.Image{ID: "id", Ref: tag, Digest: digest, CompressedSize: "100"}, nil
	}}}
	streams, _, _, errBuf := iostreams.Test()
	img, _, err := resolver.Run(t.Context(), nil, streams, RefOptions{ImageRef: tag + "@" + digest}, newBuild(1, false))
	require.NoError(t, err)
	require.Equal(t, tag+"@"+digest, img.ImagePin())
	require.NotContains(t, errBuf.String(), "Warning:")
}
