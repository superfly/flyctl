package sprites

import (
	"fmt"
	"sync"
	"time"

	"github.com/superfly/flyctl/iostreams"
)

// slowStartDelay is how long connecting to a sprite may take before
// noticeSlowStart says so. It is a variable so tests need not wait for it.
var slowStartDelay = 100 * time.Millisecond

// noticeSlowStart tells a user at a terminal that the sprite may be slow to
// start, unless the returned function is called within slowStartDelay. Nothing
// is printed once that function has returned, so the terminal can then be made
// raw. It may be called more than once.
func noticeSlowStart(io *iostreams.IOStreams, name string) (stop func()) {
	if !io.IsStderrTTY() {
		return func() {}
	}

	printed := make(chan struct{})

	timer := time.AfterFunc(slowStartDelay, func() {
		defer close(printed)

		fmt.Fprintf(io.ErrOut, "Still connecting to sprite %s. One that hasn't been used in a while can take a minute or more to start.\n", name)
	})

	return sync.OnceFunc(func() {
		if !timer.Stop() {
			<-printed
		}
	})
}
