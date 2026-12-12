package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/cli/safeexec"
	"github.com/superfly/flyctl/terminal"

	"github.com/superfly/flyctl/internal/buildinfo"
	"github.com/superfly/flyctl/internal/cmdutil"
	"github.com/superfly/flyctl/internal/env"
	"github.com/superfly/flyctl/iostreams"
)

type Release struct {
	Version     string    `yaml:"version"`
	Prerelease  bool      `yaml:"prerelease"`
	DownloadURL string    `yaml:"download_url" json:"download_url"`
	Timestamp   time.Time `yaml:"timestamp"`
}

// Check reports whether update checks should take place.
func Check() bool {
	switch {
	case env.IsTruthy("FLY_UPDATE_CHECK"):
		return true
	case env.IsTruthy("FLY_NO_UPDATE_CHECK"):
		return false
	case env.IsSet("CODESPACES"):
		return false
	case !buildinfo.IsRelease(), env.IsCI():
		return false
	case !cmdutil.IsTerminal(os.Stdout), !cmdutil.IsTerminal(os.Stderr):
		return false
	default:
		return true
	}
}

type InvalidReleaseError struct {
	status int
	msg    string
}

func (i InvalidReleaseError) Error() string {
	return i.msg
}

func (i InvalidReleaseError) StatusCode() int {
	return i.status
}

// memoized values for ValidateRelease
var (
	_validatedReleases    = map[string]error{}
	_validatedReleaseLock sync.Mutex
)

// ValidateRelease reports whether the given release is valid via an API call.
// If the version is invalid, the error will be an InvalidReleaseError.
// Note that other errors may be returned if the API call fails.
func ValidateRelease(ctx context.Context, version string) (err error) {
	_validatedReleaseLock.Lock()
	defer _validatedReleaseLock.Unlock()

	if version[0] == 'v' {
		version = version[1:]
	}

	if err, ok := _validatedReleases[version]; ok {
		return err
	}

	defer func() {
		_validatedReleases[version] = err
	}()

	updateUrl := fmt.Sprintf("https://api.fly.io/app/flyctl_validate/v%s", version)

	req, err := http.NewRequestWithContext(ctx, "GET", updateUrl, nil)
	if err != nil {
		return err
	}
	req.Header.Add("Accept", "text/plain")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		err := resp.Body.Close()
		if err != nil {
			terminal.Debugf("error closing response body: %s", err)
		}
	}()

	if resp.StatusCode != http.StatusOK {
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}

		return &InvalidReleaseError{
			status: resp.StatusCode,
			msg:    string(body),
		}
	}

	return nil
}

