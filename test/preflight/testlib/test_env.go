//go:build integration
// +build integration

package testlib

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/shlex"
	"github.com/oklog/ulid/v2"
	"github.com/pelletier/go-toml/v2"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/iostreams"
)

type FlyctlTestEnv struct {
	t                   testing.TB
	homeDir             string
	workDir             string
	originalAccessToken string
	flyctlBin           string
	orgSlug             string
	primaryRegion       string
	otherRegions        []string
	env                 map[string]string
	history             *cmdHistory // shared with Collect views
	retrying            bool        // set on Collect views: log each command as a retry attempt
	cleaningUp          bool
	noHistoryOnFail     bool
	id                  string
	VMSize              string
}

// cmdHistory is the list of commands a test has run. It lives behind a
// pointer so Collect views share it with the parent env, and it is locked
// because a retry goroutine that outlives an EventuallyWithT call can still
// append to it.
type cmdHistory struct {
	mu      sync.Mutex
	results []*FlyctlResult
}

func (h *cmdHistory) add(r *FlyctlResult) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.results = append(h.results, r)
}

func (h *cmdHistory) snapshot() []*FlyctlResult {
	h.mu.Lock()
	defer h.mu.Unlock()

	return append([]*FlyctlResult(nil), h.results...)
}

const (
	defaultFlyctlCommandTimeout = 5 * time.Minute
	// Leave the runner time to drain command output and report cleanup failures.
	cleanupExitMargin = 2 * time.Second
)

var packageStart = time.Now()

func testDeadline(t testing.TB) (time.Time, bool) {
	// testing.TB does not expose Deadline. Retry views wrap the original test.
	if view, ok := t.(*collectTB); ok {
		t = view.TB
	}
	if test, ok := t.(*testing.T); ok {
		return test.Deadline()
	}

	return time.Time{}, false
}

// Reserve the final minute for cleanup, or half of a short local run. Use a
// fixed cutoff so starting a new command cannot eat into the reserve.
func commandContext(ctx context.Context, t testing.TB, cleaningUp bool) (context.Context, context.CancelFunc) {
	deadline, ok := testDeadline(t)
	if !ok {
		return context.WithCancel(ctx)
	}
	if cleaningUp {
		return context.WithDeadline(ctx, deadline.Add(-cleanupExitMargin))
	}
	reserve := min(time.Minute, deadline.Sub(packageStart)/2)

	return context.WithDeadlineCause(ctx, deadline.Add(-reserve),
		fmt.Errorf("%w (reserving time for cleanup)", context.DeadlineExceeded))
}

func (f *FlyctlTestEnv) OrgSlug() string {
	return f.orgSlug
}

func (f *FlyctlTestEnv) WorkDir() string {
	return f.workDir
}

// SetWorkDir keeps a starter's build context separate from HOME and tool caches.
func (f *FlyctlTestEnv) SetWorkDir(dir string) {
	f.workDir = dir
}

func (f *FlyctlTestEnv) ID() string {
	return f.id
}

func (f *FlyctlTestEnv) PrimaryRegion() string {
	return f.primaryRegion
}

func (f *FlyctlTestEnv) SecondaryRegion() string {
	if len(f.otherRegions) == 0 {
		return ""
	}
	return f.otherRegions[0]
}

func (f *FlyctlTestEnv) OtherRegions() []string {
	return f.otherRegions
}

// Great name I know
func NewTestEnvFromEnvWithEnv(t testing.TB, envVariables map[string]string) *FlyctlTestEnv {
	tempDir := socketSafeTempDir(t)
	regions := selectRegionsFromEnv(t)
	_, noHistoryOnFail := os.LookupEnv("FLY_PREFLIGHT_TEST_NO_PRINT_HISTORY_ON_FAIL")
	testEnv := NewTestEnvFromConfig(t, TestEnvConfig{
		homeDir:         tempDir,
		workDir:         tempDir,
		flyctlBin:       os.Getenv("FLY_PREFLIGHT_TEST_FLYCTL_BINARY_PATH"),
		orgSlug:         os.Getenv("FLY_PREFLIGHT_TEST_FLY_ORG"),
		primaryRegion:   regions.primary,
		otherRegions:    regions.other,
		accessToken:     os.Getenv("FLY_PREFLIGHT_TEST_ACCESS_TOKEN"),
		logLevel:        os.Getenv("FLY_PREFLIGHT_TEST_LOG_LEVEL"),
		noHistoryOnFail: noHistoryOnFail,
		envVariables:    envVariables,
	})
	return testEnv
}

