// Package prompt implements input-related functionality.
package prompt

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/AlecAivazis/survey/v2"
	surveyCore "github.com/AlecAivazis/survey/v2/core"
	"github.com/AlecAivazis/survey/v2/terminal"
	"github.com/mgutz/ansi"
	"github.com/samber/lo"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/cmdutil"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flag/flagnames"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/future"
	"github.com/superfly/flyctl/internal/sort"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

type RegionParams struct {
	Message             string
	ExcludedRegionCodes []string
}

func String(ctx context.Context, dst *string, msg, def string, required bool) error {
	opt, err := newSurveyIO(ctx, msg)
	if err != nil {
		return err
	}

	p := &survey.Input{
		Message: msg,
		Default: def,
	}

	opts := []survey.AskOpt{opt}
	if required {
		opts = append(opts, survey.WithValidator(survey.Required))
	}

	return survey.AskOne(p, dst, opts...)
}

func StringWithHelp(ctx context.Context, dst *string, msg, def, help string, required bool) error {
	opt, err := newSurveyIO(ctx, msg)
	if err != nil {
		return err
	}

	p := &survey.Input{
		Message: msg,
		Help:    help,
		Default: def,
	}

	opts := []survey.AskOpt{opt}
	if required {
		opts = append(opts, survey.WithValidator(survey.Required))
	}

	return survey.AskOne(p, dst, opts...)
}

func Int(ctx context.Context, dst *int, msg string, def int, required bool) error {
	opt, err := newSurveyIO(ctx, msg)
	if err != nil {
		return err
	}

	p := &survey.Input{
		Message: msg,
		Default: strconv.Itoa(def),
	}

	opts := []survey.AskOpt{opt}
	if required {
		opts = append(opts, survey.WithValidator(survey.Required))
	}
	// add a validator to ensure that the input is an integer
	opts = append(opts, survey.WithValidator(func(val any) error {
		_, err := strconv.Atoi(val.(string))
		if err != nil {
			return errors.New("must be an integer")
		}

		return nil
	}))

	return survey.AskOne(p, dst, opts...)
}

func Password(ctx context.Context, dst *string, msg string, required bool) error {
	opt, err := newSurveyIO(ctx, msg)
	if err != nil {
		return err
	}

	p := &survey.Password{
		Message: msg,
	}

	opts := []survey.AskOpt{opt}
	if required {
		opts = append(opts, survey.WithValidator(survey.Required))
	}

	return survey.AskOne(p, dst, opts...)
}

func MultiSelect(ctx context.Context, indices *[]int, msg string, def []int, options ...string) error {
	opt, err := newSurveyIO(ctx, msg)
	if err != nil {
		return err
	}

	p := &survey.MultiSelect{
		Message:  msg,
		Options:  options,
		PageSize: 15,
		Default:  def,
	}

	return survey.AskOne(p, indices, opt)
}

func Select(ctx context.Context, index *int, msg, def string, options ...string) error {
	opt, err := newSurveyIO(ctx, msg)
	if err != nil {
		return err
	}

	p := &survey.Select{
		Message:  msg,
		Options:  options,
		PageSize: 15,
	}

	if def != "" {
		p.Default = def
	}

	return survey.AskOne(p, index, opt)
}

func Confirmf(ctx context.Context, format string, a ...any) (bool, error) {
	return Confirm(ctx, fmt.Sprintf(format, a...))
}

func Confirm(ctx context.Context, message string) (confirm bool, err error) {
	var opt survey.AskOpt
	if opt, err = newSurveyIO(ctx, message); err != nil {
		return
	}

	prompt := &survey.Confirm{
		Message: message,
	}

	err = survey.AskOne(prompt, &confirm, opt)

	return
}

func ConfirmYes(ctx context.Context, message string) (confirm bool, err error) {
	var opt survey.AskOpt
	if opt, err = newSurveyIO(ctx, message); err != nil {
		return
	}

	prompt := &survey.Confirm{
		Message: message,
		Default: true,
	}

	err = survey.AskOne(prompt, &confirm, opt)

	return
}

func ConfirmOverwrite(ctx context.Context, filename string) (confirm bool, err error) {
	var opt survey.AskOpt
	if opt, err = newSurveyIO(ctx, fmt.Sprintf(`Overwrite "%s"?`, filename)); err != nil {
		return
	}

	io := iostreams.FromContext(ctx)
	colorize := io.ColorScheme()
	prompt := &survey.Confirm{
		Message: colorize.Yellow(fmt.Sprintf(`Overwrite "%s"?`, filename)),
	}
	err = survey.AskOne(prompt, &confirm, opt)

	return
}

