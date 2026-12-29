//go:build !windows

package cmdv2

import (
	"bytes"
	"context"

	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

const (
	keyDown  = "\x1b[B"
	keyEnter = "\r"
)

// confirmKeys answers a yes or no question. Survey first asks the terminal
// for its size and the cursor's position.
func confirmKeys(answer string) []string {
	return []string{"\x1b[24;80R", "\x1b[1;1R", answer, keyEnter}
}

// withKeys gives ctx a terminal that types keys, one per read. It returns
// the keys not typed yet and what was printed.
func withKeys(ctx context.Context, keys ...string) (context.Context, *keyInput, *bytes.Buffer) {
	ios, stdout, _ := mock.PromptIO()
	input := &keyInput{keys: keys}
	ios.In = input

	return iostreams.NewContext(ctx, ios), input, stdout
}