func NewTestEnvFromEnv(t testing.TB) *FlyctlTestEnv {
	tempDir := socketSafeTempDir(t)
	regions := selectRegionsFromEnv(t)
	_, noHistoryOnFail := os.LookupEnv("FLY_PREFLIGHT_TEST_NO_PRINT_HISTORY_ON_FAIL")
	env := NewTestEnvFromConfig(t, TestEnvConfig{
		homeDir:         tempDir,
		workDir:         tempDir,
		flyctlBin:       os.Getenv("FLY_PREFLIGHT_TEST_FLYCTL_BINARY_PATH"),
		orgSlug:         os.Getenv("FLY_PREFLIGHT_TEST_FLY_ORG"),
		primaryRegion:   regions.primary,
		otherRegions:    regions.other,
		accessToken:     os.Getenv("FLY_PREFLIGHT_TEST_ACCESS_TOKEN"),
		logLevel:        os.Getenv("FLY_PREFLIGHT_TEST_LOG_LEVEL"),
		noHistoryOnFail: noHistoryOnFail,
		envVariables:    make(map[string]string),
	})

	// annotate github actions output with cli errors
	env.Setenv("FLY_GHA_ERROR_ANNOTATION", "1")
	env.Setenv("GITHUB_ACTIONS", os.Getenv("GITHUB_ACTIONS"))

	t.Logf("workdir %s", env.workDir)
	return env
}

type TestEnvConfig struct {
	homeDir         string
	workDir         string
	flyctlBin       string
	orgSlug         string
	primaryRegion   string
	otherRegions    []string
	accessToken     string
	logLevel        string
	noHistoryOnFail bool
	envVariables    map[string]string
}

func (t *TestEnvConfig) Setenv(name string, value string) {
	t.envVariables[name] = value
}

func NewTestEnvFromConfig(t testing.TB, cfg TestEnvConfig) *FlyctlTestEnv {
	flyctlBin := cfg.flyctlBin
	if flyctlBin == "" {
		flyctlBin = currentRepoFlyctl()
		if flyctlBin == "" {
			flyctlBin = "fly"
		}
	}
	tryToStopAgentsInOriginalHomeDir(t, flyctlBin)
	// tryToStopAgentsFromPastPreflightTests(t, flyctlBin)
	cfg.Setenv("FLY_ACCESS_TOKEN", cfg.accessToken)
	if cfg.logLevel != "" {
		cfg.Setenv("LOG_LEVEL", cfg.logLevel)
	}
	cfg.Setenv("HOME", cfg.homeDir)
	primaryReg := cfg.primaryRegion
	if primaryReg == "" {
		primaryReg = defaultRegion
	}
	testEnv := &FlyctlTestEnv{
		id:                  ulid.Make().String(),
		history:             &cmdHistory{},
		t:                   t,
		flyctlBin:           flyctlBin,
		primaryRegion:       primaryReg,
		otherRegions:        cfg.otherRegions,
		orgSlug:             cfg.orgSlug,
		homeDir:             cfg.homeDir,
		workDir:             cfg.workDir,
		originalAccessToken: cfg.accessToken,
		noHistoryOnFail:     cfg.noHistoryOnFail,
		env:                 cfg.envVariables,
		VMSize:              os.Getenv("FLY_PREFLIGHT_TEST_VM_SIZE"),
	}
	t.Cleanup(func() {
		testEnv.FlyAllowExitFailure("agent stop")
	})
	testEnv.verifyTestOrgExists(20 * time.Second)
	return testEnv
}

type testingTWrapper interface {
	Cleanup(func())
	Error(args ...any)
	Errorf(format string, args ...any)
	Fail()
	FailNow()
	Failed() bool
	Fatal(args ...any)
	Fatalf(format string, args ...any)
	Helper()
	Log(args ...any)
	Logf(format string, args ...any)
	Name() string
	Setenv(key, value string)
	Skip(args ...any)
	SkipNow()
	Skipf(format string, args ...any)
	Skipped() bool
	TempDir() string
}

