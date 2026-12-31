package deploy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/distribution/reference"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/build/imgsrc"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/containerconfig"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/projectfile"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

type composeSource struct {
	image      string
	contextDir string
	dockerfile string
	args       map[string]string
	target     string
}

// Only replace implicit Dockerfile discovery. Explicit Fly image and build
// strategies still supply the deployment image, including for a Compose build.
func selectComposeSource(ctx context.Context, cfg *appconfig.Config) (composeSource, error) {
	b := cfg.Build
	if b == nil || b.Compose == nil || b.Image != "" || b.Dockerfile != "" ||
		b.Builder != "" || len(b.Buildpacks) != 0 || b.Builtin != "" ||
		flag.GetString(ctx, "image") != "" || flag.GetString(ctx, "dockerfile") != "" || flag.GetBool(ctx, "nixpacks") {
		return composeSource{}, nil
	}
	cfg.SetWorkingDirectory(state.WorkingDirectory(ctx))
	path, err := cfg.DetectComposeFile()
	if err != nil {
		return composeSource{}, err
	}
	if b.Compose.File == "" {
		cfg.DetectedComposeFile = path
	}
	project := projectfile.WorkingDirectory(state.WorkingDirectory(ctx))
	doc, err := containerconfig.ReadComposeFile(project, path)
	if err != nil {
		return composeSource{}, err
	}
	if len(doc.Services) == 0 {
		return composeSource{}, fmt.Errorf("no services defined in compose file")
	}

	var build any
	var placeholder bool
	for name, service := range doc.Services {
		switch {
		case service.Build != nil:
			if build != nil {
				return composeSource{}, fmt.Errorf("only one service can specify build")
			}
			build = service.Build
		case service.Image == ".":
			placeholder = true
		default:
			if err := imgsrc.ValidateRemoteImageReference(service.Image); err != nil {
				return composeSource{}, fmt.Errorf("compose service %q: %w", name, err)
			}
		}
	}
	if build != nil {
		base, _ := filepath.Split(path)
		return composeBuildSource(ctx, project, base, build)
	}
	if placeholder || b.DockerBuildTarget != "" || flag.GetString(ctx, "build-target") != "" {
		return composeSource{}, nil
	}

	// A project Dockerfile may supply tools for commands that run
	// separately from the Compose containers. Preserve that image.
	hasCommand := needsCommandImage(ctx, cfg)
	if imgsrc.ResolveDockerfile(state.WorkingDirectory(ctx)) != "" {
		if hasCommand {
			return composeSource{}, nil
		}
		keep, err := keepComposeConsoleImage(ctx, cfg.AppName)
		if err != nil {
			return composeSource{}, err
		}
		if keep {
			fmt.Fprintln(iostreams.FromContext(ctx).ErrOut, "Building the project Dockerfile to preserve the release image for fly console.")
			return composeSource{}, nil
		}
	}

	// The release needs one image even though each container has its own.
	// Never run commands in a service chosen just by sort order.
	primary, ok := doc.Services["app"]
	if !ok {
		if hasCommand && len(doc.Services) > 1 && !flag.GetBuildOnly(ctx) {
			return composeSource{}, fmt.Errorf("specify --image for commands or Machine checks when multiple Compose services have no app service")
		}
		primary = doc.Services[slices.Min(slices.Collect(maps.Keys(doc.Services)))]
	}

	return composeSource{image: primary.Image}, nil
}

var errUnknownComposeImage = errors.New("cannot determine the previous Compose console image. Deploy once with --dockerfile Dockerfile for project tools or --image <service-image> for a prebuilt service")

