package imgsrc

import (
	"context"
	"fmt"
	"time"

	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/iostreams"
)

// DepotProgress tracks provisioning time across sequential attempts, including
// deploy retries that create a new image resolver.
type DepotProgress struct {
	waited time.Duration
	hinted bool
}

func depotWaitHint(ctx context.Context) string {
	flags, ok := flagctx.Lookup(ctx)
	if !ok {
		return ""
	}
	if flags.Lookup("build-depot") != nil {
		return "To use Docker instead, retry with --build-depot=false."
	}
	if flags.Lookup("depot") == nil {
		return ""
	}
	if flags.Lookup("image") != nil && !flag.GetBuildOnly(ctx) {
		return "Retry with --depot=false to use Docker, or deploy an already pushed image with --image."
	}

	return "To use Docker instead, retry with --depot=false."
}

// One goroutine owns the spinner and stderr until stop returns. Join it before
// finishing the attempt or handing output over to BuildKit.
func (p *DepotProgress) start(ctx context.Context, streams *iostreams.IOStreams) (stage func(string), stop func()) {
	stages := make(chan string)
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.report(ctx, streams, stages)
	}()

	stage = func(msg string) {
		select {
		case stages <- msg:
		case <-done:
		}
	}
	stop = func() {
		close(stages)
		<-done
	}

	return stage, stop
}

func (p *DepotProgress) report(ctx context.Context, streams *iostreams.IOStreams, stages <-chan string) {
	if contextEnded(ctx) {
		return
	}
	const interval = 30 * time.Second
	start := time.Now()
	defer func() { p.waited += time.Since(start) }()
	timer := time.NewTimer(interval - p.waited%interval)
	defer timer.Stop()

	interactive := streams.IsInteractive() && streams.IsStderrTTY()
	msg := "Requesting a Depot build..."
	if interactive {
		defer streams.StopProgressIndicator()
	} else {
		fmt.Fprintln(streams.ErrOut, "Setting up a Depot builder...")
	}
	for {
		if interactive {
			streams.StartProgressIndicatorMsg(msg)
		}
		select {
		case <-ctx.Done():
			return
		case next, ok := <-stages:
			if !ok || contextEnded(ctx) {
				return
			}
			msg = next
			if interactive {
				streams.StopProgressIndicator()
			} else if p.hinted {
				fmt.Fprintln(streams.ErrOut, msg)
			}
		case <-timer.C:
			if contextEnded(ctx) {
				return
			}
			streams.StopProgressIndicator()
			fmt.Fprintf(streams.ErrOut, "%s (%s elapsed)\n", msg, (p.waited + time.Since(start)).Truncate(time.Second))
			if !p.hinted {
				if hint := depotWaitHint(ctx); hint != "" {
					fmt.Fprintln(streams.ErrOut, hint)
				}
				p.hinted = true
			}
			timer.Reset(interval)
		}
	}
}
