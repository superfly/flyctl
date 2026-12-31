package launch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/samber/lo"
	"github.com/superfly/flyctl/gql"
	"github.com/superfly/flyctl/helpers"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/appsecrets"
	"github.com/superfly/flyctl/internal/command/launch/plan"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/scanner"
)

func (state *launchState) setupGitHubActions(ctx context.Context, appName string) error {
	if flag.GetBool(ctx, "no-github-workflow") || flag.GetString(ctx, "from") != "" {
		return nil
	}

	state.sourceInfo.Files = append(state.sourceInfo.Files, state.sourceInfo.GitHubActions.Files...)

	// The deploy token is for an app; with --no-create-app there isn't one yet.
	if state.sourceInfo.GitHubActions.Secrets && !noCreateApp(ctx) {
		ios := iostreams.FromContext(ctx)
		colorize := ios.ColorScheme()
		quiet := plan.GetPlanStep(ctx) != ""

		gh, err := exec.LookPath("gh")
		if err != nil {
			if !quiet {
				printDeployTokenSteps(ios.Out, colorize)
			}

			return nil
		}

		token, err := state.createGitHubDeployToken(ctx, appName)
		if err != nil {
			if ctx.Err() != nil {
				return err
			}

			// The app exists by now, so this mustn't fail the launch: the
			// workflow works once the secret is set by hand. Plan steps get
			// the warning too, so their caller knows the secret isn't set.
			fmt.Fprintln(ios.ErrOut, colorize.WarningIcon(), colorize.Yellow(fmt.Sprintf("Couldn't create a deploy token for GitHub Actions: %v", err)))
			if !quiet {
				if errors.Is(err, errCantCreateTokens) {
					fmt.Fprintln(ios.ErrOut, needTokenThatCanCreateTokens())
				}
				printDeployTokenSteps(ios.ErrOut, colorize)
			}

			return nil
		}

		if !quiet {
			fmt.Fprintln(ios.Out, "Setting FLY_API_TOKEN secret in GitHub repository settings")
		}
		cmd := exec.CommandContext(ctx, gh, "secret", "set", "FLY_API_TOKEN")
		cmd.Stdin = strings.NewReader(token)
		cmd.Stderr = ios.ErrOut
		if err := cmd.Run(); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}

			fmt.Fprintln(ios.ErrOut, colorize.WarningIcon(), colorize.Yellow(fmt.Sprintf("Couldn't set the FLY_API_TOKEN secret in GitHub repository settings: %v", err)))
			if !quiet {
				printDeployTokenSteps(ios.ErrOut, colorize)
			}
		}
	}

	return nil
}

// errCantCreateTokens is the API refusing CreateLimitedAccessToken, which it
// does for tokens that can't create tokens, such as deploy tokens.
var errCantCreateTokens = errors.New("the token you're using isn't allowed to create tokens")

// needTokenThatCanCreateTokens says how to run the manual steps with a token
// that can: a token in the environment overrides the one fly auth login saves.
func needTokenThatCanCreateTokens() string {
	for _, key := range []string{config.AccessTokenEnvKey, config.APITokenEnvKey} {
		if os.Getenv(key) != "" {
			return fmt.Sprintf("%s is set; without it, logged in as yourself (`fly auth login`):", key)
		}
	}

	return "Logged in as yourself (`fly auth login`), not with a deploy token:"
}

// createGitHubDeployToken creates the deploy token GitHub Actions deploys the
// app with.
func (state *launchState) createGitHubDeployToken(ctx context.Context, appName string) (string, error) {
	org, err := state.Org(ctx)
	if err != nil {
		return "", err
	}

	resp, err := gql.CreateLimitedAccessToken(
		ctx,
		flyutil.ClientFromContext(ctx).GenqClient(),
		appName,
		org.ID,
		"deploy",
		&gql.LimitedAccessTokenOptions{
			"app_id": appName,
		},
		"999999h",
	)
	if err != nil {
		// The API says "input:3:2: createLimitedAccessToken Not authorized to
		// access this createlimitedaccesstoken".
		if strings.Contains(err.Error(), "Not authorized") {
			return "", errCantCreateTokens
		}

		return "", err
	}

	return resp.CreateLimitedAccessToken.LimitedAccessToken.TokenHeader, nil
}

// printDeployTokenSteps says how to give GitHub Actions a deploy token when
// launch can't set one up itself.
func printDeployTokenSteps(w io.Writer, colorize *iostreams.ColorScheme) {
	fmt.Fprintln(w, "Run", colorize.Purple("`fly tokens create deploy -x 999999h`"), "to create a token and set it as the FLY_API_TOKEN secret in your GitHub repository settings")
	fmt.Fprintln(w, "See https://docs.github.com/en/actions/security-guides/using-secrets-in-github-actions")
	fmt.Fprintln(w)
}

