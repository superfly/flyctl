package tracing

import (
	"context"
	"io"
	"net"
	"syscall"

	"github.com/superfly/fly-go/flaps"
	"golang.org/x/crypto/ssh"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Inspect one node at a time during the bounded unwrap in recordReturnedError.
// A failed child or a canceled parent alone cannot tell us what was returned.
// Use exact sentinels and typed data, never error text or arbitrary status values.
func returnedKind(err error) string {
	switch err {
	case context.Canceled:
		return "canceled"
	case context.DeadlineExceeded:
		return "deadline"
	case io.EOF:
		return "eof"
	case io.ErrUnexpectedEOF:
		return "unexpected_eof"
	case net.ErrClosed:
		return "closed"
	case syscall.ECONNRESET:
		return "reset"
	case syscall.ECONNREFUSED:
		return "refused"
	case syscall.ECONNABORTED:
		return "aborted"
	case syscall.ENETUNREACH:
		return "network_unreachable"
	case syscall.EHOSTUNREACH:
		return "host_unreachable"
	case syscall.EADDRNOTAVAIL:
		return "address_unavailable"
	case syscall.EPIPE:
		return "broken_pipe"
	case syscall.ETIMEDOUT:
		return "timeout"
	}
	switch e := err.(type) {
	case *flaps.FlapsError:
		if e.ResponseStatusCode < 400 || e.ResponseStatusCode > 599 {
			return "unknown"
		}
		if len(e.ResponseBody) > 0 && len(e.ResponseBody) <= 4096 {
			if code := e.StatusCode(); code != nil {
				switch *code {
				case "insufficient_capacity", "volume_placement_capacity", "name_taken":
					return "flaps_" + string(*code)
				}
			}
		}

		return "flaps_response"
	case interface{ GRPCStatus() *status.Status }:
		if s := e.GRPCStatus(); s != nil && s.Code() > codes.OK && s.Code() <= codes.Unauthenticated {
			return "grpc_" + s.Code().String()
		}
	case *net.DNSError:
		switch {
		case e.IsTimeout:
			return "dns_timeout"
		case e.IsNotFound:
			return "dns_not_found"
		default:
			return "dns"
		}
	case *ssh.ExitMissingError:
		return "ssh_exit_missing"
	case *ssh.ExitError:
		return "ssh_remote_exit"
	case *ssh.OpenChannelError:
		return "ssh_channel_refused"
	case *ssh.AlgorithmNegotiationError:
		return "ssh_algorithm_mismatch"
	}

	return "unknown"
}
