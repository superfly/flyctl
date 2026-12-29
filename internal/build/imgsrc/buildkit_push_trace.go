package imgsrc

import (
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// BuildKit owns the challenge and token exchange. Fly credential callbacks
// include pulls in the same Solve and do not prove a token was refreshed.
func recordBuildkitPushAuth(span trace.Span, tag string, requests int64, err error) {
	if !span.IsRecording() {
		return
	}
	host := registryAuth("").ServerAddress
	ref, ok := strings.CutPrefix(tag, host+"/")
	if host == "" || !ok {
		return
	}
	attrs := []attribute.KeyValue{
		attribute.Int64("buildkit.solve.fly_credential_requests", requests),
		attribute.Bool("buildkit.solve.success", err == nil),
	}
	if err != nil {
		attrs = append(attrs, buildkitPushRejection(err.Error(), tag, host, ref)...)
	}
	span.AddEvent("buildkit.push.auth", trace.WithAttributes(attrs...))
}

// Match only a HEAD rejection for the actual export. A Dockerfile command
// can itself print registry errors. Never copy a URL, tag or response text.
func buildkitPushRejection(message, tag, host, ref string) []attribute.KeyValue {
	rest, ok := strings.CutPrefix(message, "failed to solve: failed to push "+tag+": unexpected status from HEAD request to ")
	if !ok {
		return nil
	}
	target, status, _ := strings.Cut(rest, ": ")
	var code int
	switch status {
	case "401 Unauthorized":
		code = 401
	case "403 Forbidden":
		code = 403
	default:
		return nil
	}
	repo, _, _ := strings.Cut(ref, ":")
	path := "/v2/" + repo + "/"
	endpoint := "registry"
	resource, ok := strings.CutPrefix(target, "https://"+host+path)
	if !ok {
		endpoint = "mirror"
		resource, ok = strings.CutPrefix(target, "http://"+flyMirrorRegistry()+path)
		if !ok {
			return nil
		}
	}
	kind, item, _ := strings.Cut(resource, "/")
	if (kind != "manifests" && kind != "blobs") || item == "" || strings.Contains(item, "/") {
		return nil
	}

	return []attribute.KeyValue{
		attribute.Int("buildkit.push.http_status", code),
		attribute.String("buildkit.push.method", "HEAD"),
		attribute.String("buildkit.push.endpoint", endpoint),
		attribute.String("buildkit.push.resource", kind),
	}
}