// satisfyScannerBeforeDb performs operations that the scanner requests that must be done before databases are created
func (state *launchState) satisfyScannerBeforeDb(ctx context.Context) error {
	if err := state.scannerCreateFiles(ctx); err != nil {
		return err
	}
	if err := state.scannerCreateSecrets(ctx); err != nil {
		return err
	}

	return nil
}

// satisfyScannerBeforeLaunch runs approved project commands before flyctl
// creates any remote resources for the launch.
func (state *launchState) satisfyScannerBeforeLaunch(ctx context.Context) error {
	if state.sourceInfo == nil {
		return nil
	}
	if state.sourceInfo.PreLaunchCallback != nil {
		if err := state.sourceInfo.PreLaunchCallback(); err != nil {
			return err
		}
	}
	for _, cmd := range state.sourceInfo.PreLaunchCommands {
		if err := execInitCommand(ctx, state.workingDir, cmd); err != nil {
			return err
		}
	}

	return nil
}

// satisfyScannerBeforeDb performs operations that the scanner requests that must be done after databases are created
func (state *launchState) satisfyScannerAfterDb(ctx context.Context) error {
	if err := state.scannerRunCallback(ctx); err != nil {
		return err
	}
	if err := state.scannerRunInitCommands(ctx); err != nil {
		return err
	}
	if err := state.scannerSetAppconfig(ctx); err != nil {
		return err
	}

	return nil
}

func shouldOverwriteScannerFile(ctx context.Context, path string) bool {
	io := iostreams.FromContext(ctx)
	if flag.GetBool(ctx, "now") {
		fmt.Fprintf(io.Out, "You specified --now, so not overwriting %s\n", path)
		return false
	}
	if flag.GetBool(ctx, "yes") {
		fmt.Fprintf(io.Out, "You specified --yes, overwriting %s\n", path)
		return true
	}
	confirm, err := prompt.ConfirmOverwrite(ctx, path)
	if prompt.IsNonInteractive(err) {
		fmt.Fprintf(io.Out, "Not overwriting %s when not running interactively; pass --yes to overwrite it\n", path)
	}

	return confirm && err == nil
}

func writeDjangoDockerignore(ctx context.Context, path string, contents []byte) error {
	// Create exclusively so a dangling symlink never counts as a missing file.
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		_, err = file.Write(contents)
		return errors.Join(err, file.Close())
	}
	if !errors.Is(err, fs.ErrExist) {
		return err
	}

	overwrite := shouldOverwriteScannerFile(ctx, path)
	var info fs.FileInfo
	if overwrite {
		info, err = os.Lstat(path)
	} else {
		// An existing symlink to a regular file is fine to keep.
		info, err = os.Stat(path)
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("cannot generate %s: expected a regular file", path)
	}
	if !overwrite {
		return nil
	}
	// Replace the directory entry without following links after confirmation.
	return helpers.WriteFileAtomically(path, contents, info.Mode().Perm())
}

func (state *launchState) scannerCreateFiles(ctx context.Context) error {
	if state.sourceInfo == nil {
		return nil
	}

	for _, f := range state.sourceInfo.Files {
		path := filepath.Join(state.workingDir, f.Path)
		if state.sourceInfo.Family == "Django" && f.Path == ".dockerignore" {
			if err := writeDjangoDockerignore(ctx, path, f.Contents); err != nil {
				return err
			}
			continue
		}
		if helpers.FileExists(path) && !shouldOverwriteScannerFile(ctx, path) {
			continue
		}

		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}

		perms := 0o600
		if strings.Contains(string(f.Contents), "#!") {
			perms = 0o700
		}

		if err := os.WriteFile(path, f.Contents, fs.FileMode(perms)); err != nil {
			return err
		}
	}

	return nil
}