var ErrNonInteractive = errors.New("prompt: non interactive")

func IsNonInteractive(err error) bool {
	return errors.Is(err, ErrNonInteractive)
}

type NonInteractiveError string

func (e NonInteractiveError) Error() string { return string(e) }

func (NonInteractiveError) Unwrap() error { return ErrNonInteractive }

func isInteractive(ctx context.Context) bool {
	io := iostreams.FromContext(ctx)

	return io.IsInteractive()
}

// cantAsk is the error a prompt returns when there's no one to answer it. It
// quotes the question, so the caller can tell which flag or argument would
// have answered it, and still matches ErrNonInteractive.
func cantAsk(msg string) error {
	msg = strings.TrimSpace(cmdutil.StripANSI(msg))
	// Some prompts are a paragraph; the first line is enough to identify one.
	if first, _, more := strings.Cut(msg, "\n"); more {
		msg = strings.TrimSpace(first) + " ..."
	}
	if msg == "" {
		return NonInteractiveError("can't prompt for input when not running interactively; check --help for a flag or argument that supplies it")
	}

	return NonInteractiveError("can't ask \"" + msg + "\" when not running interactively; check --help for a flag or argument that answers it")
}

func newSurveyIO(ctx context.Context, msg string) (survey.AskOpt, error) {
	io := iostreams.FromContext(ctx)
	if !io.IsInteractive() {
		return nil, cantAsk(msg)
	}

	in, ok := io.In.(terminal.FileReader)
	if !ok {
		return nil, cantAsk(msg)
	}

	out, ok := io.Out.(terminal.FileWriter)
	if !ok {
		return nil, cantAsk(msg)
	}

	surveyCore.TemplateFuncsWithColor["color"] = func(style string) string {
		switch style {
		case "white":
			return ansi.ColorCode("default")
		default:
			return ansi.ColorCode(style)
		}
	}

	return survey.WithStdio(in, out, io.ErrOut), nil
}

// orgRequired is the error Org returns when it can't ask which organization
// to use. Not every command that calls Org registers --org, but config reads
// FLY_ORG for all of them.
func orgRequired(ctx context.Context) error {
	if HasFlag(ctx, flagnames.Org) {
		return NonInteractiveError("an organization must be specified when not running interactively: pass --org <slug> or set FLY_ORG (fly orgs list shows slugs)")
	}

	return NonInteractiveError("an organization must be specified when not running interactively: set FLY_ORG to its slug (fly orgs list shows slugs)")
}

// HasFlag reports whether the running command registers the named flag. It is
// false, rather than a panic, when ctx carries no flags.
func HasFlag(ctx context.Context, name string) bool {
	flags, ok := flagctx.Lookup(ctx)

	return ok && flags.Lookup(name) != nil
}

// Org returns the Organization the user has passed in via flag or prompts the
// user for one.
func Org(ctx context.Context) (*uiex.Organization, error) {
	client := uiexutil.ClientFromContext(ctx)

	slug := config.FromContext(ctx).Organization

	orgs, err := client.ListOrganizations(ctx, false)
	if err != nil {
		return nil, err
	}
	sort.OrganizationsByTypeAndName(orgs)

	io := iostreams.FromContext(ctx)

	switch {
	case slug == "" && len(orgs) == 1 && orgs[0].Personal:
		fmt.Fprintf(io.ErrOut, "automatically selected personal organization: %s\n", orgs[0].Name)

		return &orgs[0], nil
	case slug != "":
		for _, org := range orgs {
			if slug == org.Slug {
				return &org, nil
			}
		}
		for _, org := range orgs {
			if slug == org.RawSlug {
				return &org, nil
			}
		}

		return nil, fmt.Errorf("organization %s not found", slug)
	default:
		switch org, err := SelectOrg(ctx, orgs); {
		case err == nil:
			return org, nil
		case IsNonInteractive(err):
			return nil, orgRequired(ctx)
		default:
			return nil, err
		}
	}
}

func SelectOrg(ctx context.Context, orgs []uiex.Organization) (org *uiex.Organization, err error) {
	var options []string
	for _, org := range orgs {
		personalCallout := ""
		if org.Personal && org.Slug != "personal" {
			personalCallout = " [personal]"
		}
		options = append(options, fmt.Sprintf("%s (%s)%s", org.Name, org.Slug, personalCallout))
	}

	var index int
	if err = Select(ctx, &index, "Select Organization:", "", options...); err == nil {
		org = &orgs[index]
	}

	return
}

