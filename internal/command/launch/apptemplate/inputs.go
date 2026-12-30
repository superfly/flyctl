package apptemplate

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/superfly/flyctl/internal/prompt"
)

// ParseInputFlags reads --input NAME=value flags.
func ParseInputFlags(t *Template, flags []string) (map[string]string, error) {
	given := map[string]string{}
	for _, f := range flags {
		name, value, ok := strings.Cut(f, "=")
		if !ok {
			return nil, fmt.Errorf("--input %q: use NAME=value", f)
		}
		if !slices.ContainsFunc(t.Inputs, func(in Input) bool { return in.Name == name }) {
			var names []string
			for _, in := range t.Inputs {
				names = append(names, in.Name)
			}
			if len(names) == 0 {
				return nil, fmt.Errorf("--input %s: the template has no inputs", name)
			}

			return nil, fmt.Errorf("--input %s: the template's inputs are %s", name, strings.Join(names, ", "))
		}
		given[name] = value
	}

	return given, nil
}

// InputValue is what the user gave for an input, or its default.
type InputValue struct {
	Input     Input
	Value     string
	Generated bool
}

// CollectInputs takes each input from given, or asks for it when ask is set,
// in file order, then fills its default when it's empty and checks it.
// An empty optional input is left out.
func CollectInputs(ctx context.Context, t *Template, given map[string]string, ask bool, out io.Writer) ([]InputValue, error) {
	var values []InputValue
	for _, in := range t.Inputs {
		for {
			value, ok := given[in.Name]
			asked := !ok && ask
			if asked {
				var err error
				if value, err = askInput(ctx, in, out); err != nil {
					return nil, err
				}
			}

			generated := false
			if value == "" && in.Default != "" {
				filled, err := NewValues("").Fill(in.Default)
				if err != nil {
					return nil, err
				}
				generated = filled != in.Default
				value = filled
			}

			if err := checkInput(in, value); err != nil {
				if asked {
					fmt.Fprintf(out, "  %s: %v\n", in.Label, err)
					continue
				}
				if !ok && value == "" {
					return nil, prompt.NonInteractiveError(fmt.Sprintf("input %s (%s) is required: pass --input %s=value", in.Name, in.Label, in.Name))
				}

				return nil, fmt.Errorf("input %s (%s): %w", in.Name, in.Label, err)
			}
			if value != "" {
				values = append(values, InputValue{Input: in, Value: value, Generated: generated})
			}

			break
		}
	}

	return values, nil
}

func checkInput(in Input, value string) error {
	switch {
	case value == "" && in.Required:
		return fmt.Errorf("required")
	case value == "":
		return nil
	case in.MaxBytes > 0 && len(value) > in.MaxBytes:
		return fmt.Errorf("%d bytes; use at most %d", len(value), in.MaxBytes)
	case in.Type == "select" && !slices.ContainsFunc(in.Options, func(o Option) bool { return o.Value == value }):
		var values []string
		for _, o := range in.Options {
			values = append(values, o.Value)
		}
		return fmt.Errorf("%q isn't one of %s", value, strings.Join(values, ", "))
	case in.Type == "email" && !strings.Contains(strings.Trim(value, "@"), "@"):
		return fmt.Errorf("%q isn't an email address", value)
	case strings.ContainsAny(value, "\r\n") || strings.Contains(value, `"""`):
		return fmt.Errorf("a value can't hold a line break or \"\"\"")
	}

	return nil
}

func askInput(ctx context.Context, in Input, out io.Writer) (string, error) {
	fmt.Fprintln(out)
	if in.Help != "" {
		fmt.Fprintf(out, "  %s\n", in.Help)
	}
	if in.Link != "" {
		fmt.Fprintf(out, "  %s: %s\n", in.LinkText, in.Link)
	}

	label := in.Label
	generated := in.Default != "" && strings.Contains(in.Default, "${")
	switch {
	case generated:
		label += " (leave empty to generate one)"
	case !in.Required:
		label += " (optional)"
	}

	var value string
	switch in.Type {
	case "password":
		if err := prompt.Password(ctx, &value, label+":", false); err != nil {
			return "", err
		}
	case "select":
		var labels []string
		def := ""
		for _, o := range in.Options {
			labels = append(labels, o.Label)
			if o.Value == in.Default {
				def = o.Label
			}
		}
		if !in.Required && in.Default == "" {
			labels = append(labels, "None")
		}
		var i int
		if err := prompt.Select(ctx, &i, label+":", def, labels...); err != nil {
			return "", err
		}
		if i < len(in.Options) {
			value = in.Options[i].Value
		}
	default:
		def := ""
		if !generated {
			def = in.Default
		}
		if err := prompt.String(ctx, &value, label+":", def, false); err != nil {
			return "", err
		}
	}

	return strings.TrimSpace(value), nil
}