func (state *launchState) scannerCreateSecrets(ctx context.Context) error {
	if state.sourceInfo == nil || len(state.sourceInfo.Secrets) == 0 {
		return nil
	}

	var err error
	io := iostreams.FromContext(ctx)
	secrets := map[string]string{}

	for _, secret := range state.sourceInfo.Secrets {
		val := ""

		switch {
		case secret.Generate != nil:
			if val, err = secret.Generate(); err != nil {
				return fmt.Errorf("could not generate random string: %w", err)
			}
		case secret.Value != "":
			val = secret.Value
		default:
			message := fmt.Sprintf("Set secret %s:", secret.Key)
			err = prompt.StringWithHelp(ctx, &val, message, "", secret.Help, false)
			if err != nil && !errors.Is(err, prompt.ErrNonInteractive) {
				return err
			}
		}
		if val != "" {
			secrets[secret.Key] = val
		}
	}

	if len(secrets) > 0 && noCreateApp(ctx) {
		// There's no app to set them on yet. Generated values aren't shown:
		// any fresh random value works.
		keys := lo.Keys(secrets)
		sort.Strings(keys)
		fmt.Fprintf(io.Out, "Set these secrets once the app exists, with `fly secrets set NAME=VALUE -a %s`: %s\n", state.Plan.AppName, strings.Join(keys, ", "))

		return nil
	}

	if len(secrets) > 0 {
		flapsClient := flapsutil.ClientFromContext(ctx)
		err := appsecrets.Update(ctx, flapsClient, state.Plan.AppName, secrets, nil)
		if err != nil {
			return err
		}
		fmt.Fprintf(io.Out, "Set secrets on %s: %s\n", state.Plan.AppName, strings.Join(lo.Keys(secrets), ", "))
	}

	return nil
}

func (state *launchState) scannerRunCallback(ctx context.Context) error {
	if state.sourceInfo == nil || state.sourceInfo.Callback == nil {
		return nil
	}

	state.sourceInfo.NonInteractive = !iostreams.FromContext(ctx).CanPromptSubprocess()
	err := state.sourceInfo.Callback(state.Plan.AppName, state.sourceInfo, state.Plan, flag.ExtraArgsFromContext(ctx))

	if state.sourceInfo.MergeConfig != nil {
		if err == nil {
			cfg, err := appconfig.LoadConfig(state.sourceInfo.MergeConfig.Name)
			if err == nil {
				// In theory, any part of the configuration could be merged here, but for now
				// we will only copy over the processes, release command, env, volume, and statics
				if state.sourceInfo.Processes == nil {
					state.sourceInfo.Processes = cfg.Processes
				}

				if state.sourceInfo.ReleaseCmd == "" && cfg.Deploy != nil {
					state.sourceInfo.ReleaseCmd = cfg.Deploy.ReleaseCommand
				}

				if state.sourceInfo.SeedCmd == "" && cfg.Deploy != nil {
					state.sourceInfo.SeedCmd = cfg.Deploy.SeedCommand
				}

				if len(cfg.Env) > 0 {
					if len(state.sourceInfo.Env) == 0 {
						state.sourceInfo.Env = cfg.Env
					} else {
						clone := maps.Clone(state.sourceInfo.Env)
						maps.Copy(clone, cfg.Env)
						state.sourceInfo.Env = clone
					}
				}

				// A framework's generated mount (e.g. SQLite) takes precedence
				// over a default inferred from an existing Dockerfile.
				if len(cfg.Mounts) > 0 && (len(state.sourceInfo.Volumes) == 0 || state.sourceInfo.DockerfilePath != "") {
					state.sourceInfo.Volumes = []scanner.Volume{cfg.Mounts[0]}
				}

				if len(state.sourceInfo.Statics) == 0 && len(cfg.Statics) > 0 {
					state.sourceInfo.Statics = cfg.Statics
				}
			}
		}

		if state.sourceInfo.MergeConfig.Temporary {
			_ = os.Remove(state.sourceInfo.MergeConfig.Name)
		}
	}

	return err
}

func (state *launchState) scannerRunInitCommands(ctx context.Context) error {
	if state.sourceInfo != nil && len(state.sourceInfo.InitCommands) > 0 {
		for _, cmd := range state.sourceInfo.InitCommands {
			if err := execInitCommand(ctx, state.workingDir, cmd); err != nil {
				return err
			}
		}
	}

	if state.sourceInfo != nil && state.sourceInfo.PostInitCallback != nil {
		if err := state.sourceInfo.PostInitCallback(); err != nil {
			return err
		}
	}

	return nil
}

func execInitCommand(ctx context.Context, workingDir string, command scanner.InitCommand) error {
	return execInitCommandWithLookPath(ctx, workingDir, command, exec.LookPath)
}

func execInitCommandWithLookPath(ctx context.Context, workingDir string, command scanner.InitCommand, lookPath func(string) (string, error)) (err error) {
	io := iostreams.FromContext(ctx)

	binary, err := lookPath(command.Command)
	if err != nil {
		return fmt.Errorf("%s not found in $PATH - make sure app dependencies are installed and try again", command.Command)
	}
	fmt.Fprintln(io.Out, command.Description)

	attempts := max(command.Attempts, 1)
	// Run a requested generator command, for example to generate a Dockerfile.
	var cmd *exec.Cmd
	for range attempts {
		cmd = exec.CommandContext(ctx, binary, command.Args...)
		cmd.Dir = workingDir
		cmd.Stdin = io.In
		cmd.Stdout = io.Out
		cmd.Stderr = io.ErrOut
		if err = cmd.Run(); err == nil {
			return nil
		}
	}

	return fmt.Errorf("failed running %s: %w ", cmd.String(), err)
}