// An ephemeral console uses the release image even without console_command.
// Preserve a separate project image without guessing from today's service tags.
func keepComposeConsoleImage(ctx context.Context, appName string) (bool, error) {
	client := uiexutil.ClientFromContext(ctx)
	release, err := uiexutil.LatestRelease(ctx, client, appName)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err != nil {
		return false, fmt.Errorf("checking the previous Compose release image: %w", err)
	}

	if release == nil {
		return false, nil
	}

	recovery := composeRecovery{appName: appName}
	var machines []*fly.Machine
	if incompleteComposeRelease(release) {
		machines, err = flapsutil.ClientFromContext(ctx).List(ctx, appName, "")
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if err != nil {
			return false, fmt.Errorf("checking deployed Compose Machines: %w", err)
		}
		release, err = recovery.deployedRelease(ctx, client, release, machines, true)
		if err != nil {
			return false, err
		}
		if release == nil {
			// An incomplete release can have reached Machines that are now gone.
			return false, errUnknownComposeImage
		}
	}
	if role := release.Config.Build.ComposeProjectImage; role != nil {
		return *role, nil
	}

	// A separate console image can come from any registry. Compare it
	// with the services that actually ran in that release.
	role, err := recovery.legacyImage(ctx, release, machines)
	if err != nil {
		return false, err
	}

	return role != nil && *role, nil
}

type composeRecovery struct {
	appName          string
	sawLaunchMachine bool
}

func (recovery *composeRecovery) retainedMachines(ctx context.Context, key, value string) ([]*fly.Machine, error) {
	query := url.Values{"include_deleted": {"true"}, "metadata." + key: {value}}
	machines, err := flapsutil.ClientFromContext(ctx).List(ctx, recovery.appName, query.Encode())
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("checking the previous Compose service images: %w", err)
	}

	// A Machine may identify itself as managed even if its incomplete
	// config can't establish which release reached it.
	for _, m := range machines {
		if m != nil && m.IsFlyAppsPlatform() && !m.IsReleaseCommandMachine() && !m.IsFlyAppsConsole() {
			recovery.sawLaunchMachine = true
			break
		}
	}

	return machines, nil
}

// A rollout can scale to zero even if its final status update was lost. Recover
// the image choice before a new release severs the link to those Machines.
func (recovery *composeRecovery) legacyImage(ctx context.Context, release *uiex.Release, machines []*fly.Machine) (*bool, error) {
	if !incompleteComposeRelease(release) && release.ID != "" {
		retained, err := recovery.retainedMachines(ctx, fly.MachineConfigMetadataKeyFlyReleaseId, release.ID)
		if err != nil {
			return nil, err
		}
		machines = append(machines, retained...)
	}
	if role, err := composeMachineImage(release, machines); role != nil || err != nil {
		return role, err
	}
	if release.Config.NonCompose {
		return nil, nil
	}

	return nil, errUnknownComposeImage
}

// A rollout can reach Machines and lose its final status update. If a later
// attempt also fails, the last completed release can predate the deployed one.
func (recovery *composeRecovery) deployedRelease(ctx context.Context, client uiexutil.Client, latest *uiex.Release, machines []*fly.Machine, compose bool) (*uiex.Release, error) {
	deployed := make(map[string]bool)
	for _, m := range machines {
		if m == nil || !m.IsFlyAppsPlatform() || temporaryDeployMachine(m) || awaitingCutover(m) {
			continue
		}
		if m.Config == nil && len(m.GetConfig().Containers) == 0 {
			continue
		}
		id := m.GetMetadataByKey(fly.MachineConfigMetadataKeyFlyReleaseId)
		if id == "" {
			continue
		}
		if id == latest.ID {
			return latest, nil
		}
		deployed[id] = true
	}
	var current *uiex.Release
	if compose {
		var err error
		current, err = client.GetCurrentRelease(ctx, recovery.appName)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil && len(deployed) == 0 {
			return nil, fmt.Errorf("checking the last completed Compose release: %w", err)
		}
		if err == nil && current != nil && len(deployed) == 1 && deployed[current.ID] {
			return current, nil
		}
	}

	// The API orders releases newest first. Match actual IDs, since a
	// Machine can lack a version and concurrent releases can share one.
	const historyLimit = 25
	history, err := client.ListReleases(ctx, recovery.appName, historyLimit)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("checking Compose release history: %w", err)
	}
	if !compose && !hasComposeHistory(history) {
		return nil, nil
	}

	// An update can apply before health checks fail, cancellation or a lost
	// status write. Check retained app Machines once for the entire retry chain.
	var retained []*fly.Machine
	if len(deployed) == 0 {
		retained, err = recovery.retainedMachines(ctx, fly.MachineConfigMetadataKeyFlyPlatformVersion, fly.MachineFlyPlatformVersion2)
		if err != nil {
			return nil, err
		}
	}
	for i, r := range history {
		if r.Status == "complete" || deployed[r.ID] {
			return &history[i], nil
		}
		if len(deployed) > 0 || r.Status == "pending" {
			continue
		}
		role, err := composeMachineImage(&r, retained)
		if err != nil {
			return nil, err
		}
		if role != nil {
			r.Config.Build.ComposeProjectImage = role

			return &r, nil
		}
		// A running release can be a successful rollout whose records
		// expired. Its marker alone cannot establish whether it reached a Machine.
		if r.Status == "running" {
			return nil, errUnknownComposeImage
		}
	}
	if len(deployed) == 0 && len(history) < historyLimit {
		return current, nil
	}
	// Don't guess from Machine order if neither the deployed nor the
	// completed release is in the bounded history.
	return nil, errUnknownComposeImage
}