// WithTest shares the environment and command history with a subtest.
func (f *FlyctlTestEnv) WithTest(t *testing.T) *FlyctlTestEnv {
	view := *f
	view.t = t
	return &view
}

// Fly runs flyctl and returns the result.
// It fails the test if the command exits with a non-zero status.
func (f *FlyctlTestEnv) Fly(flyctlCmd string, vals ...interface{}) *FlyctlResult {
	if f.VMSize != "" {
		if strings.HasPrefix(flyctlCmd, "machine run ") || strings.HasPrefix(flyctlCmd, "launch ") {
			flyctlCmd += fmt.Sprintf(" --vm-size %s ", f.VMSize)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), defaultFlyctlCommandTimeout)
	defer cancel()

	return f.FlyContextAndConfig(ctx, FlyCmdConfig{}, flyctlCmd, vals...)
}

// FlyAllowExitFailure runs flyctl command and returns the result.
// It does not fail the test even if the command exits with a non-zero status
func (f *FlyctlTestEnv) FlyAllowExitFailure(flyctlCmd string, vals ...interface{}) *FlyctlResult {
	ctx, cancel := context.WithTimeout(context.Background(), defaultFlyctlCommandTimeout)
	defer cancel()

	return f.FlyContextAndConfig(ctx, FlyCmdConfig{NoAssertSuccessfulExit: true}, flyctlCmd, vals...)
}

// FlyBestEffort runs flyctl command with the given timeout and returns the result.
// It does not fail the test because of the command's outcome: a non-zero exit
// is reported by ExitCode, and a command that exceeds the timeout is killed and
// reported with exit code -1. This makes it safe for retry loops and cleanup.
func (f *FlyctlTestEnv) FlyBestEffort(timeout time.Duration, flyctlCmd string, vals ...interface{}) *FlyctlResult {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	return f.FlyContextAndConfig(ctx, FlyCmdConfig{NoAssertSuccessfulExit: true, NoAssertDeadline: true}, flyctlCmd, vals...)
}

type FlyCmdConfig struct {
	stderrObserver         io.Writer
	NoAssertSuccessfulExit bool
	// NoAssertDeadline reports a command that exceeds its context deadline
	// with exit code -1 instead of failing the test.
	NoAssertDeadline bool
}

