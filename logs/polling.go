package logs

import (
	"context"
	"time"

	"github.com/azazeal/pause"
	"github.com/pkg/errors"

	fly "github.com/superfly/fly-go"
)

type pollingStream struct {
	err       error
	apiClient WebClient
}

func NewPollingStream(client WebClient) LogStream {
	return &pollingStream{apiClient: client}
}

func (s *pollingStream) Stream(ctx context.Context, opts *LogOptions) <-chan LogEntry {
	out := make(chan LogEntry)

	go func() {
		defer close(out)

		s.err = Poll(ctx, out, s.apiClient, opts)
	}()

	return out
}

func (s *pollingStream) Err() error {
	return s.err
}

func Poll(ctx context.Context, out chan<- LogEntry, client WebClient, opts *LogOptions) error {
	return PollWithHandoff(ctx, ctx, out, client, opts)
}

// PollWithHandoff stops fetching pages when pollCtx is canceled. During
// handoff to live logs, finish sending the current page unless the command
// itself stops. pollCtx must be derived from ctx.
func PollWithHandoff(ctx, pollCtx context.Context, out chan<- LogEntry, client WebClient, opts *LogOptions) error {
	const (
		minWait = time.Millisecond << 6
		maxWait = minWait << 6
	)

	var (
		errorCount int
		nextToken  string
		waitFor    = minWait
	)

	for {
		if waitFor > minWait {
			pause.For(pollCtx, waitFor)
		}

		if err := pollCtx.Err(); err != nil {
			return err
		}

		entries, token, err := client.GetAppLogs(pollCtx, opts.AppName, nextToken, opts.RegionCode, opts.VMID)
		if err != nil {
			switch errorCount++; {
			default:
				waitFor = backoff(waitFor, maxWait)

				continue
			case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
				return err
			case fly.IsNotAuthenticatedError(err), fly.IsNotFoundError(err):
				return err
			case errorCount > 9:
				return err
			}
		}

		errorCount = 0
		if len(entries) == 0 {
			if opts.NoTail {
				return nil
			}

			waitFor = backoff(minWait, maxWait)

			continue
		}

		waitFor = 0

		if token != "" {
			nextToken = token
		}

		for _, entry := range entries {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case out <- LogEntry{
				Instance:  entry.Instance,
				Level:     entry.Level,
				Message:   entry.Message,
				Region:    entry.Region,
				Timestamp: entry.Timestamp,
				Meta:      entry.Meta,
			}:
			}
		}

		if opts.NoTail {
			return nil
		}
	}
}

func backoff(current, max time.Duration) (val time.Duration) {
	if val = current << 1; current > max {
		val = max
	}

	return
}
