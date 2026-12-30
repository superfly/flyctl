package appconfig

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/docker/go-units"
	"github.com/google/shlex"
	"github.com/logrusorgru/aurora"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/helpers"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flag/validation"
	"github.com/superfly/flyctl/internal/sentry"
	"github.com/superfly/flyctl/internal/state"
)

var (
	ErrInvalidApplicationConfig = errors.New("invalid app configuration")
	MachinesDeployStrategies    = []string{"canary", "rolling", "immediate", "bluegreen"}
)

func (c *Config) Validate(ctx context.Context) (err error, extra_info string) {
	if c == nil {
		return errors.New("App config file not found"), ""
	}

	validators := []func() (string, error){
		c.validateBuildStrategies,
		c.validateDeploySection,
		c.validateChecksSection,
		c.validateServicesSection,
		c.validateProcessesSection,
		c.validateMountProcesses,
		func() (string, error) { return c.validateMachineConversion(ctx) },
		c.validateComputeMemory,
		c.validateConsoleCommand,
		c.validateMounts,
		c.validateCacheDisks,
		c.validateRestartPolicy,
		c.validateCompression,
	}

	extra_info = fmt.Sprintf("Validating %s\n", c.ConfigFilePath())

	for _, vFunc := range validators {
		info, vErr := vFunc()
		extra_info += info
		if vErr != nil {
			err = vErr
		}
	}

	if c.v2UnmarshalError != nil {
		err = c.v2UnmarshalError
	}

	if err != nil {
		extra_info += fmt.Sprintf("\n   %s%s\n", aurora.Red("✘"), err)

		return errors.New("App configuration is not valid"), extra_info
	}

	extra_info += fmt.Sprintf("%s Configuration is valid\n", aurora.Green("✓"))

	return nil, extra_info
}

// WithoutLocalSources returns a validation copy for operations that don't
// rebuild Machines from project files, such as restarts and remote consoles.
func (c Config) WithoutLocalSources() *Config {
	c.Files = nil
	c.MachineConfig = ""
	if c.Experimental != nil {
		experimental := *c.Experimental
		experimental.MachineConfig = ""
		c.Experimental = &experimental
	}
	if c.Build != nil {
		build := *c.Build
		build.Compose = nil
		c.Build = &build
	}
	// Machines keep their existing mount paths. Still validate the other
	// settings even if a failed deploy stored a mount without a destination.
	c.reuseMachineMounts = true

	return &c
}

func (c *Config) ValidateGroups(ctx context.Context, groups []string) (err error, extraInfo string) {
	if len(groups) == 0 {
		return c.Validate(ctx)
	}
	// Flatten drops mounts for unknown groups. A typo would look like
	// an intentional volume removal to a deploy using --yes.
	if info, err := c.validateMountProcesses(); err != nil {
		return err, info
	}
	var config *Config
	for _, group := range groups {
		config, err = c.Flatten(group)
		if err != nil {
			return
		}
		err, extraInfo = config.Validate(ctx)
		if err != nil {
			return
		}
	}

	return
}

func (c *Config) validateBuildStrategies() (extraInfo string, err error) {
	buildStrats := c.BuildStrategies()
	if len(buildStrats) > 1 {
		// TODO: validate that most users are not affected by this and/or fixing this, then make it fail validation
		msg := fmt.Sprintf("%s more than one build configuration found: [%s]", aurora.Yellow("WARN"), strings.Join(buildStrats, ", "))
		extraInfo += msg + "\n"
		sentry.CaptureException(errors.New(msg))
	}

	return
}

func (c *Config) validateDeploySection() (extraInfo string, err error) {
	if c.Deploy == nil {
		return
	}

	if _, vErr := shlex.Split(c.Deploy.ReleaseCommand); vErr != nil {
		extraInfo += fmt.Sprintf("Can't shell split release command: '%s'\n", c.Deploy.ReleaseCommand)
		err = ErrInvalidApplicationConfig
	}

	if s := c.Deploy.Strategy; s != "" {
		if !slices.Contains(MachinesDeployStrategies, s) {
			extraInfo += fmt.Sprintf(
				"unsupported deployment strategy '%s'; Apps v2 supports the following strategies: %s", s,
				strings.Join(MachinesDeployStrategies, ", "),
			)
			err = ErrInvalidApplicationConfig
		}

		if s == "canary" && len(c.Mounts) > 0 {
			extraInfo += "error canary deployment strategy is not supported when using mounted volumes"
			err = ErrInvalidApplicationConfig
		}
	}

	return
}

