package appconfig

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/go-cmp/cmp"
	"github.com/samber/lo"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/terminal"
)

func FromAppAndMachineSet(ctx context.Context, appName string, machines machine.MachineSet) (*Config, string, error) {
	var (
		warnings                  []string
		otherConfigs              []*machineConfigPair
		io                        = iostreams.FromContext(ctx)
		colorize                  = io.ColorScheme()
		tomlCounter               = newFreqCounter[*machineConfigPair]()
		processGroups, warningMsg = processGroupsFromMachineSet(ctx, machines)
	)
	if warningMsg != "" {
		warnings = append(warnings, warningMsg)
	}
	for _, m := range machines.GetMachines() {
		appConfig, machineWarning := fromAppAndOneMachine(ctx, appName, m, processGroups)
		warnings = append(warnings, machineWarning)
		pair := &machineConfigPair{appConfig: appConfig, machine: m}
		// Keep reporting differences for every Machine, but only choose settings
		// from Machines that actually run the selected command and services.
		if !processGroups.matches[m.Machine()] {
			otherConfigs = append(otherConfigs, pair)

			continue
		}
		tomlString, err := appConfig.marshalTOML()
		if err != nil {
			warnings = append(warnings, warning("parse error", "error marshalling synthesized app config to fly.toml file for machine %s", m.Machine().ID))
		} else {
			tomlCounter.Capture(tomlString, pair)
		}
	}
	if len(tomlCounter.items) == 0 {
		return nil, "", fmt.Errorf("could not create a fly.toml from any machines :-(\n%s", strings.Join(warnings, "\n"))
	}
	report := tomlCounter.Report()
	mostCommonConfig := report.mostCommonValues[0].appConfig
	for _, other := range append(otherConfigs, report.otherValues...) {
		diff := configDiff(*other.appConfig, *mostCommonConfig, colorize)
		if diff != "" {
			warnings = append(warnings, warning("fly.toml", `Machine %s currently has a config that will change with the new fly.toml. This is what will change:
%s`, other.machine.Machine().ID, diff))
		}
	}
	finalWarningMsgs := lo.Filter(warnings, func(w string, _ int) bool {
		return strings.TrimSpace(w) != ""
	})
	mostCommonConfig.SetMachinesPlatform()

	return mostCommonConfig, strings.Join(finalWarningMsgs, "\n"), nil
}

// File contents belong in the requested config, never in the warnings printed
// by callers of FromRemoteApp. Strip files from both copies before diffing.
func configDiff(original, saved Config, colorize *iostreams.ColorScheme) string {
	byPath := func(f File) string { return f.GuestPath }
	before, after := lo.KeyBy(original.Files, byPath), lo.KeyBy(saved.Files, byPath)
	original.Files, saved.Files = nil, nil

	var changes []string
	oldTOML, oldErr := original.marshalTOML()
	newTOML, newErr := saved.marshalTOML()
	if oldErr == nil && newErr == nil && !slices.Equal(oldTOML, newTOML) {
		changes = append(changes, prettyDiff(string(oldTOML), string(newTOML), colorize))
	}
	paths := lo.Union(lo.Keys(before), lo.Keys(after))
	slices.Sort(paths)
	for _, path := range paths {
		oldFile, hadFile := before[path]
		newFile, hasFile := after[path]
		switch {
		case !hadFile:
			changes = append(changes, fmt.Sprintf("Add file %q", path))
		case !hasFile:
			changes = append(changes, fmt.Sprintf("Remove file %q", path))
		case !cmp.Equal(oldFile, newFile):
			changes = append(changes, fmt.Sprintf("Change file %q", path))
		}
	}

	return strings.Join(changes, "\n")
}