// LatestRelease reports the latest release for the given channel.
func LatestRelease(ctx context.Context, channel string) (*Release, error) {
	channel = translateChannelForRails(channel)

	// If running under homebrew, use the homebrew API to get the latest release
	if IsUnderHomebrew() {
		return latestHomebrewRelease(ctx, channel)
	}

	updateUrl := fmt.Sprintf("https://api.fly.io/app/flyctl_releases/%s/%s/%s", runtime.GOOS, runtime.GOARCH, channel)

	req, err := http.NewRequestWithContext(ctx, "GET", updateUrl, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Add("Accept", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		err := resp.Body.Close()
		if err != nil {
			terminal.Debugf("error closing response body: %s", err)
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("release service returned %s", resp.Status)
	}

	var release Release
	if err := json.NewDecoder(resp.Body).Decode(&release); err != nil {
		return &release, err
	}

	return &release, nil
}

func latestHomebrewRelease(ctx context.Context, channel string) (*Release, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", "https://formulae.brew.sh/api/formula/flyctl.json", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Add("Accept", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		err := resp.Body.Close()
		if err != nil {
			terminal.Debugf("error closing response body: %s", err)
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Homebrew release service returned %s", resp.Status)
	}

	var brewResp struct {
		Versions struct {
			Stable string `json:"stable"`
		} `json:"versions"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&brewResp); err != nil {
		return nil, err
	}

	return &Release{
		Version: brewResp.Versions.Stable,
	}, nil
}

var errBrewNotFound = errors.New("command 'brew' not found")

// Use brewBinDir()
var _brewBinDir memoize[string]

func brewBinDir() (string, error) {
	return _brewBinDir.Get(func() (string, error) {
		brewExe, err := safeexec.LookPath("brew")
		if err != nil {
			return "", errBrewNotFound
		}

		brewPrefixBytes, err := exec.Command(brewExe, "--prefix").Output()
		if err != nil {
			return "", err
		}

		brewBinPrefix := filepath.Join(strings.TrimSpace(string(brewPrefixBytes)), "bin") + string(filepath.Separator)

		return brewBinPrefix, nil
	})
}

// Use IsUnderHomebrew()
var _isUnderHomebrew memoize[bool]

// IsUnderHomebrew reports whether the fly binary was found under the Homebrew
// prefix.
func IsUnderHomebrew() bool {
	if runtime.GOOS == "windows" {
		return false
	}

	val, err := _isUnderHomebrew.Get(func() (bool, error) {
		flyBinary, err := os.Executable()
		if err != nil {
			return false, err
		}

		brewBinPrefix, err := brewBinDir()
		if err != nil {
			return false, err
		}

		return strings.HasPrefix(flyBinary, brewBinPrefix), nil
	})
	if err != nil {
		return false
	}

	return val
}

func UpgradeInPlace(ctx context.Context, io *iostreams.IOStreams, release *Release, silent bool) error {
	if IsUnderHomebrew() {
		brewExe, err := safeexec.LookPath("brew")
		if err == nil {
			err = exec.Command(brewExe, "update").Run()
		}
		if err != nil {
			terminal.Debugf("error updating homebrew cache: %s", err)
		}

		cmd := exec.Command(brewExe, "upgrade", "flyctl")
		if !silent {
			fmt.Fprintln(io.ErrOut, "Running automatic upgrade [brew upgrade flyctl]")
			cmd.Stdout = io.Out
			cmd.Stderr = io.ErrOut
			cmd.Stdin = io.In
		}

		return cmd.Run()
	}

	if release == nil {
		return errors.New("missing flyctl release metadata")
	}
	if !silent {
		fmt.Fprintf(io.ErrOut, "Downloading and verifying flyctl %s\n", release.Version)
	}

	return installRelease(ctx, newReleaseHTTPClient(), release)
}

func GetCurrentBinaryPath() (string, error) {
	if IsUnderHomebrew() {
		brewBinPrefix, err := brewBinDir()
		if err != nil {
			return "", err
		}

		homebrewFlyctl := filepath.Join(brewBinPrefix, "flyctl")
		if _, err := os.Stat(homebrewFlyctl); err == nil {
			return homebrewFlyctl, nil
		}
		// Not linked (?), use fallback method
	}

	binPath, err := exec.LookPath(os.Args[0])
	if err != nil {
		return "", err
	}

	binPath, err = filepath.EvalSymlinks(binPath)
	if err != nil {
		return "", err
	}

	return binPath, nil
}

func CanUpdateThisInstallation() bool {
	if IsUnderHomebrew() {
		return true
	}
	binaryPath, err := GetCurrentBinaryPath()
	if err != nil {
		return false
	}
	installDir, err := flyctlInstallDir()
	if err != nil {
		return false
	}

	return strings.HasPrefix(binaryPath, installDir+string(filepath.Separator))
}

func flyctlInstallDir() (string, error) {
	installDir := os.Getenv("FLYCTL_INSTALL")
	if installDir == "" {
		homeDir, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		installDir = filepath.Join(homeDir, ".fly")
	}
	installDirRealpath, err := filepath.EvalSymlinks(installDir)
	if err == nil {
		installDir = installDirRealpath
	}

	return installDir, nil
}

// Relaunch only returns on error
func Relaunch(ctx context.Context, silent bool) error {
	io := iostreams.FromContext(ctx)

	if !silent {
		// Divide between update logging and the output from the actual command the user is running
		fmt.Fprint(io.Out, "\n----\n\n")
	}

	// Wait a bit for the update to take effect.
	// Windows seemed to need this for whatever reason.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(400 * time.Millisecond):
	}

	binPath, err := GetCurrentBinaryPath()
	if err != nil {
		return err
	}

	terminal.Debugf("relaunching %s, found at %s\n", os.Args[0], binPath)

	cmd := exec.Command(binPath, os.Args[1:]...)
	cmd.Stdout = io.Out
	cmd.Stderr = io.ErrOut
	cmd.Stdin = io.In
	cmd.Env = os.Environ()
	cmd.Env = append(cmd.Env, "FLY_NO_UPDATE_CHECK=1")

	// Honor cancellation until the handoff. Once started, the child handles signals itself.
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}

	if err := cmd.Wait(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			os.Exit(exitErr.ExitCode())
		}

		return err
	}

	os.Exit(0)

	return nil
}

// BackgroundUpdate begins an update in the background.
func BackgroundUpdate() error {
	binPath, err := exec.LookPath(os.Args[0])
	if err != nil {
		return err
	}
	terminal.Debugf("launching `%s version update` with binary %s\n", os.Args[0], binPath)

	cmd := exec.Command(binPath, "version", "upgrade")
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.Stdin = nil

	if err := cmd.Start(); err != nil {
		return err
	}

	return nil
}

func NormalizeChannel(channel string) string {
	channel = strings.ToLower(channel)

	return channel
}

// Old install code conflates channels and versions. This fixes it so
// "stable" maps to "latest" while preserving prerelease behavior.
// This will get removed once we're using the new flypkgs API.
func translateChannelForRails(channel string) string {
	switch channel {
	case "pre", "prerelease":
		return "pre"
	default:
		return "latest"
	}
}
