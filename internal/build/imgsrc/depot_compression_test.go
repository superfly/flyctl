package imgsrc

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	"github.com/moby/buildkit/client"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestImageExportEntry(t *testing.T) {
	opts := ImageOptions{Tag: "registry.example/image:tag", CompressionLevel: 7}

	for _, tc := range []struct {
		name        string
		compression string
		publish     bool
		wantPush    bool
	}{
		{name: "zstd push", compression: "zstd", publish: true, wantPush: true},
		{name: "uncompressed decode", compression: "uncompressed", publish: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			export := imageExportEntry(opts, tc.compression, tc.publish)

			require.Equal(t, "image", export.Type)
			require.Equal(t, opts.Tag, export.Attrs["name"])
			require.Equal(t, tc.compression, export.Attrs["compression"])
			require.Equal(t, "7", export.Attrs["compression-level"])
			require.Equal(t, "true", export.Attrs["force-compression"])
			if tc.wantPush {
				require.Equal(t, "true", export.Attrs["push"])
			} else {
				require.NotContains(t, export.Attrs, "push")
			}
		})
	}
}

func TestDepotBuildAttemptUsesCompressionFallback(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "depot.go", nil, 0)
	require.NoError(t, err)

	var calls []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "depotBuildAttempt" {
			continue
		}
		ast.Inspect(fn.Body, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			ident, ok := call.Fun.(*ast.Ident)
			if ok {
				calls = append(calls, ident.Name)
			}

			return true
		})
	}

	require.Contains(t, calls, "buildDepotImage")
	require.NotContains(t, calls, "buildImage")
}

func TestSolveImageWithCompressionFallback(t *testing.T) {
	missingZstd := fmt.Errorf("failed to solve: %w", status.Error(codes.Unknown, `failed to get compression blob "zstd": not found`))
	success := &client.SolveResponse{}

	for _, tc := range []struct {
		name              string
		compression       string
		firstErr          error
		decodeErr         error
		retryErr          error
		cancel            bool
		cancelAfterDecode bool
		noCache           bool
		noPublish         bool
		wantCalls         int
		wantRetry         bool
		wantErr           string
	}{
		{name: "missing zstd blob", compression: "zstd", firstErr: missingZstd, wantCalls: 3, wantRetry: true},
		{name: "decode failure", compression: "zstd", firstErr: missingZstd, decodeErr: status.Error(codes.Unavailable, "decode unavailable"), wantCalls: 2, wantRetry: true, wantErr: "decode unavailable"},
		{name: "retry failure", compression: "zstd", firstErr: missingZstd, retryErr: status.Error(codes.Unavailable, "registry unavailable"), wantCalls: 3, wantRetry: true, wantErr: "registry unavailable"},
		{name: "canceled after decode", compression: "zstd", firstErr: missingZstd, cancelAfterDecode: true, wantCalls: 2, wantRetry: true, wantErr: "context canceled"},
		{name: "not published", compression: "zstd", firstErr: missingZstd, noPublish: true, wantCalls: 3, wantRetry: true},
		{name: "wrong status", compression: "zstd", firstErr: status.Error(codes.Unavailable, `failed to get compression blob "zstd": not found`), wantCalls: 1, wantErr: "compression blob"},
		{name: "wrong message", compression: "zstd", firstErr: status.Error(codes.Unknown, `failed to get compression blob "zstd": unavailable`), wantCalls: 1, wantErr: "unavailable"},
		{name: "wrong compression", compression: "gzip", firstErr: missingZstd, wantCalls: 1, wantErr: "compression blob"},
		{name: "no cache", compression: "zstd", firstErr: missingZstd, noCache: true, wantCalls: 1, wantErr: "compression blob"},
		{name: "canceled", compression: "zstd", firstErr: missingZstd, cancel: true, wantCalls: 1, wantErr: "compression blob"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			type attempt struct {
				compression string
				publish     bool
			}
			var attempts []attempt
			solve := func(compression string, publish bool) (*client.SolveResponse, error) {
				attempts = append(attempts, attempt{compression: compression, publish: publish})
				if len(attempts) == 1 {
					if tc.cancel {
						cancel()
					}
					return nil, tc.firstErr
				}

				if len(attempts) == 2 && tc.decodeErr != nil {
					return nil, tc.decodeErr
				}
				if len(attempts) == 2 && tc.cancelAfterDecode {
					cancel()
				}
				if len(attempts) == 3 && tc.retryErr != nil {
					return nil, tc.retryErr
				}

				return success, nil
			}

			publish := !tc.noPublish
			res, retried, err := solveImageWithCompressionFallback(ctx, ImageOptions{Compression: tc.compression, NoCache: tc.noCache, Publish: publish}, solve)
			require.Len(t, attempts, tc.wantCalls)
			require.Equal(t, tc.wantRetry, retried)
			if tc.wantErr == "" {
				require.NoError(t, err)
				require.Same(t, success, res)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
				require.Nil(t, res)
			}
			require.Equal(t, attempt{compression: tc.compression, publish: publish}, attempts[0])
			if tc.wantRetry {
				require.Equal(t, attempt{compression: "uncompressed", publish: false}, attempts[1])
				if tc.decodeErr == nil && !tc.cancelAfterDecode {
					require.Equal(t, attempt{compression: tc.compression, publish: publish}, attempts[2])
				}
			}
		})
	}
}
