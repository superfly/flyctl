package command

import (
	"context"
	"slices"
	"strings"

	"github.com/spf13/pflag"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/flagnames"
	"github.com/superfly/flyctl/internal/flag/validation"
)

func normalizeSelectorFlags(ctx context.Context) (context.Context, error) {
	flags := flag.FromContext(ctx)
	for _, selector := range []struct{ name, label string }{
		{flagnames.App, "app name"},
		{flagnames.Org, "organization slug"},
		{flagnames.Region, "region code"},
		{"primary-region", "primary region code"},
		{"regions", "region code"},
		{"exclude-regions", "region code"},
		{"id", "machine ID"},
		{"machine", "machine ID"},
		{"instance", "machine ID"},
		{"only-machines", "machine ID"},
		{"exclude-machines", "machine ID"},
		{flagnames.MPGClusterID, "cluster ID"},
	} {
		f := flags.Lookup(selector.name)
		if f == nil || !f.Changed {
			continue
		}
		if list, ok := f.Value.(pflag.SliceValue); ok {
			values := slices.Clone(list.GetSlice())
			if err := validation.TrimSelectors(selector.label, values); err != nil {
				return nil, err
			}
			if err := list.Replace(values); err != nil {
				return nil, err
			}
			continue
		}
		if f.Value.Type() != "string" {
			continue
		}
		value := f.Value.String()
		var err error
		if selector.name == flagnames.Region && strings.Contains(value, ",") {
			regions := strings.Split(value, ",")
			err = validation.TrimSelectors(selector.label, regions)
			value = strings.Join(regions, ",")
		} else {
			value, err = validation.TrimSelector(selector.label, value)
		}
		if err != nil {
			return nil, err
		}
		if err := flags.Set(selector.name, value); err != nil {
			return nil, err
		}
	}
	return ctx, nil
}
