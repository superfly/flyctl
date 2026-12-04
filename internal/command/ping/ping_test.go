package ping

import (
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSendProbesSendsCount(t *testing.T) {
	for _, count := range []int{1, 3} {
		synctest.Test(t, func(t *testing.T) {
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()

			var seqs []int
			start := time.Now()
			require.NoError(t, sendProbes(count, ticker.C, nil, 2*time.Second, func(seq int) error {
				seqs = append(seqs, seq)

				return nil
			}))

			var want []int
			for seq := range count {
				want = append(want, seq)
			}
			require.Equal(t, want, seqs)
			require.Equal(t, time.Duration(count)*time.Second+2*time.Second, time.Since(start), "waits for the last reply")
		})
	}
}

func TestSendProbesUntilStopped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()

		stop := make(chan os.Signal, 1)
		sent := 0
		require.NoError(t, sendProbes(0, ticker.C, stop, time.Hour, func(int) error {
			if sent++; sent == 5 {
				stop <- syscall.SIGINT
			}

			return nil
		}))
		require.Equal(t, 5, sent)
	})
}

// With a count of N, the Nth reply can arrive after the last probe is sent.
// sendProbes waits replyWait after the last probe so a reply that arrives
// within that window is still handled rather than lost.
func TestSendProbesWaitsForLastReply(t *testing.T) {
	const (
		count     = 3
		replyWait = 2 * time.Second
	)

	synctest.Test(t, func(t *testing.T) {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()

		// done lets the goroutines below end if the test fails early.
		done := make(chan struct{})
		defer close(done)
		replies := make(chan int)
		var handled atomic.Int32
		go func() {
			for {
				select {
				case <-replies:
					handled.Add(1)
				case <-done:
					return
				}
			}
		}()

		// Every reply arrives just inside the wait time after its probe.
		err := sendProbes(count, ticker.C, nil, replyWait, func(seq int) error {
			time.AfterFunc(replyWait-time.Millisecond, func() {
				select {
				case replies <- seq:
				case <-done:
				}
			})

			return nil
		})
		require.NoError(t, err)

		// Let everything that is due run. Time does not move in here.
		synctest.Wait()
		require.EqualValues(t, count, handled.Load(), "the last reply was lost")
	})
}

// Ctrl-C while waiting for the last reply ends the wait early.
func TestSendProbesStopsDuringReplyWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()

		stop := make(chan os.Signal, 1)
		start := time.Now()
		err := sendProbes(1, ticker.C, stop, time.Hour, func(int) error {
			time.AfterFunc(time.Second, func() { stop <- syscall.SIGINT })

			return nil
		})
		require.NoError(t, err)
		require.Equal(t, 2*time.Second, time.Since(start))
	})
}

// Region lookups add targets while probes are sent; reading them must not race
// with that. Run with -race.
func TestTargetAddrsWhileTargetsChange(t *testing.T) {
	var mu sync.RWMutex
	targets := map[string]string{"fdaa::1": "app"}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 1000 {
			mu.Lock()
			targets[fmt.Sprintf("fdaa::%x", i+2)] = "region"
			mu.Unlock()
		}
	}()
	for range 1000 {
		require.Contains(t, targetAddrs(&mu, targets), "fdaa::1")
	}
	<-done
	require.Len(t, targetAddrs(&mu, targets), 1001)
}