func (state *launchState) scannerSetAppconfig(ctx context.Context) error {
	srcInfo := state.sourceInfo
	appConfig := state.appConfig

	// Complete the appConfig
	if srcInfo == nil {
		return nil
	}

	if srcInfo.HttpCheckPath != "" {
		appConfig.SetHttpCheck(srcInfo.HttpCheckPath, srcInfo.HttpCheckHeaders)
	}

	if srcInfo.Concurrency != nil {
		appConfig.SetConcurrency(srcInfo.Concurrency["soft_limit"], srcInfo.Concurrency["hard_limit"])
	}

	for envName, envVal := range srcInfo.Env {
		switch envVal {
		case "APP_FQDN":
			appConfig.SetEnvVariable(envName, appConfig.AppName+".fly.dev")
		case "APP_URL":
			appConfig.SetEnvVariable(envName, "https://"+appConfig.AppName+".fly.dev")
		default:
			appConfig.SetEnvVariable(envName, envVal)
		}
	}

	if len(srcInfo.Statics) > 0 {
		var appStatics []appconfig.Static
		for _, s := range srcInfo.Statics {
			appStatics = append(appStatics, appconfig.Static{
				GuestPath: s.GuestPath,
				UrlPrefix: s.UrlPrefix,
			})
		}
		appConfig.SetStatics(appStatics)
	}

	// A copied or edited mount takes precedence over Dockerfile defaults.
	if len(srcInfo.Volumes) > 0 && (srcInfo.DockerfilePath == "" || len(appConfig.Mounts) == 0) {
		var appVolumes []appconfig.Mount
		for _, v := range srcInfo.Volumes {
			appVolumes = append(appVolumes, appconfig.Mount{
				Source:                  v.Source,
				Destination:             v.Destination,
				AutoExtendSizeThreshold: v.AutoExtendSizeThreshold,
				AutoExtendSizeIncrement: v.AutoExtendSizeIncrement,
				AutoExtendSizeLimit:     v.AutoExtendSizeLimit,
			})
		}
		appConfig.SetMounts(appVolumes)
	}

	if len(srcInfo.Processes) > 0 {
		for procName, procCommand := range srcInfo.Processes {
			appConfig.SetProcess(procName, procCommand)

			// if processes are defined, associate HTTPService with the app service
			// (if defined) or the first service if no app service is defined.
			if appConfig.HTTPService != nil &&
				(procName == "app" || appConfig.HTTPService.Processes == nil) {
				appConfig.HTTPService.Processes = []string{procName}
			}
		}
	}

	if srcInfo.ReleaseCmd != "" {
		appConfig.SetReleaseCommand(srcInfo.ReleaseCmd)
	}

	if srcInfo.SeedCmd != "" {
		// no V1 compatibility for this feature so bypass setters
		appConfig.Deploy.SeedCommand = srcInfo.SeedCmd
	}

	if srcInfo.DockerCommand != "" {
		appConfig.SetDockerCommand(srcInfo.DockerCommand)
	}

	if srcInfo.ConsoleCommand != "" {
		// no V1 compatibility for this feature so bypass setters
		appConfig.ConsoleCommand = srcInfo.ConsoleCommand
	}

	if srcInfo.DockerEntrypoint != "" {
		appConfig.SetDockerEntrypoint(srcInfo.DockerEntrypoint)
	}

	if srcInfo.KillSignal != "" {
		appConfig.SetKillSignal(srcInfo.KillSignal)
	}

	// Append any requested Dockerfile entries
	if len(srcInfo.DockerfileAppendix) > 0 {
		if err := appendDockerfileAppendix(srcInfo.DockerfileAppendix); err != nil {
			return fmt.Errorf("failed appending Dockerfile appendix: %w", err)
		}
	}

	if len(srcInfo.BuildArgs) > 0 {
		if appConfig.Build == nil {
			appConfig.Build = &appconfig.Build{}
		}
		// Explicitly configured values take precedence over scanner defaults.
		args := maps.Clone(srcInfo.BuildArgs)
		maps.Copy(args, appConfig.Build.Args)
		appConfig.Build.Args = args
	}

	return nil
}