// regionRequired is the error Region returns when it can't ask which region
// to use.
func regionRequired(ctx context.Context) error {
	if HasFlag(ctx, "region") {
		return NonInteractiveError("a region must be specified when not running interactively: pass --region <code> (fly platform regions shows codes)")
	}

	return NonInteractiveError("a region must be specified when not running interactively (fly platform regions shows codes)")
}

// regionsRequired is the error MultiRegion returns when it can't ask which
// regions to use.
func regionsRequired(ctx context.Context, flagName string) error {
	if flagName != "" && HasFlag(ctx, flagName) {
		return NonInteractiveError(fmt.Sprintf("regions must be specified when not running interactively: pass --%s with a comma-separated list of region codes (fly platform regions shows codes)", flagName))
	}

	return NonInteractiveError("regions must be specified as a comma-separated list of region codes when not running interactively (fly platform regions shows codes)")
}

type RegionInfo struct {
	Regions []fly.Region
	// DeprecatedRegions are filtered out of Regions, but kept so callers can
	// still offer a deprecated region that is already in use (for example an
	// existing Redis replica) instead of silently dropping it.
	DeprecatedRegions []fly.Region
	DefaultRegion     *fly.Region
}

var (
	regionsOnce   sync.Once
	regionsFuture *future.Future[RegionInfo]
)

// Fetches all Fly regions and app's default region.
// Only the first call to this function will issue an HTTP request using ctx.
// Subsequent calls will return the same future as the first.
// Deprecated regions are automatically filtered out of Regions and returned
// separately in DeprecatedRegions.
func PlatformRegions(ctx context.Context) *future.Future[RegionInfo] {
	regionsOnce.Do(func() {
		regionsFuture = future.Spawn(func() (RegionInfo, error) {
			flapsClient := flapsutil.ClientFromContext(ctx)
			regionData, err := flapsClient.GetRegions(ctx)
			if err != nil {
				return RegionInfo{}, err
			}
			regions := regionData.Regions

			var defaultRegion *fly.Region
			if regionData.Nearest != "" {
				if nearest, ok := lo.Find(regions, func(r fly.Region) bool { return r.Code == regionData.Nearest }); ok {
					defaultRegion = &nearest
				}
			}

			// Filter out deprecated regions, keeping them aside for callers
			// that need to preserve an existing placement in one.
			deprecatedRegions := lo.Filter(regions, func(r fly.Region, _ int) bool {
				return r.Deprecated
			})
			regions = lo.Filter(regions, func(r fly.Region, _ int) bool {
				return !r.Deprecated
			})

			regionInfo := RegionInfo{
				Regions:           regions,
				DeprecatedRegions: deprecatedRegions,
				DefaultRegion:     defaultRegion,
			}

			return regionInfo, err
		})
	})

	return regionsFuture
}

func sortedRegions(ctx context.Context, excludedRegionCodes []string) ([]fly.Region, *fly.Region, error) {
	regionInfo, err := PlatformRegions(ctx).Get()
	if err != nil {
		return nil, nil, err
	}

	regions := regionInfo.Regions
	defaultRegion := regionInfo.DefaultRegion

	if len(excludedRegionCodes) > 0 {
		regions = lo.Filter(regions, func(r fly.Region, _ int) bool {
			return !lo.Contains(excludedRegionCodes, r.Code)
		})
	}

	sort.RegionsByNameAndCode(regions)

	return regions, defaultRegion, err
}

