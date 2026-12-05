package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"

	"github.com/superfly/flyctl/terminal"
)

type Server struct {
	LocalAddr string
	Addr      string
	Listener  net.Listener
	Dial      func(ctx context.Context, network, addr string) (net.Conn, error)
	// ErrOut, if set, is told when accepting connections starts failing, so
	// a proxy that keeps retrying isn't silent.
	ErrOut io.Writer
}

func (srv *Server) ProxyServer(ctx context.Context) error {
	defer srv.Listener.Close() //skipcq: GO-S2307

	var (
		retryDelay   time.Duration
		failingSince time.Time
	)

	for {
		select {

		case <-ctx.Done():
			return nil
		default:
			if ls, ok := srv.Listener.(*net.TCPListener); ok {
				if err := ls.SetDeadline(time.Now().Add(time.Second)); err != nil {
					return err
				}
			} else if ls, ok := srv.Listener.(*net.UnixListener); ok {
				if err := ls.SetDeadline(time.Now().Add(time.Second)); err != nil {
					return err
				}
			}

			source, err := srv.Listener.Accept()
			if err != nil {
				if os.IsTimeout(err) {
					continue
				}
				terminal.Debug("Error accepting connection: ", err)

				// source is nil here; using it would panic. A closed
				// listener won't accept again, so stop.
				if errors.Is(err, net.ErrClosed) {
					return err
				}

				// Anything else, such as running out of file descriptors,
				// may pass: back off and keep accepting, as net/http does,
				// rather than end the proxy for good.
				if retryDelay == 0 {
					failingSince = time.Now()
					if srv.ErrOut != nil {
						fmt.Fprintf(srv.ErrOut, "Proxy can't accept connections, retrying: %v\n", err)
					}
				} else if time.Since(failingSince) > acceptGiveUpAfter {
					// Still failing: stop, so the command exits with an
					// error and a process manager can restart it, as it
					// did when this used to crash.
					return fmt.Errorf("proxy stopped: can't accept connections for %s: %w", acceptGiveUpAfter, err)
				}
				retryDelay = nextAcceptRetryDelay(retryDelay)
				select {
				case <-ctx.Done():
					return nil
				case <-time.After(retryDelay):
				}

				continue
			}
			retryDelay = 0
			terminal.Debug("accepted new connection from: ", source.RemoteAddr())

			go func() {
				defer source.Close() //skipcq: GO-S2307

				target, err := srv.Dial(ctx, "tcp", srv.Addr)
				if err != nil {
					terminal.Debug("failed to connect to target: ", err)

					return
				}
				defer target.Close() //skipcq: GO-S2307

				wg := &sync.WaitGroup{}

				wg.Add(2)

				copyFunc := func(dst net.Conn, src net.Conn) {
					defer wg.Done()
					io.Copy(dst, src)

					// close the write half if it exports a CloseWrite() method
					if conn, ok := dst.(ClosableWrite); ok {
						conn.CloseWrite()
					}
				}

				go copyFunc(target, source)
				go copyFunc(source, target)

				wg.Wait()

				terminal.Debug("connection closed")
			}()
		}
	}
}

// acceptGiveUpAfter is how long accepts can fail in a row before the proxy
// stops.
var acceptGiveUpAfter = time.Minute

// nextAcceptRetryDelay doubles the wait between failed accepts, from 5ms up
// to a second.
func nextAcceptRetryDelay(delay time.Duration) time.Duration {
	if delay == 0 {
		return 5 * time.Millisecond
	}

	return min(2*delay, time.Second)
}

type ClosableWrite interface {
	CloseWrite() error
}