func (c *Config) validateChecksSection() (extraInfo string, err error) {
	for name, check := range c.Checks {
		if _, vErr := check.toMachineCheck(); vErr != nil {
			extraInfo += fmt.Sprintf("Can't process top level check '%s': %s\n", name, vErr)
			err = ErrInvalidApplicationConfig
		}
		// minimum interval in flaps is set to 2 seconds.
		if check.Interval != nil && check.Interval.Seconds() < 2 {
			extraInfo += fmt.Sprintf("Check '%s' interval is too short: %s, minimum is 2 seconds\n", name, check.Interval.Duration)
			err = ErrInvalidApplicationConfig
		}

		// max timeout in flaps in set to 60s
		if check.Timeout != nil && check.Timeout.Seconds() > 60 {
			extraInfo += fmt.Sprintf("Check '%s' timeout is too long: %s, maximum is 60 seconds\n", name, check.Timeout.Duration)
			err = ErrInvalidApplicationConfig
		}
	}

	return
}

func (c *Config) validateServicesSection() (extraInfo string, err error) {
	validGroupNames := c.ProcessNames()
	// The following is different than len(validGroupNames) because
	// it can be zero when there is no [processes] section
	processCount := len(c.Processes)

	for _, service := range c.AllServices() {
		switch {
		case len(service.Processes) == 0 && processCount > 1:
			extraInfo += fmt.Sprintf(
				"Service has no processes set but app has %d processes defined; update fly.toml to set processes for each service\n",
				processCount,
			)
			err = ErrInvalidApplicationConfig
		default:
			for _, processName := range service.Processes {
				if !slices.Contains(validGroupNames, processName) {
					extraInfo += fmt.Sprintf(
						"Service specifies '%s' as one of its processes, but no processes are defined with that name; "+
							"update fly.toml [processes] to add '%s' process or remove it from service's processes list\n",
						processName, processName,
					)
					err = ErrInvalidApplicationConfig
				}
			}
		}

		// A service check with no explicit port can still use the platform
		// default. Point out a misplaced check without rejecting that setup.
		hasChecks := len(service.HTTPChecks) > 0 || len(service.TCPChecks) > 0
		if hasChecks && service.InternalPort == 0 && len(service.Ports) == 0 {
			extraInfo += "WARNING: A service defines health checks but has no internal_port. Set internal_port on the matching [[services]] entry.\n"
			if c.HTTPService != nil && len(service.HTTPChecks) > 0 {
				extraInfo += "[[services.http_checks]] does not inherit the port from [http_service]. To check that service, use [[http_service.checks]].\n"
			}
		} else if len(service.Ports) == 0 {
			// XXX: Warn about services without ports instead of hard failing so users have time to
			//      fix fly.toml configuration -- 2024-01-15
			extraInfo += fmt.Sprintf(
				"WARNING: Service must expose at least one port. Add a [[services.ports]] section to fly.toml; " +
					"Check docs at https://docs.fly.io/reference/configuration#services-ports \n " +
					"Validation for _services without ports_ will hard fail after February 15, 2024.",
			)
			// err = ValidationError
		}

		for _, check := range service.TCPChecks {
			extraInfo += validateServiceCheckDurations(check.Interval, check.Timeout, check.GracePeriod, "TCP")
		}

		for _, check := range service.HTTPChecks {
			extraInfo += validateServiceCheckDurations(check.Interval, check.Timeout, check.GracePeriod, "HTTP")
		}
	}

	return extraInfo, err
}