// Region returns the region the user has passed in via flag or prompts the
// user for one.
func MultiRegion(ctx context.Context, msg string, splitPaid bool, currentRegions []string, excludedRegionCodes []string, flagName string) (*[]fly.Region, error) {
	regions, _, err := sortedRegions(ctx, excludedRegionCodes)
	paidOnly := []fly.Region{}
	availableRegions := []fly.Region{}
	if err != nil {
		return nil, err
	}

	if splitPaid {
		for _, region := range regions {
			if region.RequiresPaidPlan {
				paidOnly = append(paidOnly, region)
			} else {
				availableRegions = append(availableRegions, region)
			}
		}

		paidOnly = sortAndCleanRegions(paidOnly, excludedRegionCodes)
		regions = sortAndCleanRegions(availableRegions, excludedRegionCodes)
	}

	// A current region that has since been deprecated is filtered out of the
	// region list above. Put it back so it can be kept: without this, the
	// interactive prompt silently drops it (removing, for example, an
	// existing Redis replica) and passing it via the flag fails with
	// "region X not found". Deprecated regions that aren't already in use
	// stay unselectable.
	if len(currentRegions) > 0 {
		regionInfo, err := PlatformRegions(ctx).Get()
		if err != nil {
			return nil, err
		}

		for _, region := range regionInfo.DeprecatedRegions {
			if lo.Contains(currentRegions, region.Code) &&
				!lo.Contains(excludedRegionCodes, region.Code) &&
				!lo.ContainsBy(regions, func(r fly.Region) bool { return r.Code == region.Code }) {
				regions = append(regions, region)
			}
		}
	}

	regionsList := flag.GetString(ctx, flagName)
	regionCodes := strings.Split(regionsList, ",")

	switch {
	case regionsList != "":
		for i, code := range regionCodes {
			regionCodes[i] = flag.NormalizeRegion(code)
		}
		regionCodes = lo.Compact(regionCodes)

		regionInfo, err := PlatformRegions(ctx).Get()
		if err != nil {
			return nil, err
		}
		// Check against the same regions the result is filtered from, so no
		// requested code is dropped silently. Callers such as fly redis update
		// replace the current set with the result, so a dropped code can remove
		// replicas.
		selectable := append(slices.Clone(regions), paidOnly...)
		for _, code := range regionCodes {
			switch {
			case !lo.ContainsBy(regionInfo.Regions, func(region fly.Region) bool { return region.Code == code }) &&
				!lo.ContainsBy(regionInfo.DeprecatedRegions, func(region fly.Region) bool { return region.Code == code }):
				return nil, fmt.Errorf("region %s not found", code)
			case !lo.ContainsBy(selectable, func(region fly.Region) bool { return region.Code == code }):
				return nil, fmt.Errorf("region %s can't be used for --%s", code, flagName)
			}
		}

		regions = lo.Filter(selectable, func(region fly.Region, _ int) bool {
			return lo.Contains(regionCodes, region.Code)
		})

		return &regions, nil
	default:
		// The selection replaces the whole list. Ask before dropping a
		// current region that won't appear in the prompt.
		hidden := lo.Filter(currentRegions, func(code string, _ int) bool {
			return !lo.ContainsBy(regions, func(r fly.Region) bool { return r.Code == code })
		})
		if len(hidden) > 0 && isInteractive(ctx) {
			remove, err := Confirmf(ctx, "Remove the current regions that are no longer selectable (%s)?", strings.Join(hidden, ", "))
			if err != nil {
				return nil, err
			}
			if !remove {
				return nil, errors.New("region selection canceled")
			}
		}

		switch regions, err := MultiSelectRegion(ctx, msg, paidOnly, regions, currentRegions); {
		case err == nil:
			return &regions, nil
		case IsNonInteractive(err):
			return nil, regionsRequired(ctx, flagName)
		default:
			return nil, err
		}
	}
}

// Region returns the region the user has passed in via flag or prompts the
// user for one.
func Region(ctx context.Context, splitPaid bool, params RegionParams) (*fly.Region, error) {
	regions, defaultRegion, err := sortedRegions(ctx, params.ExcludedRegionCodes)
	paidOnly := []fly.Region{}
	availableRegions := []fly.Region{}
	if err != nil {
		return nil, err
	}

	if splitPaid {
		for _, region := range regions {
			if region.RequiresPaidPlan {
				paidOnly = append(paidOnly, region)
			} else {
				availableRegions = append(availableRegions, region)
			}
		}

		paidOnly = sortAndCleanRegions(paidOnly, params.ExcludedRegionCodes)
		regions = sortAndCleanRegions(availableRegions, params.ExcludedRegionCodes)
	}

	slug := flag.GetRegion(ctx)
	if slug == "" {
		slug = flag.NormalizeRegionList(config.FromContext(ctx).Region)
	}

	switch {
	case slug != "":
		for _, region := range regions {
			if slug == region.Code {
				return &region, nil
			}
		}

		for _, region := range paidOnly {
			if slug == region.Code {
				return nil, fmt.Errorf("region %s requires an organization on a paid plan. See our plans: https://fly.io/pricing", slug)
			}
		}

		return nil, fmt.Errorf("region %s not found", slug)
	default:
		var defaultRegionCode string
		if defaultRegion != nil {
			defaultRegionCode = defaultRegion.Code
		}

		switch region, err := SelectRegion(ctx, params.Message, paidOnly, regions, defaultRegionCode); {
		case err == nil:
			return region, nil
		case IsNonInteractive(err):
			return nil, regionRequired(ctx)
		default:
			return nil, err
		}
	}
}