func prettyDiff(original, new string, colorize *iostreams.ColorScheme) string {
	diff := colorizeDiff(cmp.Diff(original, new), colorize)
	delim := "\"\"\""
	rx := regexp.MustCompile(`(?s)` + regexp.QuoteMeta(delim) + `(.*?)` + regexp.QuoteMeta(delim))
	if match := rx.FindStringSubmatch(diff); len(match) > 0 {
		if block := strings.Trim(match[1], "\n"); block != "" {
			return block
		}
	}

	// cmp only prints a """ block for some texts, such as those without very
	// long lines. Comparing the lines themselves always shows what changed.
	return colorizeDiff(cmp.Diff(strings.Split(original, "\n"), strings.Split(new, "\n")), colorize)
}

func colorizeDiff(diff string, colorize *iostreams.ColorScheme) string {
	diffSlice := strings.Split(diff, "\n")
	var str strings.Builder
	additionReg := regexp.MustCompile(`^\+.*`)
	deletionReg := regexp.MustCompile(`^\-.*`)
	for _, val := range diffSlice {
		vB := []byte(val)

		if additionReg.Match(vB) {
			str.WriteString(colorize.Green(val) + "\n")
		} else if deletionReg.Match(vB) {
			str.WriteString(colorize.Red(val) + "\n")
		} else {
			str.WriteString(val + "\n")
		}
	}

	return str.String()
}

func fromAppAndOneMachine(ctx context.Context, appName string, m machine.LeasableMachine, processGroups *processGroupInfo) (*Config, string) {
	var (
		warningMsg     string
		primaryRegion  string
		statics        []Static
		mounts         []Mount
		topLevelChecks map[string]*ToplevelCheck
	)
	for k, v := range m.Machine().Config.Env {
		if k == "PRIMARY_REGION" || k == "FLY_PRIMARY_REGION" {
			primaryRegion = v

			break
		}
	}
	for _, s := range m.Machine().Config.Statics {
		statics = append(statics, Static{
			GuestPath:     s.GuestPath,
			UrlPrefix:     s.UrlPrefix,
			TigrisBucket:  s.TigrisBucket,
			IndexDocument: s.IndexDocument,
		})
	}
	if len(m.Machine().Config.Mounts) > 0 {
		mount := m.Machine().Config.Mounts[0]
		saved := Mount{
			Source:                  mount.Name,
			Destination:             mount.Path,
			AutoExtendSizeThreshold: mount.ExtendThresholdPercent,
			AutoExtendSizeIncrement: sizeInGB(mount.AddSizeGb),
			AutoExtendSizeLimit:     sizeInGB(mount.SizeGbLimit),
		}
		// The API accepts auto-extend settings that fly.toml does not.
		_, err := (&Config{Mounts: []Mount{saved}, reuseMachineMounts: true}).validateMounts()
		if err != nil || mount.AddSizePercent != 0 {
			saved = Mount{Source: mount.Name, Destination: mount.Path}
			warningMsg += warning("mounts", "Machine %s has volume auto-extend settings that cannot be represented in fly.toml. Deploying the saved configuration will remove them.\n", m.Machine().ID)
		}
		mounts = append(mounts, saved)
	}

	if len(m.Machine().Config.Mounts) > 1 {
		var otherMounts strings.Builder
		for _, mnt := range m.Machine().Config.Mounts {
			fmt.Fprintf(&otherMounts, "    %s (%s)\n", mnt.Path, mnt.Volume)
		}
		warningMsg += warning("mounts", `more than one mount attached to machine %s
fly.toml only supports one mount per machine at this time. These mounts will be removed on the next deploy:
%s
`, m.Machine().ID, otherMounts.String())
	}
	if len(m.Machine().Config.Checks) > 0 {
		topLevelChecks = make(map[string]*ToplevelCheck)
		for checkName, machineCheck := range m.Machine().Config.Checks {
			topLevelChecks[checkName] = topLevelCheckFromMachineCheck(ctx, machineCheck)
		}
	}
	cfg := NewConfig()
	cfg.AppName = appName
	cfg.PrimaryRegion = primaryRegion
	cfg.Env = m.Machine().Config.Env
	cfg.Metrics = []*Metrics{
		{MachineMetrics: m.Machine().Config.Metrics},
	}
	cfg.Statics = statics
	cfg.Mounts = mounts
	if disk := m.Machine().Config.CacheDrive; disk != nil && disk.SizeMB > 0 {
		if disk.Path == "" {
			warningMsg += warning("cache_disk", "Machine %s has a raw cache disk that cannot be represented in fly.toml. Deploying the saved configuration will remove it.\n", m.Machine().ID)
		} else {
			cfg.CacheDisks = []CacheDisk{{Size: strconv.FormatUint(disk.SizeMB, 10) + "mib", Path: disk.Path}}
		}
	}
	cfg.Processes = processGroups.processes
	cfg.Checks = topLevelChecks
	cfg.Services = processGroups.services

	init := m.Machine().Config.Init
	cfg.SwapSizeMB = init.SwapSizeMB
	if len(init.Entrypoint) > 0 || len(init.Exec) > 0 {
		cfg.Experimental = &Experimental{Entrypoint: init.Entrypoint, Exec: init.Exec}
	}
	if stop := m.Machine().Config.StopConfig; stop != nil {
		cfg.KillSignal = stop.Signal
		cfg.KillTimeout = stop.Timeout
	}
	if restart := m.Machine().Config.Restart; restart != nil {
		var ok bool
		if cfg.Restart, ok = restartFromMachineRestart(restart); !ok {
			warningMsg += warning("restart", "Machine %s has a restart policy %q that cannot be represented in fly.toml. Deploying the saved configuration will remove it.\n", m.Machine().ID, restart.Policy)
		}
	}
	for _, f := range m.Machine().Config.Files {
		if f == nil {
			continue
		}
		file, ok := fileFromMachineFile(f)
		if !ok {
			warningMsg += warning("files", "Machine %s has a file at %s that cannot be represented in fly.toml. Deploying the saved configuration will remove it.\n", m.Machine().ID, f.GuestPath)

			continue
		}
		cfg.Files = append(cfg.Files, file)
		cfg.FilesFromMachines = true
	}
	// A top-level [[files]] entry cannot target a particular container.
	for _, container := range m.Machine().Config.Containers {
		if container == nil {
			continue
		}
		for _, f := range container.Files {
			if f != nil {
				warningMsg += warning("files", "The rebuilt fly.toml omits file %q in container %q on Machine %s.\n", f.GuestPath, container.Name, m.Machine().ID)
			}
		}
	}

	return cfg, warningMsg
}

