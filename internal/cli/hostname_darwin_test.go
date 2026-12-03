package cli

import (
	"os"
	"os/exec"
	"testing"

	"github.com/superfly/flyctl/iostreams"
)

func TestVersionWithoutHostname(t *testing.T) {
	const child = "FLY_TEST_VERSION_WITHOUT_HOSTNAME"
	if os.Getenv(child) == "1" {
		if _, err := os.Hostname(); err == nil {
			t.Fatal("expected hostname lookup to fail")
		}
		streams, _, stdout, stderr := iostreams.Test()
		if code := Run(t.Context(), streams, "version"); code != 0 || stdout.Len() == 0 {
			t.Fatalf("fly version exited %d, stdout %q, stderr %q", code, stdout, stderr)
		}

		return
	}

	// Deny the sysctl Go uses for os.Hostname, only in the child process.
	const profile = `(version 1)(allow default)(deny sysctl-read (sysctl-name "kern.hostname"))`
	cmd := exec.CommandContext(t.Context(), "/usr/bin/sandbox-exec", "-p", profile, os.Args[0], "-test.run=^TestVersionWithoutHostname$")
	dir := t.TempDir()
	cmd.Env = []string{child + "=1", "HOME=" + dir, "FLY_CONFIG_DIR=" + dir,
		"FLY_NO_UPDATE_CHECK=1", "FLY_NO_INCIDENTS_CHECK=1", "FLY_SEND_METRICS=false"}
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("version without hostname: %v\n%s", err, output)
	}
}