func (f *FlyctlTestEnv) FlyContextAndConfig(ctx context.Context, cfg FlyCmdConfig, flyctlCmd string, vals ...interface{}) *FlyctlResult {
	argsStr := fmt.Sprintf(flyctlCmd, vals...)
	args, err := shlex.Split(argsStr)
	if err != nil {
		f.Fatalf("failed to parse argStr: %s error: %v", argsStr, err)
	}
	testIostreams, stdIn, stdOut, stdErr := iostreams.Test()
	res := &FlyctlResult{
		t:             f,
		argsStr:       argsStr,
		args:          args,
		cmdStr:        fmt.Sprintf("%s %s", f.flyctlBin, argsStr),
		testIoStreams: testIostreams,
		stdIn:         stdIn,
		stdOut:        stdOut,
		stdErr:        stdErr,
	}
	// Go cancels the test context just before running Cleanup callbacks.
	// A late retry is still foreground work and must stop at that point.
	cleaningUp := f.cleaningUp || (!f.retrying && f.t.Context().Err() != nil)
	ctx, cancel := commandContext(ctx, f.t, cleaningUp)
	defer cancel()
	if f.retrying {
		// EventuallyWithT can leave a tick running after the test has returned.
		stop := context.AfterFunc(f.t.Context(), cancel)
		defer stop()
		if f.t.Context().Err() != nil {
			cancel()
		}
	}
	cmd := exec.CommandContext(ctx, f.flyctlBin, res.args...)
	// A child process may keep stdout or stderr open after flyctl exits.
	cmd.WaitDelay = time.Second

	var env []string

	for key, val := range f.env {
		env = append(env, fmt.Sprintf("%s=%s", key, val))
	}

	cmd.Dir = f.workDir
	cmd.Env = env
	cmd.Stdin = testIostreams.In
	cmd.Stdout = testIostreams.Out
	cmd.Stderr = testIostreams.ErrOut
	if cfg.stderrObserver != nil {
		cmd.Stderr = io.MultiWriter(cmd.Stderr, cfg.stderrObserver)
	}
	start := time.Now()
	err = cmd.Start()
	if err == nil {
		err = cmd.Wait()
	} else if !errors.Is(err, ctx.Err()) {
		f.Fatalf("failed to start command: %s [error]: %s", res.cmdStr, err)
	}
	res.duration = time.Since(start)
	// The process can exit before its last stderr reaches the observer.
	// Preserve a concrete failure even if the observer cancels the context.
	var exitErr *exec.ExitError
	exited := errors.As(err, &exitErr) && exitErr.Exited()
	if err != nil && ctx.Err() != nil && (cfg.stderrObserver == nil || !exited) {
		if !cfg.NoAssertDeadline {
			f.Fatalf("command exceeded its deadline: %s after %s [context error]: %v [stdout]: %s [stderr]: %s", res.cmdStr, res.duration.Round(time.Millisecond), context.Cause(ctx), res.stdOut.String(), res.stdErr.String())
		}
		// Record the timeout in stderr so it travels with the result. This may run
		// in a retry goroutine after the test has finished, where failing the test
		// would panic.
		if errors.Is(ctx.Err(), context.Canceled) {
			fmt.Fprintf(res.stdErr, "\ncommand canceled: %v", context.Cause(ctx))
		} else {
			fmt.Fprintf(res.stdErr, "\ncommand exceeded its deadline: %v", context.Cause(ctx))
		}
		res.exitCode = -1
	} else if errors.Is(err, exec.ErrWaitDelay) && cfg.NoAssertDeadline {
		fmt.Fprintf(res.stdErr, "\ncommand output incomplete: %v", err)
		res.exitCode = -1
	} else if err == nil {
		res.exitCode = 0
	} else if exitErr != nil {
		res.exitCode = exitErr.ExitCode()
	} else {
		f.Fatalf("unexpected error waiting on command: %s [error]: %v", res.cmdStr, err)
	}
	f.history.add(res)
	if f.retrying {
		// Every command inside a retry loop is logged with its exit status and
		// duration, so slow or repeatedly failing retries are visible. Written to
		// stdout rather than t.Logf: this runs on the retry goroutine, which can
		// outlive the test, and t.Logf panics after the test has finished.
		fmt.Printf("    attempt: %s exited %d after %s\n", res.argsStr, res.exitCode, res.duration.Round(time.Millisecond))
	}
	if !cfg.NoAssertSuccessfulExit {
		res.AssertSuccessfulExit()
	}
	return res
}

func (f *FlyctlTestEnv) OverrideAuthAccessToken(newToken string) {
	f.Setenv("FLY_ACCESS_TOKEN", newToken)
}

func (f *FlyctlTestEnv) ResetAuthAccessToken() {
	f.Setenv("FLY_ACCESS_TOKEN", f.originalAccessToken)
}

func (f *FlyctlTestEnv) DebugPrintHistory() {
	f.t.Helper()
	if f.noHistoryOnFail || f.Failed() {
		return
	}
	for i, r := range f.history.snapshot() {
		fmt.Printf("%3d:\n", i+1)
		r.DebugPrintOutput()
	}
}

func (f *FlyctlTestEnv) verifyTestOrgExists(timeout time.Duration) {
	ctx, cancel := context.WithTimeoutCause(context.Background(), timeout,
		fmt.Errorf("verifying preflight organization: %w", context.DeadlineExceeded))
	defer cancel()
	check := *f
	check.env = maps.Clone(f.env)
	check.Setenv("FLY_PREFLIGHT_ORG_CHECK", "1")
	result := check.FlyContextAndConfig(ctx, FlyCmdConfig{}, "orgs list --json")
	var orgMap map[string]string
	result.StdOutJSON(&orgMap)

	// Check if org exists as a key (old format) or as a value (new format)
	found := false
	if _, present := orgMap[f.orgSlug]; present {
		found = true
	} else {
		// Check values for org slug (handles {"personal": "flyctl-ci-preflight"} format)
		for _, v := range orgMap {
			if v == f.orgSlug {
				found = true
				break
			}
		}
	}

	if !found {
		f.Fatalf("could not find org with name '%s' in `%s` output: %s", f.orgSlug, result.cmdStr, result.stdOut.String())
	}
}