func validateServiceCheckDurations(interval, timeout, gracePeriod *fly.Duration, proto string) (extraInfo string) {
	extraInfo += validateSingleServiceCheckDuration(interval, false, proto, "an interval")
	extraInfo += validateSingleServiceCheckDuration(timeout, false, proto, "a timeout")
	extraInfo += validateSingleServiceCheckDuration(gracePeriod, true, proto, "a grace period")

	return
}

func validateSingleServiceCheckDuration(d *fly.Duration, zeroOK bool, proto, description string) (extraInfo string) {
	switch {
	case d == nil:
		// Do nothing.
	case zeroOK && d.Duration != 0 && d.Duration < time.Second:
		extraInfo += fmt.Sprintf(
			"%s Service %s check has %s that is non-zero and less than 1 second (%v); this will be raised to 1 second\n",
			aurora.Yellow("WARN"), proto, description, d.Duration,
		)
	case !zeroOK && d.Duration < time.Second:
		extraInfo += fmt.Sprintf(
			"%s Service %s check has %s less than 1 second (%v); this will be raised to 1 second\n",
			aurora.Yellow("WARN"), proto, description, d.Duration,
		)
	case d.Duration > time.Minute:
		extraInfo += fmt.Sprintf(
			"%s Service %s check has %s greater than 1 minute (%v); this will be lowered to 1 minute\n",
			aurora.Yellow("WARN"), proto, description, d.Duration,
		)
	}

	return
}

func (c *Config) validateMountProcesses() (extraInfo string, err error) {
	if c.reuseMachineMounts || c.flattened {
		return
	}

	groups := c.ProcessNames()
	for _, mount := range c.Mounts {
		for _, group := range mount.Processes {
			// An empty name selects the default process group.
			if group != "" && !slices.Contains(groups, group) {
				extraInfo += fmt.Sprintf("mount %q references unknown process group %q\n", mount.Source, group)
				err = ErrInvalidApplicationConfig
			}
		}
	}

	return
}

func (c *Config) validateProcessesSection() (extraInfo string, err error) {
	for processName, cmdStr := range c.Processes {
		if cmdStr == "" {
			continue
		}

		_, vErr := shlex.Split(cmdStr)
		if vErr != nil {
			extraInfo += fmt.Sprintf(
				"Could not parse command for '%s' process group; check [processes] section: %s\n",
				processName, vErr,
			)
			err = ErrInvalidApplicationConfig
		}
	}

	return extraInfo, err
}

// PreviewMachineConfig lets validation and launch planning skip overridden
// Machine files before deploy reads file contents from flags.
func (c Config) PreviewMachineConfig(ctx context.Context, group string) (*fly.MachineConfig, error) {
	c.SetWorkingDirectory(state.MaybeWorkingDirectory(ctx))
	if flags, ok := flagctx.Lookup(ctx); ok && c.fileOverrides == nil {
		for _, name := range []string{"file-local", "file-literal", "file-secret"} {
			values, _ := flags.GetStringArray(name)
			for _, value := range values {
				if guest, _, ok := strings.Cut(value, "="); ok {
					c.fileOverrides = append(c.fileOverrides, &fly.File{GuestPath: guest})
				}
			}
		}
	}

	return c.ToMachineConfig(group, nil)
}

func (c *Config) validateMachineConversion(ctx context.Context) (extraInfo string, err error) {
	for _, name := range c.ProcessNames() {
		machine, vErr := c.PreviewMachineConfig(ctx, name)
		if vErr != nil {
			extraInfo += fmt.Sprintf("Converting to machine in process group '%s' will fail because of: %s\n", name, vErr)
			err = ErrInvalidApplicationConfig
		} else if !c.flattened && !c.reuseMachineMounts && len(machine.Mounts) > 1 {
			extraInfo += fmt.Sprintf("group '%s' has more than one [[mounts]] section defined\n", name)
			err = ErrInvalidApplicationConfig
		}
	}

	return
}

