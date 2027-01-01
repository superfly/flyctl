package imgsrc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/containerd/containerd/api/services/content/v1"
	depotmachine "github.com/depot/depot-go/machine"
	control "github.com/moby/buildkit/api/services/control"
	types "github.com/moby/buildkit/api/types"
	"github.com/moby/buildkit/client"
	"github.com/moby/buildkit/worker/label"
	"github.com/opencontainers/go-digest"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/flyctl"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/uiex"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type namedDepotWorker struct {
	control.UnimplementedControlServer
}

func (*namedDepotWorker) ListWorkers(context.Context, *control.ListWorkersRequest) (*control.ListWorkersResponse, error) {
	return &control.ListWorkersResponse{Record: []*types.WorkerRecord{{Labels: map[string]string{label.Hostname: "test-builder"}}}}, nil
}

type manifestContent struct {
	content.UnimplementedContentServer
	err error
}

func (m *manifestContent) Read(_ *content.ReadContentRequest, stream content.Content_ReadServer) error {
	if m.err != nil {
		return m.err
	}

	return stream.Send(&content.ReadContentResponse{Data: []byte(`{"config":{"size":41}}`)})
}

func TestDeploymentImageAfterWorkerDisconnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	control.RegisterControlServer(server, &namedDepotWorker{})
	content.RegisterContentServer(server, &manifestContent{})
	go server.Serve(listener)
	t.Cleanup(server.Stop)

	meta := &uiex.BuilderMeta{}
	machine := &depotmachine.Machine{Addr: "tcp://" + listener.Addr().String()}
	c, readyHostname, err := new(depotWorker).connectDepotSDK(ctx, machine.Client, meta)
	require.NoError(t, err)
	defer c.Close()
	require.Empty(t, meta.RemoteMachineId)

	digest := "sha256:" + strings.Repeat("a", 64)
	plainDescriptor, err := json.Marshal(Descriptor{Digest: digest, Size: 35})
	require.NoError(t, err)
	plain := &client.SolveResponse{ExporterResponse: map[string]string{
		"containerimage.digest":     digest,
		"containerimage.descriptor": base64.StdEncoding.EncodeToString(plainDescriptor),
	}}

	plainImage, err := newDeploymentImage(ctx, c, plain, "plain-tag", "", false)
	require.NoError(t, err)
	require.EqualValues(t, 76, plainImage.Size)

	hostname, err := workerHostname(ctx, c)
	require.NoError(t, err)
	require.Equal(t, "test-builder", hostname)

	descriptor := Descriptor{Digest: digest, Size: 35, Annotations: Annotations{RawManifest: "{}"}}
	raw, err := json.Marshal(descriptor)
	require.NoError(t, err)
	receipt := &client.SolveResponse{ExporterResponse: map[string]string{
		"containerimage.digest":     digest,
		"containerimage.descriptor": base64.StdEncoding.EncodeToString(raw),
	}}

	server.Stop()

	image, err := newDeploymentImage(ctx, c, receipt, "registry.example/app:deploy", readyHostname, false)
	require.NoError(t, err)
	require.Equal(t, digest, image.ID)
	require.Equal(t, "registry.example/app:deploy", image.Tag)
	require.Equal(t, image.Tag, image.String())
	require.Equal(t, image.Tag+"@"+digest, image.ImagePin())
	require.Equal(t, "test-builder", image.BuilderID)
}

func TestPublishedBuildKitManifestMissingFromWorker(t *testing.T) {
	const manifest = `{"schemaVersion":2,"config":{"size":41},"layers":[{"size":23}]}`
	manifestDigest := digest.FromString(manifest).String()
	encoded, err := json.Marshal(Descriptor{Digest: manifestDigest, Size: int64(len(manifest))})
	require.NoError(t, err)
	res := &client.SolveResponse{ExporterResponse: map[string]string{
		"containerimage.digest":     manifestDigest,
		"containerimage.descriptor": base64.StdEncoding.EncodeToString(encoded),
	}}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	worker := grpc.NewServer()
	content.RegisterContentServer(worker, &manifestContent{err: status.Error(codes.NotFound, "manifest missing from worker")})
	go worker.Serve(listener)
	t.Cleanup(worker.Stop)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx = config.NewContext(ctx, &config.Config{Tokens: &tokens.Tokens{}})
	c, err := client.New(ctx, "tcp://"+listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close()) })

	var reads atomic.Int32
	var nextResponse atomic.Int32
	nextResponse.Store(http.StatusNotFound)
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/" {
			return
		}
		reads.Add(1)
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/v2/demo/manifests/"+manifestDigest, r.URL.Path)
		if code := nextResponse.Swap(http.StatusOK); code != http.StatusOK {
			w.WriteHeader(int(code))
			return
		}
		w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
		w.Write([]byte(manifest))
	}))
	t.Cleanup(registry.Close)
	registryHost := strings.TrimPrefix(registry.URL, "http://")
	previousRegistry := viper.GetString(flyctl.ConfigRegistryHost)
	viper.Set(flyctl.ConfigRegistryHost, registryHost)
	t.Cleanup(func() { viper.Set(flyctl.ConfigRegistryHost, previousRegistry) })

	tag := registryHost + "/demo:deployment-test"
	image, err := newDeploymentImage(ctx, c, res, tag, "", true)
	require.NoError(t, err)
	require.Equal(t, manifestDigest, image.ID)
	require.Equal(t, tag+"@"+manifestDigest, image.ImagePin())
	require.Equal(t, tag, image.Tag)
	require.EqualValues(t, len(manifest)+41+23, image.Size)
	require.EqualValues(t, 2, reads.Load())

	_, err = newDeploymentImage(ctx, c, res, tag, "", false)
	require.ErrorContains(t, err, "manifest missing from worker")
	require.EqualValues(t, 2, reads.Load())

	for _, code := range []int32{http.StatusForbidden, http.StatusServiceUnavailable} {
		before := reads.Load()
		nextResponse.Store(code)
		image, err = newDeploymentImage(ctx, c, res, tag, "", true)
		require.Nil(t, image)
		require.ErrorContains(t, err, "manifest missing from worker")
		require.ErrorContains(t, err, "reading pushed BuildKit manifest")
		require.Equal(t, before+1, reads.Load())
	}
}