func sizeInGB(size int) string {
	if size == 0 {
		return ""
	}

	return strconv.Itoa(size) + "GB"
}

// restartFromMachineRestart reports false for a policy that fly.toml has no way to describe.
func restartFromMachineRestart(restart *fly.MachineRestart) ([]Restart, bool) {
	var policy RestartPolicy
	switch restart.Policy {
	case fly.MachineRestartPolicyAlways:
		policy = RestartPolicyAlways
	case fly.MachineRestartPolicyOnFailure:
		policy = RestartPolicyOnFailure
	case fly.MachineRestartPolicyNo:
		policy = RestartPolicyNever
	default:
		return nil, *restart == (fly.MachineRestart{})
	}

	return []Restart{{Policy: policy, MaxRetries: restart.MaxRetries}}, true
}

// fileFromMachineFile reports false for a file that fly.toml has no way to
// describe, such as one with binary contents or its own mode.
func fileFromMachineFile(f *fly.File) (File, bool) {
	file := File{GuestPath: f.GuestPath}
	if f.Mode != 0 || f.ImageConfig != nil {
		return file, false
	}
	switch {
	case f.SecretName != nil && *f.SecretName != "":
		file.SecretName = *f.SecretName
	case f.RawValue != nil:
		content, err := base64.StdEncoding.DecodeString(*f.RawValue)
		if err != nil || len(content) == 0 || !utf8.Valid(content) {
			return file, false
		}
		file.RawValue = string(content)
	default:
		return file, false
	}

	return file, true
}

