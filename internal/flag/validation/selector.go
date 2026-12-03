package validation

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

// TrimSelector preserves omission but rejects a value made entirely of whitespace.
func TrimSelector(label, value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if value != "" && trimmed == "" {
		return "", fmt.Errorf("%s cannot be only whitespace", label)
	}
	return trimmed, nil
}

// TrimSelectors trims a list of explicit selectors in place.
func TrimSelectors(label string, values []string) error {
	for i, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			return fmt.Errorf("%s cannot be empty", label)
		}
		values[i] = trimmed
	}
	return nil
}

// SelectorArgs applies an argument count check and normalizes arguments that are all selectors.
func SelectorArgs(label string, validate cobra.PositionalArgs) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if err := validate(cmd, args); err != nil {
			return err
		}
		return TrimSelectors(label, args)
	}
}
