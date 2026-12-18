package imgsrc

import (
	"context"
	"io"
	"strings"
	"time"

	dockerclient "github.com/docker/docker/client"
	control "github.com/moby/buildkit/api/services/control"
	"github.com/moby/buildkit/client"
	"github.com/moby/buildkit/util/grpcerrors"
	"github.com/opencontainers/go-digest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

func solveDisconnected(err error) bool {
	st, ok := grpcerrors.AsGRPCStatus(err)
	return ok && ((st.Code() == codes.Unavailable && strings.HasPrefix(st.Message(), "error reading from server: ")) ||
		(st.Code() == codes.Canceled && st.Message() == "grpc: the client connection is closing"))
}

// The moby exporter writes to the daemon's image store. Only continue to push
// if this Solve completed successfully and its output is still tagged there.
func completedDockerSolve(ctx context.Context, dialer client.ClientOpt, docker *dockerclient.Client, ref, tag string) string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// The Solve connection may already be closing. Open a fresh connection
	// through the same authenticated Docker dialer for read-only RPCs.
	history, err := client.New(buildkitTracingContext(ctx), "", dialer)
	if err != nil {
		return ""
	}
	defer history.Close()
	bc := history.ControlClient()
	stream, err := bc.ListenBuildHistory(ctx, &control.BuildHistoryRequest{Ref: ref}, grpc.WaitForReady(true))
	if err != nil {
		return ""
	}
	event, err := stream.Recv()
	for err == nil && event.GetRecord().GetRef() == ref && event.Type == control.BuildHistoryEventType_STARTED {
		event, err = stream.Recv()
	}
	if err != nil || event.Type != control.BuildHistoryEventType_COMPLETE {
		return ""
	}
	record := event.GetRecord()
	if record.GetRef() != ref || record.GetCompletedAt() == nil || record.GetError() != nil || record.GetExternalError() != nil {
		return ""
	}
	desc := record.GetResult().GetResults()[0]
	if desc == nil {
		desc = record.GetResult().GetResultDeprecated()
	}
	result := desc.GetDigest()
	if desc == nil {
		result = classicDockerImageID(ctx, bc, record, tag)
	}
	id, err := digest.Parse(result)
	if err != nil || id.Algorithm() != digest.SHA256 {
		return ""
	}
	img, err := docker.ImageInspect(ctx, tag)
	if err != nil || ctx.Err() != nil {
		return ""
	}
	// The classic store uses a config digest, containerd a manifest or index.
	if img.ID == result || (img.Descriptor != nil && img.Descriptor.Digest == id) {
		return result
	}

	return ""
}

// Docker 24's classic store omits the descriptor. Match the completed write
// and naming statuses on one exporter vertex, never Dockerfile log output.
func classicDockerImageID(ctx context.Context, bc control.ControlClient, record *control.BuildHistoryRecord, tag string) string {
	if record.GetLogs().GetSize() <= 0 || record.Logs.Size > 8<<20 {
		return "" // Don't download a large build log to recover an image.
	}
	if len(record.Exporters) != 1 || record.Exporters[0].GetType() != "moby" || record.Exporters[0].Attrs["name"] != tag {
		return ""
	}
	statuses, err := bc.Status(ctx, &control.StatusRequest{Ref: record.Ref})
	if err != nil {
		return ""
	}
	var written, named, imageID string
	for {
		msg, err := statuses.Recv()
		if err == io.EOF && written != "" && written == named {
			return imageID
		}
		if err != nil {
			return ""
		}
		for _, st := range msg.Statuses {
			if st.Completed == nil {
				continue
			}
			if id, ok := strings.CutPrefix(st.ID, "writing image "); ok {
				if written != "" && (written != st.Vertex || imageID != id) {
					return ""
				}
				written, imageID = st.Vertex, id
			}
			if st.ID == "naming to "+tag {
				named = st.Vertex
			}
		}
	}
}
