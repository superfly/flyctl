//go:build !windows

package sprites

import (
	"context"
	"net/http"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFilePushOnSprites2CleansUpOnSIGHUP(t *testing.T) {
	if signal.Ignored(syscall.SIGHUP) {
		t.Skip("SIGHUP is ignored here, as under nohup")
	}

	smallParts(t)

	api, sp, _ := newSprites2API(t)
	sp.putFile("/home/sprite/big", "old", "644")
	src := localTree(t, map[string]string{"big": strings.Repeat("x", 4000)})

	// A closed terminal sends SIGHUP, which must remove the parts as Ctrl+C
	// does rather than end the process.
	var once sync.Once
	api.onFSWrite = func(*http.Request) {
		once.Do(func() { assert.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGHUP)) })
	}

	e := newEnv(t, newFilePush(), "--sprite", "dev", filepath.Join(src, "big"), "big")
	require.ErrorIs(t, runFilePush(e.ctx, api.session()), context.Canceled)

	assert.Equal(t, map[string]string{"/home/sprite/big": "old"}, remoteFiles(sp))
}