// A failed switch away from Compose can hide [build.compose] in the
// latest config. Look back only as far as the most recent completed release.
func hasComposeHistory(history []uiex.Release) bool {
	for _, r := range history {
		if r.Config.Compose || r.Config.Build.ComposeProjectImage != nil {
			return true
		}
		if r.Status == "complete" {
			break
		}
	}

	return false
}

func appImage(ctx context.Context, appName, image string) reference.Named {
	ref, err := reference.ParseNormalizedNamed(image)
	if err != nil || ref.Name() != config.FromContext(ctx).RegistryHost+"/"+appName {
		return nil
	}

	return ref
}

func incompleteComposeRelease(release *uiex.Release) bool {
	return release != nil && release.Status != "" && release.Status != "complete"
}

// Temporary Machines never establish which image served the app.
func composeReleaseMachine(m *fly.Machine, release *uiex.Release) bool {
	if m == nil || release.ID == "" || m.GetMetadataByKey(fly.MachineConfigMetadataKeyFlyReleaseId) != release.ID ||
		!m.IsAppsV2() || temporaryDeployMachine(m) {
		return false
	}

	if !incompleteComposeRelease(release) {
		return true
	}
	if m.IsActive() {
		return !awaitingCutover(m)
	}
	// Rollback may delete even an uncordoned green. Only ordinary app
	// Machines establish that the update took effect after scale-down.
	return release.DeploymentStrategy != uiex.DeploymentStrategyBluegreen && !m.Cordoned && !stagedLaunch(m) && len(m.GetConfig().Containers) > 0
}

// A failed rollout can leave a green Machine or a staged replacement
// cordoned before it starts serving. A stopped app Machine still counts.
func awaitingCutover(m *fly.Machine) bool {
	return m.Cordoned && stagedLaunch(m)
}

func stagedLaunch(m *fly.Machine) bool {
	replacement := m.GetMetadataByKey(composeReplacementReleaseKey)

	return m.GetMetadataByKey(flyctlBGLaunchIDMetadataKey) != "" ||
		(replacement != "" && replacement == m.GetMetadataByKey(fly.MachineConfigMetadataKeyFlyReleaseId))
}

func temporaryDeployMachine(m *fly.Machine) bool {
	return m.IsReleaseCommandMachine() || m.HasProcessGroup(fly.MachineProcessGroupFlyAppConsole) ||
		m.HasProcessGroup(fly.MachineProcessGroupFlyAppTestMachineCommand) || m.GetMetadataByKey("fly_canary") == "true"
}

// A machine_config can also define multiple containers without Compose.
func (md *machineDeployment) usesMachineConfig() bool {
	cfg := md.appConfig

	return cfg != nil && (cfg.Build == nil || cfg.Build.Compose == nil) &&
		(cfg.MachineConfig != "" || (cfg.Experimental != nil && cfg.Experimental.MachineConfig != ""))
}