// RandomAppName returns a candidate name without scheduling a delete.
func (f *FlyctlTestEnv) RandomAppName() string {
	prefix := os.Getenv("FLY_PREFLIGHT_TEST_APP_PREFIX")
	if prefix == "" {
		prefix = "preflight"
	}

	return randomName(f, prefix)
}

const cleanupProbeTimeout = 15 * time.Second

// CreateRandomAppName also schedules cleanup. Use RandomAppName for config-only names.
func (f *FlyctlTestEnv) CreateRandomAppName() string {
	appName := f.RandomAppName()
	f.cleanupAppIfPresent(appName)
	return appName
}

// Cleanup runs on behalf of the original test, even when a retry created the
// app. A failed Postgres create also needs to delete before the test returns.
func (f *FlyctlTestEnv) cleanupView() *FlyctlTestEnv {
	if f.cleaningUp {
		return f
	}
	view := *f
	if t, ok := f.t.(*collectTB); ok {
		view.t = t.TB
	}
	view.retrying = false
	view.cleaningUp = true

	return &view
}

func (f *FlyctlTestEnv) cleanupAppIfPresent(appName string) {
	f.Cleanup(func() {
		f := f.cleanupView()
		// Allow the two-minute delete plus setup. Leave time for a
		// read if the CLI fails without confirming deletion.
		budget := f.commandBudget(defaultFlyctlCommandTimeout, cleanupExitMargin)
		probe := min(cleanupProbeTimeout, budget/5)
		if err := f.destroyApp(appName, min(150*time.Second, budget-probe)); err != nil {
			if err := f.checkAppAbsent(appName, err, true); err != nil {
				f.t.Error(err)
			}
		}
	})
}

func (f *FlyctlTestEnv) commandBudget(limit, reserve time.Duration) time.Duration {
	if deadline, ok := testDeadline(f.t); ok {
		return min(limit, time.Until(deadline)-reserve)
	}

	return limit
}

var launchedApp = regexp.MustCompile(`(?m)^Created app '([a-z0-9][a-z0-9-]*)' in organization '([^'\r\n]+)'\r?$`)

// LaunchApp registers cleanup only after launch confirms creation in the test
// org. The CLI may choose a different name or fail later during deployment.
// The caller checks the exit status so negative launch tests can use it too.
func (f *FlyctlTestEnv) LaunchApp(args string, vals ...any) *FlyctlResult {
	f.Helper()
	if f.VMSize != "" {
		args += " --vm-size " + f.VMSize
	}
	res := f.FlyBestEffort(defaultFlyctlCommandTimeout, "launch "+args, vals...)
	match := launchedApp.FindStringSubmatch(res.StdOutString())
	if match != nil && match[2] == f.OrgSlug() {
		f.cleanupAppIfPresent(match[1])
	} else {
		// A lost response and a name collision can look alike. Leave
		// unconfirmed creates to the test org's age-based sweeper.
		name := "(generated)"
		if i := slices.Index(res.args, "--name"); i >= 0 && i+1 < len(res.args) {
			name = res.args[i+1]
		}
		f.Logf("launch did not confirm creation for %s in %s, leaving any leftovers to the preflight sweeper", name, f.OrgSlug())
		if res.ExitCode() == 0 {
			f.Fatalf("successful launch did not confirm app creation in %s", f.OrgSlug())
		}
	}
	return res
}

// CleanupApp registers strict cleanup of a known created app.
func (f *FlyctlTestEnv) CleanupApp(app string) {
	f.Cleanup(func() {
		f := f.cleanupView()
		if err := f.destroyApp(app, defaultFlyctlCommandTimeout); err != nil {
			f.t.Error(err)
		}
	})
}

func (f *FlyctlTestEnv) destroyApp(app string, limit time.Duration) error {
	res := f.cleanupView().FlyBestEffort(f.commandBudget(limit, cleanupExitMargin), "apps destroy --yes %s", app)
	f.Logf("cleanup of %s exited %d after %s", app, res.ExitCode(), res.duration.Round(time.Millisecond))
	if res.ExitCode() == 0 {
		return nil
	}

	return fmt.Errorf("cleanup of %s exited %d after %s: %s", app, res.ExitCode(), res.duration.Round(time.Millisecond), res.StdErrString())
}

