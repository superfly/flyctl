package flagctx

import (
	"context"

	"github.com/spf13/pflag"
)

// This is a hack to allow constructing a flag context from within completion,
// a dependency of flag.

type contextKey struct{}

// NewContext derives a context that carries fs from ctx.
func NewContext(ctx context.Context, fs *pflag.FlagSet) context.Context {
	return context.WithValue(ctx, contextKey{}, fs)
}

// FromContext returns the FlagSet ctx carries. It panics in case ctx carries
// no FlagSet.
func FromContext(ctx context.Context) *pflag.FlagSet {
	return ctx.Value(contextKey{}).(*pflag.FlagSet)
}

// Lookup returns the FlagSet ctx carries and whether it carries one. Unlike
// FromContext it doesn't panic when ctx has none.
func Lookup(ctx context.Context) (*pflag.FlagSet, bool) {
	fs, ok := ctx.Value(contextKey{}).(*pflag.FlagSet)

	return fs, ok && fs != nil
}
