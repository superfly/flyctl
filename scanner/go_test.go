package scanner

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The runtime stage must have a CA bundle, or every outbound HTTPS call from
// the app fails certificate verification.
func TestConfigureGoRuntimeHasCACertificates(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("go.mod", []byte("module example.com/app\n\ngo 1.23\n"), 0o644))
	require.NoError(t, os.WriteFile("main.go", []byte("package main\n\nfunc main() {}\n"), 0o644))

	srcInfo, err := configureGo(".", &ScannerConfig{})

	require.NoError(t, err)
	require.NotNil(t, srcInfo)
	var dockerfile string
	for _, f := range srcInfo.Files {
		if f.Path == "Dockerfile" {
			dockerfile = string(f.Contents)
		}
	}
	_, runtime, found := strings.Cut(dockerfile, "\nFROM debian")
	require.True(t, found, dockerfile)
	assert.Contains(t, runtime, "ca-certificates", "runtime stage installs no CA bundle")
}
