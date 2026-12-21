package flag

import (
	"context"
	"errors"
	"math"
	"strconv"
	"time"

	"github.com/spf13/cobra"
)

// SecondsTimeout accepts durations for commands whose APIs take whole seconds.
// Keep the old integer spelling for scripts.
type SecondsTimeout string

func (description SecondsTimeout) addTo(cmd *cobra.Command) {
	cmd.Flags().Var(new(secondsValue), "timeout", string(description)+" (whole seconds, e.g. 30, 30s or 2m)")
}

type secondsValue time.Duration

func (v *secondsValue) Type() string   { return "duration" }
func (v *secondsValue) String() string { return time.Duration(*v).String() }

func (v *secondsValue) Set(s string) error {
	// Match pflag.Int's base detection, including leading zeroes and hex.
	if n, err := strconv.ParseInt(s, 0, strconv.IntSize); err == nil {
		const limit = math.MaxInt64 / int64(time.Second)
		if n < -limit || n > limit {
			return errors.New("timeout exceeds the duration range")
		}
		*v = secondsValue(time.Duration(n) * time.Second)

		return nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	if d < 0 || d%time.Second != 0 || d/time.Second > math.MaxInt {
		return errors.New("use a non-negative duration in whole seconds")
	}
	*v = secondsValue(d)

	return nil
}

// TimeoutSeconds returns a validated SecondsTimeout in the units the API expects.
func TimeoutSeconds(ctx context.Context) int {
	return int(GetDuration(ctx, "timeout") / time.Second)
}