func sortAndCleanRegions(regions []fly.Region, excludedRegionCodes []string) []fly.Region {
	if len(excludedRegionCodes) > 0 {
		regions = lo.Filter(regions, func(r fly.Region, _ int) bool {
			return !lo.Contains(excludedRegionCodes, r.Code)
		})
	}

	sort.RegionsByNameAndCode(regions)

	return regions
}

func SelectRegion(ctx context.Context, msg string, paid []fly.Region, regions []fly.Region, defaultCode string) (region *fly.Region, err error) {
	var defaultOption string
	var options []string
	if isInteractive(ctx) && len(paid) > 0 {
		io := iostreams.FromContext(ctx)
		fmt.Fprintf(io.ErrOut, "Some regions require a paid plan (%s).\nSee https://fly.io/pricing to choose one.\n\n", strings.Join(lo.Map(paid, func(r fly.Region, _ int) string { return r.Code }), ", "))
	}

	for _, r := range regions {
		option := fmt.Sprintf("%s (%s)", r.Name, r.Code)
		if r.Code == defaultCode {
			defaultOption = option
		}

		options = append(options, option)
	}

	if msg == "" {
		msg = "Select region:"
	}

	var index int
	if err = Select(ctx, &index, msg, defaultOption, options...); err == nil {
		region = &regions[index]
	}

	return
}

func MultiSelectRegion(ctx context.Context, msg string, paid []fly.Region, regions []fly.Region, currentRegions []string) (selectedRegions []fly.Region, err error) {
	var options []string

	var currentIndices []int
	var indices []int

	if isInteractive(ctx) && len(paid) > 0 {
		io := iostreams.FromContext(ctx)
		fmt.Fprintf(io.ErrOut, "Some regions require a paid plan (%s).\nSee https://fly.io/pricing to choose one.\n\n", strings.Join(lo.Map(paid, func(r fly.Region, _ int) string { return r.Code }), ", "))
	}

	for i, r := range regions {
		if lo.Contains(currentRegions, r.Code) {
			currentIndices = append(currentIndices, i)
		}
		option := fmt.Sprintf("%s (%s)", r.Name, r.Code)
		options = append(options, option)
	}

	if msg == "" {
		msg = "Select regions:"
	}

	if err = MultiSelect(ctx, &indices, msg, currentIndices, options...); err == nil {
		for _, index := range indices {
			selectedRegions = append(selectedRegions, regions[index])
		}
	}

	return
}

func SelectVMSize(ctx context.Context, vmSizes []fly.VMSize) (vmSize *fly.VMSize, err error) {
	options := []string{}

	for _, vmSize := range vmSizes {
		if vmSize.MemoryMB < 1024 {
			options = append(options, fmt.Sprintf("%s - CPU Kind: %s, vCPUs: %0.0f Memory: %dMB", vmSize.Name, strings.Title(vmSize.CPUClass), vmSize.CPUCores, vmSize.MemoryMB))
		} else {
			options = append(options, fmt.Sprintf("%s - CPU Kind: %s, vCPUs: %0.0f, Memory: %0.0fGB", vmSize.Name, strings.Title(vmSize.CPUClass), vmSize.CPUCores, vmSize.MemoryGB))
		}
	}

	var index int

	if err := Select(ctx, &index, "Select VM size:", "", options...); err != nil {
		return nil, err
	}

	return &vmSizes[index], nil
}

func SelectAppName(ctx context.Context) (name string, err error) {
	const msg = "Choose an app name (leave blank to generate one):"

	return SelectAppNameWithMsg(ctx, msg)
}

// nameRequired is the error SelectAppName returns when it can't ask for a
// name. It names only the flags the running command registers.
func nameRequired(ctx context.Context) error {
	var ways []string
	if HasFlag(ctx, "name") {
		ways = append(ways, "pass --name <name>")
	}
	if HasFlag(ctx, "generate-name") {
		ways = append(ways, "pass --generate-name to have one made up")
	}
	if len(ways) == 0 {
		return NonInteractiveError("a name must be specified when not running interactively")
	}

	return NonInteractiveError("a name must be specified when not running interactively: " + strings.Join(ways, ", or "))
}

func SelectAppNameWithMsg(ctx context.Context, msg string) (name string, err error) {
	if err = String(ctx, &name, msg, "", false); IsNonInteractive(err) {
		err = nameRequired(ctx)
	}

	return
}
