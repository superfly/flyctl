//go:build !production

package buildinfo

import (
	"os"
	"time"

	"github.com/superfly/flyctl/internal/version"
)

var (
	buildDate   = "<date>"
	environment = "development"
)

func loadBuildTime() (err error) {
	// Makefile sets proper values for buildDate but bare `go run .` doesn't
	if buildDate == "<date>" {
		// Use the executable's timestamp so the CLI and its agent child have
		// the same version even when they start in different seconds.
		executable, err := os.Executable()
		if err != nil {
			return err
		}
		info, err := os.Stat(executable)
		if err != nil {
			return err
		}
		buildDate = info.ModTime().UTC().Format(time.RFC3339)
	}
	cachedBuildTime, err = time.Parse(time.RFC3339, buildDate)

	return
}

func loadVersion() error {
	// Makefile sets proper values for branchName but bare `go run .` doesn't
	if branchName == "" {
		branchName = "dev"
	}
	cachedVersion = version.New(cachedBuildTime, branchName, int(cachedBuildTime.Unix()))

	return nil
}
