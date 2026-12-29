package tracing

import (
	"errors"
	"io"

	"go.opentelemetry.io/otel/attribute"
	"golang.org/x/crypto/ssh"
)

func workflowSSHErrorDetails(err error) []attribute.KeyValue {
	code := WorkflowErrorCodeFor(err)
	if code != WorkflowErrorSSHHandshake && code != WorkflowErrorSSHSessionOpen {
		return nil
	}
	attrs := []attribute.KeyValue{attribute.String("error.type", "ssh_protocol")}
	reason := "unknown"
	var negotiation *ssh.AlgorithmNegotiationError
	var channel *ssh.OpenChannelError
	switch {
	case errors.As(err, &negotiation):
		reason = "algorithm_mismatch"
	case errors.As(err, &channel):
		reason = "channel_refused"
		channelReason := "unknown"
		switch channel.Reason {
		case ssh.Prohibited:
			channelReason = "prohibited"
		case ssh.ConnectionFailed:
			channelReason = "connection_failed"
		case ssh.UnknownChannelType:
			channelReason = "unknown_channel_type"
		case ssh.ResourceShortage:
			channelReason = "resource_shortage"
		}
		attrs = append(attrs, attribute.String("ssh.channel_open.reason", channelReason))
	case errors.Is(err, io.ErrUnexpectedEOF):
		reason = "unexpected_eof"
	case errors.Is(err, io.EOF):
		reason = "eof"
	default:
		// x/crypto/ssh has no exported client authentication error. Recognize
		// only its complete messages for our none/publickey configuration.
		for wrapped, ok := err.(interface{ Unwrap() error }); ok && wrapped.Unwrap() != nil; wrapped, ok = err.(interface{ Unwrap() error }) {
			err = wrapped.Unwrap()
		}
		switch err.Error() {
		case "ssh: unable to authenticate, attempted methods [none publickey], no supported methods remain",
			"ssh: unable to authenticate, attempted methods [none], no supported methods remain":
			reason = "authentication_failed"
		}
	}

	// Preserve the existing workflow error type for transport closures.
	if reason == "eof" || reason == "unexpected_eof" {
		attrs[0] = attribute.String("error.type", reason)
	}

	return append(attrs, attribute.String("ssh.error.code", reason))
}
