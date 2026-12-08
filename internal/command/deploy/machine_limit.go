package deploy

import (
	"fmt"
	"regexp"
	"strings"

	fly "github.com/superfly/fly-go"
)

// machineLimitPattern matches the ways flaps says an organization is at its
// Machine limit: the $1 trial and the Free plan name the limit ("is limited
// to 3 Machines", or "1 Machine" should a limit of one use the singular),
// other organizations get "reached its machine limit".
// Limits on a single Machine's size ("limited to 8 CPU cores per Machine") are
// a different refusal and don't match.
var machineLimitPattern = regexp.MustCompile(`limited to \d+ Machines?\b|reached its machine limit`)

// isMachineLimitError reports whether err is flaps refusing to create a
// Machine because the organization already has as many as it may.
func isMachineLimitError(err error) bool {
	return err != nil && machineLimitPattern.MatchString(err.Error())
}

const (
	releaseCommandLimitNote = "The release command runs in its own temporary Machine, which counts towards the limit."
	haLimitHint             = "To create one Machine per process group instead of two, deploy with --ha=false."
	canaryLimitHint         = "A canary deploy creates a temporary extra Machine per process group. To deploy without one, use --strategy rolling."
	bluegreenLimitHint      = "A bluegreen deploy creates a second set of Machines before it removes the first. To replace Machines in place, use --strategy rolling."
	testMachineLimitHint    = "Each machine check runs in its own temporary Machine, which counts towards the limit."
	orgWideLimitNote        = "The limit counts every Machine in the organization, including stopped Machines and Machines in other apps."
)

// machineLimitHint is what to add, on a new line, to a Machine limit error
// from creating one of the app's Machines. advice is the caller's way to need
// one Machine fewer (haLimitHint for a group's second Machine, canaryLimitHint
// for a canary), or empty when it has none: --ha=false doesn't help the first
// Machine of a group. It is empty for any other error.
func machineLimitHint(err error, advice string, hasReleaseCommand bool) string {
	if !isMachineLimitError(err) {
		return ""
	}

	var lines []string
	if advice != "" {
		lines = append(lines, advice)
	}
	if hasReleaseCommand {
		lines = append(lines, releaseCommandLimitNote)
	}
	if len(lines) == 0 {
		return ""
	}

	return "\n" + strings.Join(lines, "\n")
}

// withMachineLimitAdvice adds advice, on a new line, to a Machine limit error.
// Any other error is returned as it is.
func withMachineLimitAdvice(err error, advice string) error {
	if hint := machineLimitHint(err, advice, false); hint != "" {
		return fmt.Errorf("%w%s", err, hint)
	}

	return err
}

// releaseCommandMachineLimitHint is what to add, on a new line, to a Machine
// limit error from creating the release command's Machine. groups are the
// app's process groups that run more than one Machine: --ha=false doesn't
// remove one, so it names the command that does. Without such a group (a
// first deploy has no Machines yet) the limit is used up elsewhere, and fly
// scale count wouldn't help.
func releaseCommandMachineLimitHint(err error, app string, groups []string) string {
	if !isMachineLimitError(err) {
		return ""
	}

	if len(groups) == 0 {
		return "\n" + releaseCommandLimitNote + "\n" + orgWideLimitNote
	}

	counts := "1"
	if len(groups) != 1 || groups[0] != fly.MachineProcessGroupApp {
		for i, g := range groups {
			groups[i] = g + "=1"
		}
		counts = strings.Join(groups, " ")
	}

	return "\n" + releaseCommandLimitNote +
		fmt.Sprintf("\nTo make room for it, run fewer Machines:\n  fly scale count %s --yes -a %s\n", counts, app) +
		"When you deploy a new app, --ha=false creates one Machine per process group instead of two."
}
