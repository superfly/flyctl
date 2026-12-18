package mcpServer

import (
	"fmt"
	"strconv"
)

// pagesOrgArg names the organization a Fly Pages tool acts as.
var pagesOrgArg = FlyArg{
	Description: "Slug of the organization the site belongs to (needed when you belong to several)",
	Required:    false,
	Type:        "string",
}

var pagesSiteArg = FlyArg{
	Description: "Name of the site",
	Required:    true,
	Type:        "string",
}

// pagesArgs appends --name and --org from args.
func pagesArgs(cmdArgs []string, args map[string]string, needName bool) ([]string, error) {
	if name, ok := args["name"]; ok && name != "" {
		cmdArgs = append(cmdArgs, "--name", name)
	} else if needName {
		return nil, fmt.Errorf("missing required argument: name")
	}
	if org, ok := args["org"]; ok && org != "" {
		cmdArgs = append(cmdArgs, "--org", org)
	}

	return append(cmdArgs, "--json"), nil
}

var PagesCommands = []FlyCommand{
	{
		ToolName:        "fly-pages-deploy",
		Access:          ToolAccessMutating,
		ToolDescription: "Publish a directory of static files to Fly Pages and return the site's live URL. The first deploy to a name creates the site; later deploys upload only changed files.",
		ToolArgs: map[string]FlyArg{
			"dir": {
				Description: "Directory to publish (an absolute path is safest)",
				Required:    true,
				Type:        "string",
			},
			"name": {
				Description: "Name of the site (default: the server's working directory name)",
				Required:    false,
				Type:        "string",
			},
			"spa": {
				Description: "Serve as a single-page app: unknown paths get index.html",
				Required:    false,
				Type:        "boolean",
			},
			"org": pagesOrgArg,
		},

		Builder: func(args map[string]string) ([]string, error) {
			dir, ok := args["dir"]
			if !ok || dir == "" {
				return nil, fmt.Errorf("missing required argument: dir")
			}
			cmdArgs := []string{"pages", "deploy", dir}
			if spa, ok := args["spa"]; ok {
				on, err := strconv.ParseBool(spa)
				if err != nil {
					return nil, fmt.Errorf("invalid value for spa: %v", err)
				}
				if on {
					cmdArgs = append(cmdArgs, "--spa")
				}
			}

			return pagesArgs(cmdArgs, args, false)
		},
	},

	{
		ToolName:        "fly-pages-sites-list",
		Access:          ToolAccessReadOnly,
		ToolDescription: "List the Fly Pages static sites in an organization, with each site's name, URL and status.",
		ToolArgs: map[string]FlyArg{
			"org": pagesOrgArg,
		},

		Builder: func(args map[string]string) ([]string, error) {
			return pagesArgs([]string{"pages", "sites", "list"}, args, false)
		},
	},

	{
		ToolName:        "fly-pages-sites-show",
		Access:          ToolAccessReadOnly,
		ToolDescription: "Show a Fly Pages site and its deployments, newest first, with each deployment's ID and preview URL.",
		ToolArgs: map[string]FlyArg{
			"name": pagesSiteArg,
			"org":  pagesOrgArg,
		},

		Builder: func(args map[string]string) ([]string, error) {
			return pagesArgs([]string{"pages", "sites", "show"}, args, true)
		},
	},

	{
		ToolName:        "fly-pages-analytics",
		Access:          ToolAccessReadOnly,
		ToolDescription: "Show a Fly Pages site's request counts: totals, HTML versus markdown, by client class (browsers, search bots, AI crawlers and agents), by status, and top paths.",
		ToolArgs: map[string]FlyArg{
			"name": pagesSiteArg,
			"org":  pagesOrgArg,
			"days": {
				Description: "The window, in days",
				Required:    false,
				Type:        "number",
				Default:     "7",
			},
		},

		Builder: func(args map[string]string) ([]string, error) {
			cmdArgs := []string{"pages", "analytics"}
			if days, ok := args["days"]; ok {
				n, err := strconv.Atoi(days)
				if err != nil || n < 1 {
					return nil, fmt.Errorf("invalid value for days: %q", days)
				}
				cmdArgs = append(cmdArgs, "--days", strconv.Itoa(n))
			}

			return pagesArgs(cmdArgs, args, true)
		},
	},

	{
		ToolName:        "fly-pages-usage",
		Access:          ToolAccessReadOnly,
		ToolDescription: "Show an organization's Fly Pages usage against its plan: bandwidth this month, storage, sites and file size limits, with any warnings.",
		ToolArgs: map[string]FlyArg{
			"org": pagesOrgArg,
		},

		Builder: func(args map[string]string) ([]string, error) {
			return pagesArgs([]string{"pages", "usage"}, args, false)
		},
	},
}