// Check the exact random name after losing a create or delete response.
// Never replay a delete or accept a taken name as a successful create.
func (f *FlyctlTestEnv) checkAppAbsent(app string, commandErr error, retryTimeout bool) error {
	limit := 10 * time.Second
	if retryTimeout {
		limit = cleanupProbeTimeout
	}
	probe := f.commandBudget(limit, cleanupExitMargin)
	// The CLI runs with an isolated environment. Never send its token to
	// an endpoint inherited only by the parent test process.
	if probe <= 0 || f.env["FLY_ACCESS_TOKEN"] == "" || os.Getenv("FLY_FLAPS_BASE_URL") != f.env["FLY_FLAPS_BASE_URL"] {
		return commandErr
	}
	ctx, cancel := context.WithTimeout(context.Background(), probe)
	defer cancel()
	client, err := flaps.NewWithOptions(ctx, flaps.NewClientOpts{Tokens: tokens.Parse(f.env["FLY_ACCESS_TOKEN"])})
	if err != nil {
		return fmt.Errorf("%w; checking app: %v", commandErr, err)
	}
	// A stalled lookup can return "request canceled" even when the probe
	// timed out. Use the actual deadline and retry only the read, never
	// the delete. Keep a single lookup before retrying app creation.
	first := ctx
	if retryTimeout {
		var stop context.CancelFunc
		first, stop = context.WithTimeout(ctx, probe*2/3)
		defer stop()
	}
	_, err = client.GetApp(first, app)
	if retryTimeout && err != nil && first.Err() == context.DeadlineExceeded && ctx.Err() == nil {
		_, err = client.GetApp(ctx, app)
	}
	switch {
	case errors.Is(err, flaps.ErrFlapsNotFound):
		f.Logf("confirmed %s is absent", app)
		return nil
	case err == nil:
		return fmt.Errorf("%w; app name is still taken", commandErr)
	}

	// Name availability treats a forbidden app as taken. Cleanup needs to
	// distinguish a failed lookup from a successful read of a live app.
	var apiErr *flaps.FlapsError
	if errors.As(err, &apiErr) && apiErr.ResponseStatusCode != 0 {
		code := apiErr.ResponseStatusCode
		return fmt.Errorf("%w; checking app (HTTP %d %s): %v", commandErr, code, http.StatusText(code), err)
	}
	return fmt.Errorf("%w; checking app: %v", commandErr, err)
}

// CreateRandomSpriteName returns a name for a sprite in the test org, and
// destroys any sprite of that name when the test ends. Names have the same
// "preflight-" prefix as apps, which sprite names allow: lowercase letters,
// digits and hyphens.
func (f *FlyctlTestEnv) CreateRandomSpriteName() string {
	prefix := os.Getenv("FLY_PREFLIGHT_TEST_APP_PREFIX")
	if prefix == "" {
		prefix = "preflight"
	}

	name := randomName(f, prefix)
	f.Cleanup(func() {
		f.cleanupView().FlyAllowExitFailure("sprites destroy --yes %s -o %s", name, f.orgSlug)
	})
	return name
}

func (f *FlyctlTestEnv) CreateRandomAppMachines() string {
	appName := f.CreateRandomAppName()
	f.createAppMachines(appName, 5*time.Second).AssertSuccessfulExit()
	return appName
}

func (f *FlyctlTestEnv) createAppMachines(appName string, delay time.Duration) *FlyctlResult {
	const maxAttempts = 3
	for attempt := 1; ; attempt++ {
		result := f.FlyAllowExitFailure("apps create %s --org %s --machines", appName, f.orgSlug)
		if result.ExitCode() == 0 || attempt == maxAttempts {
			return result
		}

		stderr := result.StdErrString()
		// A stream reset can arrive after the server committed the create.
		// Give it time to propagate, then retry only the same, still-free name.
		reset := strings.Contains(stderr, `/v1/apps?wait=true": stream error: stream ID `) &&
			strings.Contains(stderr, "; INTERNAL_ERROR; received from peer")
		if !reset && !strings.Contains(stderr, "Not authorized") && !strings.Contains(stderr, "LimitedAccessTokenConnection") {
			return result
		}

		time.Sleep(delay)
		if reset {
			if err := f.checkAppAbsent(appName, errors.New("app create response lost"), false); err != nil {
				f.Logf("cannot retry creation of %s: %v", appName, err)
				return result
			}
		}
	}
}