const specialCharsToQuote = "!\"#$&'()*,;<=>?[]\\^`{}|~"

func quotePosixOneWord(w string) string {
	// A single quote cannot be written inside single quotes, so double quote
	// such a word and escape what double quotes would otherwise interpret.
	if strings.ContainsRune(w, '\'') {
		return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, "`", "\\`").Replace(w) + `"`
	}

	var builder strings.Builder
	needToQuote := false
	needSingleQuotes := false
	for _, c := range w {
		builder.WriteRune(c)
		if strings.ContainsRune(specialCharsToQuote, c) {
			needSingleQuotes = true
			needToQuote = true
		}
		if unicode.IsSpace(c) {
			needToQuote = true
		}
	}
	if needToQuote && needSingleQuotes {
		return fmt.Sprintf("'%s'", builder.String())
	} else if needToQuote {
		return fmt.Sprintf(`"%s"`, builder.String())
	} else {
		return builder.String()
	}
}

func quotePosixWords(words []string) []string {
	var quoted []string
	for _, w := range words {
		q := quotePosixOneWord(w)
		// An empty argument has to be written out, or it is lost when the
		// command is split again.
		if q == "" && len(words) > 1 {
			q = `""`
		}
		quoted = append(quoted, q)
	}

	return quoted
}

func processGroupsFromMachineSet(ctx context.Context, ms machine.MachineSet) (*processGroupInfo, string) {
	var (
		warningMsg     string
		processGroups  = &processGroupInfo{}
		counter        = newFreqCounter[machine.LeasableMachine]()
		serviceCounter = newFreqCounter[machine.LeasableMachine]()
	)

	if ms.IsEmpty() {
		return nil, "No machines configured for this app"
	}

	for _, m := range ms.GetMachines() {
		cmdWords := quotePosixWords(m.Machine().Config.Init.Cmd)
		cmd := strings.Join(cmdWords, " ")
		counter.Capture(cmd, m)
	}
	report := counter.Report()
	if report.mostCommon != "" {
		processGroups.processes = make(map[string]string)
		processGroups.processes[fly.MachineProcessGroupApp] = report.mostCommon
	}
	if len(report.otherValues) > 0 {
		var otherMachineIds []string
		for _, m := range report.otherValues {
			otherMachineIds = append(otherMachineIds, m.Machine().ID)
		}
		var otherCmds strings.Builder
		for _, cmd := range report.others {
			if cmd == "" {
				cmd = "(no CMD override)"
			}
			fmt.Fprintf(&otherCmds, "    %s\n", cmd)
		}
		warningMsg += warning("processes", `Found these additional commands on some machines. Consider adding process groups to your fly.toml and run machines with those process groups.
For more info please see: https://docs.fly.io/reference/configuration#the-processes-section
Machine IDs that were not saved to fly.toml: %s
CMD overrides on those Machines:
%s
`, strings.Join(otherMachineIds, ", "), otherCmds.String())
		warningMsg += "\n"
	}

	for _, m := range report.mostCommonValues {
		err := serviceCounter.Capture(m.Machine().Config.Services, m)
		if err != nil {
			terminal.Errorf("Failure processing machines: %v (skipping config for machine %s)\n", err, m.Machine().ID)
		}
	}
	serviceReport := serviceCounter.Report()
	processGroups.matches = make(map[*fly.Machine]bool, len(serviceReport.mostCommonValues))
	for _, m := range serviceReport.mostCommonValues {
		processGroups.matches[m.Machine()] = true
	}
	processes := lo.Keys(processGroups.processes)
	for _, service := range serviceReport.mostCommonValues[0].Machine().Config.Services {
		processGroups.services = append(processGroups.services, *serviceFromMachineService(ctx, service, processes))
	}
	if len(serviceReport.otherValues) > 0 {
		var otherMachineIds []string
		for _, m := range serviceReport.otherValues {
			otherMachineIds = append(otherMachineIds, m.Machine().ID)
		}
		otherServices := make(map[string]struct{})
		for _, m := range serviceReport.otherValues {
			if len(m.Machine().Config.Services) == 0 {
				otherServices["    (no services)\n"] = struct{}{}
			}
			for _, s := range m.Machine().Config.Services {
				if len(s.Ports) == 0 {
					otherServices[fmt.Sprintf("    %s internal port %d\n", s.Protocol, s.InternalPort)] = struct{}{}
				}
				for _, p := range s.Ports {
					// A port has either Port, or StartPort and EndPort.
					if p.Port != nil && *p.Port > 0 {
						otherServices[fmt.Sprintf("    %s:%d -> %d\n", s.Protocol, *p.Port, s.InternalPort)] = struct{}{}
					} else if p.StartPort != nil && p.EndPort != nil && *p.StartPort > 0 {
						otherServices[fmt.Sprintf("    %s:%d-%d -> %d\n", s.Protocol, *p.StartPort, *p.EndPort, s.InternalPort)] = struct{}{}
					}
				}
			}
		}
		otherServicesString := strings.Join(lo.Keys(otherServices), "")
		warningMsg += warning("services", `Found different services on some other machines. Consider adding [[services]] block to fly.toml to support them.
For more info please see: https://docs.fly.io/reference/configuration#the-services-sections
Machine IDs with different services: %s
Other services:
%s
`, strings.Join(otherMachineIds, ", "), otherServicesString)
		warningMsg += "\n"
	}

	return processGroups, warningMsg
}