// Restarts clone the deployed Machines. A config reconstructed from them
// can lack [build], so save the image choice while the evidence is available.
func (md *machineDeployment) restartImage(ctx context.Context, release *uiex.Release, recovery *composeRecovery) (string, *bool, error) {
	role := release.Config.Build.ComposeProjectImage
	machineConfig := role == nil && md.usesMachineConfig()
	if (role != nil || machineConfig) && !incompleteComposeRelease(release) {
		return release.ImageRef, role, nil
	}

	compose := role != nil || release.Config.Compose || (md.appConfig != nil && md.appConfig.Build != nil && md.appConfig.Build.Compose != nil)
	var machines []*fly.Machine
	for _, lm := range md.machineSet.GetMachines() {
		m := lm.Machine()
		machines = append(machines, m)
		if mc := m.GetConfig(); !machineConfig && mc != nil && len(mc.Containers) > 0 {
			compose = true
		}
	}
	if !compose && (!incompleteComposeRelease(release) || len(machines) > 0 && !machineConfig) {
		return release.ImageRef, nil, nil
	}
	if incompleteComposeRelease(release) {
		previous, err := recovery.deployedRelease(ctx, md.uiexClient, release, machines, compose)
		if err != nil {
			return "", nil, err
		}
		if !compose && (previous == nil || !previous.Config.Compose && previous.Config.Build.ComposeProjectImage == nil) {
			return release.ImageRef, nil, nil
		}
		if previous == nil {
			return "", nil, nil
		}
		release = previous
	}
	role = release.Config.Build.ComposeProjectImage
	if role == nil {
		// Older clients can drop the marker and leave an empty build section.
		var err error
		role, err = composeMachineImage(release, machines)
		if err == nil && role == nil && !release.Config.NonCompose {
			role, err = recovery.legacyImage(ctx, release, machines)
		}
		if err != nil {
			return "", nil, err
		}
	}

	return release.ImageRef, role, nil
}

// A marker is authoritative once a Machine establishes the release.
// For older releases, all usable Machine configs must agree.
func composeMachineImage(release *uiex.Release, machines []*fly.Machine) (*bool, error) {
	var configs []*fly.MachineConfig
	for _, m := range machines {
		if !composeReleaseMachine(m, release) {
			continue
		}
		mc := m.GetConfig()
		if (m.Config == nil || mc.Image == "") && len(mc.Containers) == 0 {
			continue
		}
		configs = append(configs, mc)
	}

	if len(configs) > 0 && release.Config.Build.ComposeProjectImage != nil {
		return release.Config.Build.ComposeProjectImage, nil
	}
	role := composeConfigImage(release.ImageRef, configs)
	if len(configs) > 0 && role == nil {
		return nil, errUnknownComposeImage
	}

	return role, nil
}

func composeConfigImage(image string, configs []*fly.MachineConfig) *bool {
	var role *bool
	for _, mc := range configs {
		project := composeProjectImage(image, mc.Containers)
		if project == nil || (role != nil && *role != *project) {
			return nil
		}
		// Older restarts could register the image of a failed deploy while
		// cloning the previous Machine. Both must agree on the image's role.
		if mc.Image != "" && mc.Image != image {
			actual := composeProjectImage(mc.Image, mc.Containers)
			if actual == nil || *actual != *project {
				return nil
			}
		}
		role = project
	}

	return role
}

func composeProjectImage(image string, containers []*fly.ContainerConfig) *bool {
	previous, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return nil
	}
	for _, c := range containers {
		if c == nil || c.Image == "" {
			return nil
		}
		if matchesComposeImage(previous, c.Image) {
			return new(false)
		}
	}

	return new(len(containers) > 0)
}

// Classify the actual deployment image, including --image and manifest
// deploys, before provisioning IPs or volumes. A build service uses ".".
func (md *machineDeployment) setComposeImageRole(ctx context.Context) error {
	cfg := md.appConfig
	if cfg == nil || cfg.Build == nil || cfg.Build.Compose == nil || cfg.IsStoredRelease() || md.restartOnly {
		return nil
	}
	path, err := cfg.DetectComposeFile()
	if err != nil {
		return err
	}
	doc, err := containerconfig.ReadComposeFile(projectfile.WorkingDirectory(state.MaybeWorkingDirectory(ctx)), path)
	if err != nil {
		return err
	}
	ref, err := reference.ParseNormalizedNamed(md.img)
	if err != nil {
		return nil
	}
	for _, service := range doc.Services {
		if service.Build != nil || service.Image == "." || matchesComposeImage(ref, service.Image) {
			md.composeProjectImage = new(false)
			return nil
		}
	}
	md.composeProjectImage = new(true)

	return nil
}

