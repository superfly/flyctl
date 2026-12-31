package config

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/iostreams"
)

func newSave() (cmd *cobra.Command) {
	const (
		short = "Save an app's config file"
		long  = `Fetch the app's deployed configuration and write it to fly.toml in the
working directory or to the file given with --config. To save to a new
file, specify the app with --app or FLY_APP. --json and --yaml write the
same file name with a .json or .yaml extension instead.

If the file already exists, you're asked before it's overwritten; pass --yes
to overwrite without asking, and without a terminal --yes is required. The
deployed configuration has no [build] section, so when the existing file has
one you're also asked whether to keep it; --yes keeps it.`
	)
	cmd = command.New("save", short, long, runSave,
		command.RequireSession,
		command.RequireAppNameForConfigSave,
	)
	cmd.Args = cobra.NoArgs
	flag.Add(cmd,
		flag.App(),
		flag.AppConfig(),
		flag.Yes(),
		flag.Bool{
			Name:        "json",
			Shorthand:   "j",
			Description: "Output the configuration in JSON format",
		},
		flag.Bool{
			Name:        "yaml",
			Description: "Output the configuration in YAML format",
		},
	)

	return
}

func runSave(ctx context.Context) error {
	var (
		err         error
		appName     = appconfig.NameFromContext(ctx)
		autoConfirm = flag.GetBool(ctx, "yes")
	)

	cfg, err := appconfig.FromRemoteApp(ctx, appName)
	if err != nil {
		return err
	}

	path := state.WorkingDirectory(ctx)
	if flag.IsSpecified(ctx, "config") {
		path = flag.GetString(ctx, "config")
	}
	configfilename, err := appconfig.ResolveConfigFileFromPath(path)
	if err != nil {
		return err
	}

	if flag.GetBool(ctx, "json") {
		configfilename = strings.TrimSuffix(configfilename, filepath.Ext(configfilename)) + ".json"
	} else if flag.GetBool(ctx, "yaml") {
		configfilename = strings.TrimSuffix(configfilename, filepath.Ext(configfilename)) + ".yaml"
	}

	if exists, _ := appconfig.ConfigFileExistsAtPath(configfilename); exists && !autoConfirm {
		confirmation, err := prompt.Confirmf(ctx,
			"An existing configuration file has been found\nOverwrite file '%s'", configfilename)
		if err != nil {
			return err
		}
		if !confirmation {
			return nil
		}
	}

	err = keepPrevSections(ctx, cfg, configfilename)
	if err != nil {
		return err
	}

	return cfg.WriteToDisk(ctx, configfilename)
}

func keepPrevSections(ctx context.Context, currentCfg *appconfig.Config, configPath string) error {
	io := iostreams.FromContext(ctx)

	oldCfg, err := loadPrevConfig(configPath)
	if err != nil {
		return err
	}

	// Check if there's anything to actually copy over
	if oldCfg == nil || oldCfg.Build == nil {
		return nil
	}

	if !flag.GetYes(ctx) {
		fmt.Fprintf(io.Out, "\nSome sections of the config file are not kept remotely, such as the [build] section.\n")

		message := "Would you like to transfer the [build] section from the current config to the new one?"

		confirm, err := prompt.Confirm(ctx, message)
		if err != nil {
			return err
		}
		if !confirm {
			return nil
		}
	}

	// Inherit the [build] section from the local config.
	currentCfg.Build = oldCfg.Build

	return nil
}

func loadPrevConfig(configPath string) (*appconfig.Config, error) {
	cfg, err := appconfig.LoadConfig(configPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}

		return nil, fmt.Errorf("error loading prev config: %w", err)
	}

	return cfg, nil
}
