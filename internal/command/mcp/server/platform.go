package mcpServer

import "github.com/superfly/flyctl/internal/command/platform"

var PlatformCommands = []FlyCommand{
	{
		ToolName:        "fly-platform-regions",
		Access:          ToolAccessReadOnly,
		ToolDescription: platform.RegionsCommandDesc,
		ToolArgs:        map[string]FlyArg{},

		Builder: func(args map[string]string) ([]string, error) {
			cmdArgs := []string{"platform", "regions", "--json"}

			return cmdArgs, nil
		},
	},

	{
		ToolName:        "fly-platform-status",
		Access:          ToolAccessReadOnly,
		ToolDescription: "Get the status of Fly's platform",
		ToolArgs:        map[string]FlyArg{},

		Builder: func(args map[string]string) ([]string, error) {
			cmdArgs := []string{"platform", "status", "--json"}

			return cmdArgs, nil
		},
	},

	{
		ToolName:        "fly-platform-vm-sizes",
		Access:          ToolAccessReadOnly,
		ToolDescription: "Get a list of VM sizes available for Fly apps",
		ToolArgs:        map[string]FlyArg{},

		Builder: func(args map[string]string) ([]string, error) {
			cmdArgs := []string{"platform", "vm-sizes", "--json"}

			return cmdArgs, nil
		},
	},
}