// Prepare the release without changing the config used for Machines or manifests.
func (md *machineDeployment) releaseDefinition() any {
	cfg := md.appConfig
	if md.restartOnly && cfg != nil && cfg.FilesFromMachines {
		// Restarts reuse each Machine's files. Don't turn deploy-time overrides
		// into app-wide declarations when the stored release was unavailable.
		release := *cfg
		release.Files = nil
		cfg = &release
	}
	if md.composeProjectImage == nil || cfg == nil {
		return cfg
	}
	type definition appconfig.Config
	type build struct {
		*appconfig.Build
		uiex.ReleaseBuild
	}

	return struct {
		definition
		Build build `json:"build"`
	}{
		definition: definition(*cfg),
		Build:      build{cfg.Build, uiex.ReleaseBuild{ComposeProjectImage: md.composeProjectImage}},
	}
}

// A Docker Hub service can be resolved through the mirror or the primary
// registry. Compare the repository without rewriting the actual image.
func composeImageName(ref reference.Named) string {
	switch host := reference.Domain(ref); host {
	case "registry-1.docker.io", "registry.hub.docker.com", "docker-hub-mirror.fly.io":
		path := reference.Path(ref)
		if host == "registry-1.docker.io" && !strings.Contains(path, "/") {
			path = "library/" + path
		}
		return "docker.io/" + path
	default:
		return ref.Name()
	}
}

// A release can pin a digest while the service still names only the tag.
func matchesComposeImage(previous reference.Named, service string) bool {
	ref, err := reference.ParseNormalizedNamed(service)
	if err != nil || composeImageName(ref) != composeImageName(previous) {
		return false
	}
	prevDigest, prevPinned := previous.(reference.Digested)
	serviceDigest, servicePinned := ref.(reference.Digested)
	if prevPinned && servicePinned {
		return prevDigest.Digest() == serviceDigest.Digest()
	}
	prevTag, prevTagged := reference.TagNameOnly(previous).(reference.NamedTagged)
	serviceTag, serviceTagged := reference.TagNameOnly(ref).(reference.NamedTagged)

	return prevTagged && serviceTagged && prevTag.Tag() == serviceTag.Tag()
}

func needsCommandImage(ctx context.Context, cfg *appconfig.Config) bool {
	if cfg.ConsoleCommand != "" {
		return true
	}
	if !flag.GetBool(ctx, "skip-release-command") &&
		((cfg.Deploy != nil && cfg.Deploy.ReleaseCommand != "") || appconfig.SeedCommandFromContext(ctx) != "") {
		return true
	}
	usesAppImage := func(check *appconfig.ServiceMachineCheck) bool {
		return check != nil && check.Image == ""
	}
	if slices.ContainsFunc(cfg.MachineChecks, usesAppImage) {
		return true
	}
	for _, service := range cfg.AllServices() {
		if slices.ContainsFunc(service.MachineChecks, usesAppImage) {
			return true
		}
	}

	return false
}