type machineConfigPair struct {
	appConfig *Config
	machine   machine.LeasableMachine
}

type itemCount[T any] struct {
	count          int
	originalValues []T
}

type freqCounter[T any] struct {
	items map[string]*itemCount[T]
}

func newFreqCounter[T any]() *freqCounter[T] {
	return &freqCounter[T]{
		items: make(map[string]*itemCount[T]),
	}
}

func (c *freqCounter[T]) Capture(valueForComparison any, originalValue T) error {
	var key string
	switch valueForComparison := valueForComparison.(type) {
	case string:
		key = valueForComparison
	case []byte:
		key = string(valueForComparison)
	default:
		b, err := json.Marshal(valueForComparison)
		if err != nil {
			return fmt.Errorf("count json marshal %v error: %w", valueForComparison, err)
		}
		key = string(b)
	}
	if _, present := c.items[key]; !present {
		c.items[key] = &itemCount[T]{}
	}
	c.items[key].count += 1
	c.items[key].originalValues = append(c.items[key].originalValues, originalValue)

	return nil
}

func (c *freqCounter[T]) Report() *report[T] {
	var (
		highest int
		rep     = &report[T]{}
	)
	for val, item := range c.items {
		// Break ties consistently across repeated saves of the same Machines.
		if item.count > highest || (item.count == highest && val < rep.mostCommon) {
			highest = item.count
			rep.mostCommon = val
			rep.mostCommonValues = item.originalValues
		}
	}
	for val, item := range c.items {
		if val != rep.mostCommon {
			rep.others = append(rep.others, val)
			rep.otherValues = append(rep.otherValues, item.originalValues...)
		}
	}

	return rep
}

type report[T any] struct {
	mostCommon       string
	mostCommonValues []T
	others           []string
	otherValues      []T
}

type processGroupInfo struct {
	matches   map[*fly.Machine]bool
	processes map[string]string
	services  []Service
}

func warning(section, msg string, vals ...any) string {
	w := fmt.Sprintf("WARNING [%s]: ", section)
	var prefix strings.Builder
	prefix.WriteString("\n")
	for range w {
		prefix.WriteString(" ")
	}
	for i, l := range strings.Split(fmt.Sprintf(msg, vals...), "\n") {
		if i > 0 {
			w += prefix.String()
		}
		w += l
	}

	return w
}
