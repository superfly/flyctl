package agent

import (
	"context"
	"io"
	"net"
	"reflect"
	"testing"
	"time"
	"unsafe"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/agent/internal/proto"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/iostreams"
)

// field exposes an unexported IOStreams field; only a real terminal enables the
// progress indicator otherwise. These tests check how long the indicator stays
// active, not what is drawn: nothing is written to a buffer.
func field(ios *iostreams.IOStreams, name string) reflect.Value {
	f := reflect.ValueOf(ios).Elem().FieldByName(name)
	return reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem()
}

func TestWaitForDNSShowsProgressWhileWaiting(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })

	ios, _, _, _ := iostreams.Test()
	field(ios, "progressIndicatorEnabled").SetBool(true)

	spinning := make(chan bool, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		if _, err = proto.Read(conn); err == nil {
			// the client is blocked on this reply
			spinning <- !field(ios, "progressIndicator").IsNil()
			_ = proto.Write(conn, "ok", "fdaa::1")
		}
	}()

	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	fs.Bool("quiet", false, "")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx = flag.NewContext(iostreams.NewContext(ctx, ios), fs)
	client := newClient("tcp", listener.Addr().String())
	client.agentRefusedTokens = true

	require.NoError(t, client.WaitForDNS(ctx, &dialer{}, "acme", "example.internal", ""))
	require.True(t, <-spinning, "progress indicator stopped before the host resolved")
	require.True(t, field(ios, "progressIndicator").IsNil(), "progress indicator left running")
}

func TestWaitForDNSStopsProgressWhenTheWaitFails(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })

	// accept the resolve request and never answer it
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.Copy(io.Discard, conn)
	}()

	ios, _, _, _ := iostreams.Test()
	field(ios, "progressIndicatorEnabled").SetBool(true)

	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	fs.Bool("quiet", false, "")
	ctx := flag.NewContext(iostreams.NewContext(t.Context(), ios), fs)
	client := newClient("tcp", listener.Addr().String())
	client.agentRefusedTokens = true

	err = client.waitForDNS(ctx, &dialer{}, "acme", "example.internal", "", 300*time.Millisecond, 50*time.Millisecond)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.True(t, field(ios, "progressIndicator").IsNil(), "progress indicator left running after the wait failed")
}