func composeBuildSource(ctx context.Context, project projectfile.Directory, base string, build any) (composeSource, error) {
	dir, file := ".", "Dockerfile"
	var explicitFile bool
	var source composeSource
	switch v := build.(type) {
	case string:
		dir = v
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(v)) {
			if strings.HasPrefix(key, "x-") {
				continue
			}
			value := v[key]
			// These settings were ignored by fly deploy. Keep existing builds
			// working without claiming to honor a different network or build source.
			if key == "cache_from" || key == "cache_to" || key == "labels" || (key == "network" && value == "default") {
				fmt.Fprintf(iostreams.FromContext(ctx).ErrOut, "Warning: fly deploy ignores Compose build.%s.\n", key)
				continue
			}
			if key == "args" {
				args, err := composeBuildArgs(value)
				if err != nil {
					return composeSource{}, err
				}
				source.args = args

				continue
			}
			s, ok := value.(string)
			if !ok {
				return composeSource{}, fmt.Errorf("expected a string for Compose build.%s", key)
			}
			switch key {
			case "target":
				source.target = s
			case "context":
				dir = s
			case "dockerfile":
				file = s
				explicitFile = true
			default:
				return composeSource{}, fmt.Errorf("unsupported Compose build option %q", key)
			}
		}
	default:
		return composeSource{}, fmt.Errorf("expected a path or mapping for Compose build")
	}
	contextDir, err := project.BuildPath(base, dir, true)
	if err != nil {
		return composeSource{}, fmt.Errorf("Compose build context: %w", err)
	}
	dockerfile, err := project.BuildPath(contextDir, file, false)
	// Match imgsrc.ResolveDockerfile for implicit names only.
	if !explicitFile && errors.Is(err, os.ErrNotExist) {
		if lower, lowerErr := project.BuildPath(contextDir, "dockerfile", false); !errors.Is(lowerErr, os.ErrNotExist) {
			dockerfile, err = lower, lowerErr
		}
	}
	if err != nil {
		return composeSource{}, fmt.Errorf("Compose Dockerfile: %w", err)
	}

	source.contextDir = contextDir
	source.dockerfile = dockerfile

	return source, nil
}

// Compose accepts both a mapping and a list of NAME=VALUE strings.
// Leave valueless arguments unset so Dockerfile defaults still apply.
func composeBuildArgs(value any) (map[string]string, error) {
	args := make(map[string]string)
	switch v := value.(type) {
	case map[string]any:
		for name, raw := range v {
			if name == "" || strings.Contains(name, "=") {
				return nil, fmt.Errorf("invalid Compose build argument name")
			}
			switch raw.(type) {
			case nil:
				continue
			case string, bool, int, int64, uint64, float64:
				args[name] = fmt.Sprint(raw)
			default:
				return nil, fmt.Errorf("expected a scalar value for Compose build argument %q", name)
			}
		}
	case []any:
		for _, item := range v {
			entry, ok := item.(string)
			name, val, set := strings.Cut(entry, "=")
			if !ok || name == "" {
				return nil, fmt.Errorf("expected NAME or NAME=VALUE in Compose build.args")
			}
			if set {
				args[name] = val
			} else {
				delete(args, name)
			}
		}
	default:
		return nil, fmt.Errorf("expected a mapping or list for Compose build.args")
	}

	return args, nil
}

var composeVariable = regexp.MustCompile(`\$[{_a-zA-Z]`)

// Compose escapes a literal dollar with a second dollar. Leave unresolved
// expressions to Dockerfile defaults instead of reading the host environment.
func composeLiteral(value string) (string, bool) {
	if composeVariable.MatchString(strings.ReplaceAll(value, "$$", "")) {
		return "", false
	}

	return strings.ReplaceAll(value, "$$", "$"), true
}

func (s composeSource) applyBuildDefaults(ctx context.Context, opts *imgsrc.ImageOptions) {
	out := iostreams.FromContext(ctx).ErrOut
	if opts.Target == "" && s.target != "" {
		target, ok := composeLiteral(s.target)
		if !ok {
			fmt.Fprintln(out, "Warning: fly deploy does not expand variables in the Compose build target. Use --build-target to select a stage.")
		}
		opts.Target = target
	}
	for _, key := range slices.Sorted(maps.Keys(s.args)) {
		name, ok := composeLiteral(key)
		if !ok {
			fmt.Fprintln(out, "Warning: skipping a Compose build argument with a variable in its name. Use --build-arg to supply it.")
			continue
		}
		if _, set := opts.BuildArgs[name]; set {
			continue
		}
		value, ok := composeLiteral(s.args[key])
		if !ok {
			fmt.Fprintf(out, "Warning: skipping Compose build argument %q because fly deploy does not expand variables. Use --build-arg to supply it.\n", name)
			continue
		}
		opts.BuildArgs[name] = value
	}
}