// validateComputeMemory warns when a [[vm]] block sets both memory and
// memory_mb to different values. computeToGuest applies memory first and
// then copies the guest fields over it, so memory_mb wins and editing memory
// alone does nothing. The precedence itself is left alone: changing it
// would resize existing Machines on their next deploy. Configs where the
// two agree (every fly.toml written by older fly launch versions) stay
// quiet.
func (c *Config) validateComputeMemory() (extraInfo string, err error) {
	for _, compute := range c.Compute {
		if compute == nil || compute.Memory == "" || compute.MachineGuest == nil || compute.MemoryMB == 0 {
			continue
		}

		mb, vErr := helpers.ParseSize(compute.Memory, units.RAMInBytes, units.MiB)
		if vErr != nil || mb == compute.MemoryMB {
			// An unparsable memory value is already reported by
			// validateMachineConversion.
			continue
		}

		extraInfo += fmt.Sprintf(
			"Warning: [[vm]] sets both memory = %q (%d MB) and memory_mb = %d; memory_mb takes precedence, so memory is ignored. Remove one of them to avoid confusion.\n",
			compute.Memory, mb, compute.MemoryMB,
		)
	}

	return extraInfo, nil
}

func (c *Config) validateConsoleCommand() (extraInfo string, err error) {
	if _, vErr := shlex.Split(c.ConsoleCommand); vErr != nil {
		extraInfo += fmt.Sprintf("Can't shell split console command: '%s'\n", c.ConsoleCommand)
		err = ErrInvalidApplicationConfig
	}

	return
}

func (c *Config) validateMounts() (extraInfo string, err error) {
	if c.flattened && len(c.Mounts) > 1 {
		extraInfo += fmt.Sprintf("group '%s' has more than one [[mounts]] section defined\n", c.defaultGroupName)
		err = ErrInvalidApplicationConfig
	}

	for _, m := range c.Mounts {
		if !c.reuseMachineMounts && strings.TrimSpace(m.Source) == "" {
			extraInfo += fmt.Sprintf("mount at %q has no source. Set source to the volume name in fly.toml\n", m.Destination)
			err = ErrInvalidApplicationConfig
		}

		// The Machines API rejects this too, but only once a deploy creates or
		// updates a Machine, and it calls the field "path".
		if m.Destination == "" && !c.reuseMachineMounts {
			extraInfo += fmt.Sprintf("mount '%s' has no destination; set it to the path to mount the volume at, such as destination = \"/data\"\n", m.Source)
			err = ErrInvalidApplicationConfig
		}

		if m.InitialSize != "" {
			v, vErr := helpers.ParseSize(m.InitialSize, units.FromHumanSize, units.GB)
			switch {
			case vErr != nil:
				extraInfo += fmt.Sprintf("mount '%s' with initial_size '%s' will fail because of: %s\n", m.Source, m.InitialSize, vErr)
				err = ErrInvalidApplicationConfig
			case v < 1:
				extraInfo += fmt.Sprintf("mount '%s' has an initial_size '%s' value which is smaller than 1GB\n", m.Source, m.InitialSize)
				err = ErrInvalidApplicationConfig
			}
		}

		if m.SnapshotRetention != nil && (*m.SnapshotRetention < 1 || *m.SnapshotRetention > 60) {
			extraInfo += fmt.Sprintf("mount '%s' has a snapshot_retention value which is not between 1 and 60 days inclusive\n", m.Source)
			err = ErrInvalidApplicationConfig
		}

		var autoExtendSizeIncrement, autoExtendSizeLimit int
		var vErr error
		if m.AutoExtendSizeIncrement != "" {
			autoExtendSizeIncrement, vErr = helpers.ParseSize(m.AutoExtendSizeIncrement, units.FromHumanSize, units.GB)
			switch {
			case vErr != nil:
				extraInfo += fmt.Sprintf("mount '%s' with auto_extend_size_increment '%s' will fail because of: %s\n", m.Source, m.AutoExtendSizeIncrement, vErr)
				err = ErrInvalidApplicationConfig
			case autoExtendSizeIncrement < 1:
				extraInfo += fmt.Sprintf("mount '%s' has an auto_extend_size_increment '%s' value which is smaller than 1GB\n", m.Source, m.AutoExtendSizeIncrement)
				err = ErrInvalidApplicationConfig
			}
		}
		if m.AutoExtendSizeLimit != "" {
			autoExtendSizeLimit, vErr = helpers.ParseSize(m.AutoExtendSizeLimit, units.FromHumanSize, units.GB)
			switch {
			case vErr != nil:
				extraInfo += fmt.Sprintf("mount '%s' with auto_extend_size_limit '%s' will fail because of: %s\n", m.Source, m.AutoExtendSizeLimit, vErr)
				err = ErrInvalidApplicationConfig
			case autoExtendSizeLimit < 1:
				extraInfo += fmt.Sprintf("mount '%s' has an auto_extend_size_limit '%s' value which is smaller than 1GB\n", m.Source, m.AutoExtendSizeLimit)
				err = ErrInvalidApplicationConfig
			}
		}

		if m.AutoExtendSizeThreshold != 0 || autoExtendSizeIncrement != 0 || autoExtendSizeLimit != 0 {
			if m.AutoExtendSizeThreshold != 0 && autoExtendSizeIncrement == 0 && autoExtendSizeLimit == 0 {
				extraInfo += fmt.Sprintf("mount '%s' auto_extend_size_threshold, auto_extend_size_increment and auto_extend_size_limit must be all defined or none\n", m.Source)
				err = ErrInvalidApplicationConfig
			}
			if m.AutoExtendSizeThreshold < 50 || m.AutoExtendSizeThreshold > 99 {
				extraInfo += fmt.Sprintf("mount '%s' auto_extend_size_threshold must be between 50 and 99\n", m.Source)
				err = ErrInvalidApplicationConfig
			}
			if autoExtendSizeIncrement < 1 || autoExtendSizeIncrement > 100 {
				extraInfo += fmt.Sprintf("mount '%s' auto_extend_size_increment must be between 1GB and 100GB\n", m.Source)
				err = ErrInvalidApplicationConfig
			}
			if autoExtendSizeLimit != 0 && (autoExtendSizeLimit < 1 || autoExtendSizeLimit > 500) {
				extraInfo += fmt.Sprintf("mount '%s' auto_extend_size_limit must be between 1GB and 500GB\n", m.Source)
				err = ErrInvalidApplicationConfig
			}
		}
	}

	return
}

