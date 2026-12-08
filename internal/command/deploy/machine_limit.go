package deploy

import (
	"regexp"
	"strings"
)

// machineLimitPattern matches the ways flaps says an organization is at its
// Machine limit: the $1 trial and the Free plan name the limit ("is limited
// to 3 Machines"), other organizations get "reached its machine limit".
// Limits on a single Machine's size ("limited to 8 CPU cores per Machine") are
// a different refusal and don't match.
var machineLimitPattern = regexp.MustCompile(`limited to \d+ Machines|reached its machine limit`)

// isMachineLimitError reports whether err is flaps refusing to create a
// Machine because the organization already has as many as it may.
func isMachineLimitError(err error) bool {
	return err != nil && machineLimitPattern.MatchString(err.Error())
}

const (
	releaseCommandLimitNote = "The release command runs in its own temporary Machine, which counts towards the limit."
	haLimitHint             = "To create one Machine per process group instead of two, deploy with --ha=false."
)

// machineLimitHint is what to add, on a new line, to a Machine limit error
// from creating one of the app's Machines. It is empty for any other error.
func machineLimitHint(err error, hasReleaseCommand bool) string {
	if !isMachineLimitError(err) {
		return ""
	}

	lines := []string{haLimitHint}
	if hasReleaseCommand {
		lines = append(lines, releaseCommandLimitNote)
	}

	return "\n" + strings.Join(lines, "\n")
}

// releaseCommandMachineLimitHint is what to add, on a new line, to a Machine
// limit error from creating the release command's Machine. The app's Machines
// usually exist by then, and --ha=false doesn't remove one, so it also names
// the command that does.
func releaseCommandMachineLimitHint(err error) string {
	if !isMachineLimitError(err) {
		return ""
	}

	return "\n" + releaseCommandLimitNote +
		"\nTo make room for it, run fewer Machines (fly scale count 1). " +
		"When you deploy a new app, --ha=false creates one Machine per process group instead of two."
}
