// Package state implements setters and getters for command contexts.
package state

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/superfly/flyctl/internal/config"
)

type contextKeyType int

const (
	_ contextKeyType = iota
	hostnameKey
	workDirKey
	configDirKey
)

// WithLocalHostname prepares the host name used to label browser sessions.
func WithLocalHostname(ctx context.Context) (context.Context, error) {
	hostname, err := os.Hostname()
	if err != nil {
		return nil, fmt.Errorf("failed determining hostname: %w", err)
	}
	return WithHostname(ctx, hostname), nil
}

// WithHostname returns a copy of ctx that carries hostname.
func WithHostname(ctx context.Context, hostname string) context.Context {
	return set(ctx, hostnameKey, hostname)
}

// Hostname returns the hostname ctx carries. It panics in case ctx carries no
// hostname.
func Hostname(ctx context.Context) string {
	return get(ctx, hostnameKey).(string)
}

// WithWorkingDirectory derives a Context that carries the given working
// directory from ctx.
func WithWorkingDirectory(ctx context.Context, wd string) context.Context {
	return set(ctx, workDirKey, wd)
}

// WorkingDirectory returns the working directory ctx carries. It panics in case
// ctx carries no working directory.
func WorkingDirectory(ctx context.Context) string {
	return get(ctx, workDirKey).(string)
}

// WithConfigDir derives a Context that carries the given config directory from
// ctx.
func WithConfigDirectory(ctx context.Context, cd string) context.Context {
	return set(ctx, configDirKey, cd)
}

// ConfigDirectory returns the config directory ctx carries. It panics in case
// ctx carries no config directory.
func ConfigDirectory(ctx context.Context) string {
	return get(ctx, configDirKey).(string)
}

// ConfigFile returns the config file ctx carries. It panics in case
// ctx carries no config directory.
func ConfigFile(ctx context.Context) string {
	return filepath.Join(ConfigDirectory(ctx), config.FileName)
}

func get(ctx context.Context, key contextKeyType) any {
	return ctx.Value(key)
}

func set(ctx context.Context, key contextKeyType, val any) context.Context {
	return context.WithValue(ctx, key, val)
}

// MaybeWorkingDirectory returns the selected directory, if present.
func MaybeWorkingDirectory(ctx context.Context) string {
	wd, _ := get(ctx, workDirKey).(string)
	return wd
}

// MaybeConfigDirectory returns the config directory ctx carries, or "" when
// it carries none.
func MaybeConfigDirectory(ctx context.Context) string {
	cd, _ := get(ctx, configDirKey).(string)
	return cd
}
