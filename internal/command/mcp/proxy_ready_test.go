package mcp

import (
	"context"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"

	flyProxy "github.com/superfly/flyctl/proxy"
)

func TestWaitForProxyReady(t *testing.T) {
	got, err := waitForProxyReady(context.Background(), strings.NewReader("startup noise\n"+flyProxy.ReadyAddressPrefix+"127.0.0.1:4321\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got != "127.0.0.1:4321" {
		t.Fatalf("address = %q", got)
	}
}

func TestWaitForProxyReadyHonorsCancellation(t *testing.T) {
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := waitForProxyReady(ctx, reader); err != context.Canceled {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
}

func TestWaitForProxyReadyRejectsIncompleteAndOversizedResponses(t *testing.T) {
	for _, response := range []string{
		"127.0.0.1:4321",
		flyProxy.ReadyAddressPrefix + strings.Repeat("x", 64*1024+1) + "\n",
		flyProxy.ReadyAddressPrefix + "\n",
	} {
		if _, err := waitForProxyReady(context.Background(), strings.NewReader(response)); err == nil {
			t.Fatalf("accepted readiness response %q", response)
		}
	}
}

func TestReportedProxyAddressAlreadyOwnsThePort(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	address, err := waitForProxyReady(context.Background(), strings.NewReader(flyProxy.ReadyAddressPrefix+listener.Addr().String()+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := strconv.Atoi(port); err != nil {
		t.Fatalf("invalid port %q: %v", port, err)
	}
	if second, err := net.Listen("tcp", address); err == nil {
		second.Close()
		t.Fatal("reported port was not reserved by the proxy listener")
	}
}