func (f *FlyctlTestEnv) MachinesList(appName string) []*fly.Machine {
	time.Sleep(800 * time.Millisecond) // fly m list is eventually consistent, yay!
	cmdResult := f.Fly("machines list --app %s --json", appName)
	cmdResult.AssertSuccessfulExit()
	var machList []*fly.Machine
	cmdResult.StdOutJSON(&machList)
	return machList
}

func (f *FlyctlTestEnv) VolumeList(appName string) []*fly.Volume {
	cmdResult := f.Fly("volume list --app %s --json", appName)
	var list []*fly.Volume
	cmdResult.StdOutJSON(&list)
	return list
}

func (f *FlyctlTestEnv) WriteFile(path string, format string, vals ...any) {
	fn := filepath.Join(f.WorkDir(), path)
	content := fmt.Sprintf(format, vals...)
	if err := os.WriteFile(fn, []byte(content), 0666); err != nil {
		f.Fatalf("error writing to %s: %v", path, err)
	}
}

func (f *FlyctlTestEnv) ReadFile(path string) string {
	fn := filepath.Join(f.WorkDir(), path)
	content, err := os.ReadFile(fn)
	if err != nil {
		f.Fatalf("error reading from %s: %v", path, err)
	}
	return string(content)
}

// WriteFlyToml writes a fly.toml file with the given format and values
func (f *FlyctlTestEnv) WriteFlyToml(format string, vals ...any) {
	f.WriteFile("fly.toml", format, vals...)
}

func (f *FlyctlTestEnv) UnmarshalFlyToml() (res map[string]any) {
	data := f.ReadFile("fly.toml")
	if err := toml.Unmarshal([]byte(data), &res); err != nil {
		f.Fatalf("error parsing fly.toml: %v", err)
	}
	return
}

// implement the testing.TB interface, so we can print history of flyctl command and output when failing
func (f *FlyctlTestEnv) Cleanup(cleanupFunc func()) {
	f.t.Cleanup(cleanupFunc)
}

func (f *FlyctlTestEnv) Error(args ...any) {
	f.t.Helper()
	f.DebugPrintHistory()
	f.t.Error(args...)
}

func (f *FlyctlTestEnv) Errorf(format string, args ...any) {
	f.t.Helper()
	f.DebugPrintHistory()
	f.t.Errorf(format, args...)
}

func (f *FlyctlTestEnv) Fail() {
	f.t.Helper()
	f.DebugPrintHistory()
	f.t.Fail()
}

func (f *FlyctlTestEnv) FailNow() {
	f.t.Helper()
	f.DebugPrintHistory()
	f.t.FailNow()
}

func (f *FlyctlTestEnv) Failed() bool {
	f.t.Helper()
	return f.t.Failed()
}

func (f *FlyctlTestEnv) Fatal(args ...any) {
	f.t.Helper()
	f.DebugPrintHistory()
	f.t.Fatal(args...)
}

func (f *FlyctlTestEnv) Fatalf(format string, args ...any) {
	f.t.Helper()
	f.DebugPrintHistory()
	f.t.Fatalf(format, args...)
}

func (f *FlyctlTestEnv) Helper() {
	f.t.Helper()
}

func (f *FlyctlTestEnv) Log(args ...any) {
	f.t.Helper()
	f.t.Log(args...)
}

func (f *FlyctlTestEnv) Logf(format string, args ...any) {
	f.t.Helper()
	f.t.Logf(format, args...)
}

func (f *FlyctlTestEnv) Name() string {
	return f.t.Name()
}

func (f *FlyctlTestEnv) Setenv(key, value string) {
	f.env[key] = value
}

func (f *FlyctlTestEnv) Skip(args ...any) {
	f.t.Skip(args...)
}

func (f *FlyctlTestEnv) SkipNow() {
	f.t.SkipNow()
}

func (f *FlyctlTestEnv) Skipf(format string, args ...any) {
	f.t.Skipf(format, args...)
}

func (f *FlyctlTestEnv) Skipped() bool {
	return f.t.Skipped()
}

func (f *FlyctlTestEnv) TempDir() string {
	return f.t.TempDir()
}
