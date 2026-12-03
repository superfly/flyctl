package imgsrc

import (
	"context"
	"fmt"
	"testing"

	"github.com/moby/buildkit/client"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestSolveImageWithCompressionFallback(t *testing.T) {
	missingZstd := fmt.Errorf("failed to solve: %w", status.Error(codes.Unknown, `failed to get compression blob "zstd": not found`))
	success := &client.SolveResponse{}

	for _, tc := range []struct {
		name        string
		compression string
		firstErr    error
		secondErr   error
		cancel      bool
		noCache     bool
		wantCalls   int
		wantRetry   bool
		wantErr     string
	}{
		{name: "missing zstd blob", compression: "zstd", firstErr: missingZstd, wantCalls: 2, wantRetry: true},
		{name: "fallback failure", compression: "zstd", firstErr: missingZstd, secondErr: status.Error(codes.Unavailable, "registry unavailable"), wantCalls: 2, wantRetry: true, wantErr: "registry unavailable"},
		{name: "wrong status", compression: "zstd", firstErr: status.Error(codes.Unavailable, `failed to get compression blob "zstd": not found`), wantCalls: 1, wantErr: "compression blob"},
		{name: "wrong message", compression: "zstd", firstErr: status.Error(codes.Unknown, `failed to get compression blob "zstd": unavailable`), wantCalls: 1, wantErr: "unavailable"},
		{name: "wrong compression", compression: "gzip", firstErr: missingZstd, wantCalls: 1, wantErr: "compression blob"},
		{name: "no cache", compression: "zstd", firstErr: missingZstd, noCache: true, wantCalls: 1, wantErr: "compression blob"},
		{name: "canceled", compression: "zstd", firstErr: missingZstd, cancel: true, wantCalls: 1, wantErr: "compression blob"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var attempts []string
			solve := func(compression string) (*client.SolveResponse, error) {
				attempts = append(attempts, compression)
				if len(attempts) == 1 {
					if tc.cancel {
						cancel()
					}
					return nil, tc.firstErr
				}

				if tc.secondErr != nil {
					return nil, tc.secondErr
				}

				return success, nil
			}

			res, retried, err := solveImageWithCompressionFallback(ctx, ImageOptions{Compression: tc.compression, NoCache: tc.noCache}, solve)
			require.Len(t, attempts, tc.wantCalls)
			require.Equal(t, tc.wantRetry, retried)
			if tc.wantErr == "" {
				require.NoError(t, err)
				require.Same(t, success, res)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
				require.Nil(t, res)
			}
			require.Equal(t, tc.compression, attempts[0])
			if tc.wantRetry {
				require.Equal(t, "uncompressed", attempts[1])
			}
		})
	}
}
