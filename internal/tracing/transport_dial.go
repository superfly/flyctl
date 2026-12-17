package tracing

import (
	"context"
	"errors"
	"net"
	"os"
	"runtime"
	"syscall"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const maxTCPDialEvents = 8

// Keep dial observations separate from the final connection summary. A
// RoundTrip may race several addresses, use a pooled connection or retry.
// All callbacks and the final snapshot hold transportTrace's mutex.
type tcpDialEvents struct {
	events  []tcpDialEvent
	dropped int
}

type tcpDialEvent struct {
	transportDial
	key     string // network and target for local pairing only
	elapsed time.Duration
	result  string
	winsock int
}

// start reports overlap on an identical target. httptrace provides no dial
// identifier in this case, so neither duration nor outcome can be paired.
func (d *tcpDialEvents) start(network, key string, dial transportDial) bool {
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return false
	}
	event := tcpDialEvent{transportDial: dial, key: key}
	for i := range d.events {
		if d.events[i].key == key {
			d.events[i].result = "overlap"
			event.result = "overlap"
		}
	}
	if len(d.events) < maxTCPDialEvents {
		d.events = append(d.events, event)
	} else {
		d.dropped++
	}

	return event.result == "overlap"
}

func (d *tcpDialEvents) done(key string, err error) {
	for i := range d.events {
		event := &d.events[i]
		if event.key != key {
			continue
		}
		event.key = ""
		if event.result != "overlap" {
			event.elapsed = time.Since(event.start)
			event.result, event.winsock = tcpDialOutcome(err)
		}

		return
	}
}

func (d *tcpDialEvents) record(span trace.Span) {
	for i, e := range d.events {
		// net/http can detach a dial from the request. A cancellation
		// doesn't tell us how that dial will end.
		if e.result == "" {
			e.result = "pending"
			e.elapsed = time.Since(e.start)
		}
		attrs := appendPeer([]attribute.KeyValue{
			attribute.Int("http.client.connect_attempt", i+1),
			attribute.Int64("http.client.connect_start_unix_ms", e.start.UnixMilli()),
			attribute.String("http.client.connect_result", e.result),
		}, e.ip)
		if e.result != "overlap" {
			attrs = append(attrs, attribute.Float64("http.client.connect_elapsed_ms", e.elapsed.Seconds()*1000))
		}
		if e.winsock != 0 {
			attrs = append(attrs, attribute.Int("http.client.winsock_error", e.winsock))
		}
		span.AddEvent("http.client.connect", trace.WithTimestamp(e.start), trace.WithAttributes(attrs...))
	}
	if d.dropped > 0 {
		span.SetAttributes(attribute.Int("http.client.connect_events_dropped", d.dropped))
	}
	d.events = nil
}

func tcpDialOutcome(err error) (string, int) {
	switch {
	case err == nil:
		return "ok", 0
	case errors.Is(err, context.Canceled):
		return "canceled", 0
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
		return "deadline", 0
	}

	// ConnectEx returns a wrapped native Winsock code. Go's ETIMEDOUT
	// constant and Timeout method do not identify WSAETIMEDOUT on Windows.
	var errno syscall.Errno
	if runtime.GOOS == "windows" && errors.As(err, &errno) {
		switch errno {
		case 10060: // WSAETIMEDOUT
			return "timeout", int(errno)
		case 10013, 10049, 10050, 10051, 10053, 10054, 10061, 10065:
			return "error", int(errno)
		}
	}
	var networkErr net.Error
	if errors.As(err, &networkErr) && networkErr.Timeout() {
		return "timeout", 0
	}

	return "error", 0
}