func (c *Config) validateRestartPolicy() (extraInfo string, err error) {
	if c.Restart == nil {
		return
	}

	for _, restart := range c.Restart {
		validGroupNames := c.ProcessNames()

		// first make sure restart.Processes matches a valid process name.
		for _, processName := range restart.Processes {
			if !slices.Contains(validGroupNames, processName) {
				extraInfo += fmt.Sprintf("Restart policy specifies '%s' as one of its processes, but no processes are defined with that name; "+
					"update fly.toml [processes] to add '%s' process or remove it from restart policy's processes list\n",
					processName, processName,
				)
				err = ErrInvalidApplicationConfig
			}
		}

		_, vErr := parseRestartPolicy(restart.Policy)
		if vErr != nil {
			extraInfo += fmt.Sprintf("%s\n", vErr)
			err = ErrInvalidApplicationConfig
		}
	}

	return
}

func (c *Config) validateCompression() (extraInfo string, err error) {
	if c.Build != nil {
		if c.Build.Compression != "" {
			if vErr := validation.ValidateCompressionFlag(c.Build.Compression); vErr != nil {
				extraInfo += fmt.Sprintf("%s\n", vErr.Error())
				err = ErrInvalidApplicationConfig
			}
		}

		if c.Build.CompressionLevel != nil {
			if vErr := validation.ValidateCompressionLevelFlag(*c.Build.CompressionLevel); vErr != nil {
				extraInfo += fmt.Sprintf("%s\n", vErr.Error())
				err = ErrInvalidApplicationConfig
			}
		}
	}

	return
}

func (c *Config) validateCacheDisks() (extraInfo string, err error) {
	for _, disk := range c.CacheDisks {
		for _, group := range disk.Processes {
			if !slices.Contains(c.ProcessNames(), group) {
				extraInfo += fmt.Sprintf("cache_disk references unknown process group %q\n", group)
				err = ErrInvalidApplicationConfig
			}
		}
	}

	return
}
