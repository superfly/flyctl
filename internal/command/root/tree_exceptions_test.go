package root

// Commands a tree rule deliberately doesn't hold for, with the reason. Unlike
// the allowlists, these aren't debt: delete an entry only if the command
// changes so the rule fits it. See tree_test.go.

// Runnable commands with no result to print as JSON.
var noJSONResultExceptions = map[string]string{
	"agent run":                    "runs the WireGuard agent in the foreground until stopped",
	"apps open":                    "opens the app in a browser",
	"console":                      "an interactive session on a Machine",
	"dashboard":                    "opens the dashboard in a browser",
	"dashboard metrics":            "opens the metrics dashboard in a browser",
	"docs":                         "opens the docs in a browser",
	"extensions arcjet dashboard":  "opens the provider's dashboard in a browser",
	"extensions sentry dashboard":  "opens the provider's dashboard in a browser",
	"extensions storage dashboard": "opens the provider's dashboard in a browser",
	"extensions vector dashboard":  "opens the provider's dashboard in a browser",
	"extensions wafris dashboard":  "opens the provider's dashboard in a browser",
	"jobs open":                    "opens the jobs board in a browser",
	"machine api-proxy":            "a long-running proxy that forwards traffic until stopped",
	"mcp inspect":                  "opens the MCP inspector UI",
	"mcp proxy":                    "a long-running MCP stdio proxy; its stdout is the MCP protocol",
	"mcp server":                   "a long-running MCP server; its stdout is the MCP protocol",
	"mcp wrap":                     "a long-running MCP wrapper; its stdout is the MCP protocol",
	"mpg connect":                  "an interactive psql session",
	"mpg proxy":                    "a long-running proxy that forwards traffic until stopped",
	"postgres connect":             "an interactive psql session",
	"proxy":                        "a long-running proxy that forwards traffic until stopped",
	"redis connect":                "an interactive redis-cli session",
	"redis dashboard":              "opens the provider's dashboard in a browser",
	"redis proxy":                  "a long-running proxy that forwards traffic until stopped",
	"sftp shell":                   "an interactive SFTP session",
	"ssh console":                  "an interactive shell, or a remote command whose output is its own",
	"ssh sftp shell":               "an interactive SFTP session",
	"storage dashboard":            "opens the provider's dashboard in a browser",
	"synthetics agent":             "runs the synthetics agent until stopped",
}

// Commands whose name says they change something, but don't.
var mutatingWithoutYesExceptions = map[string]string{
	"sprites attach":          "connects to a session on a Sprite; changes nothing",
	"sprites sessions attach": "connects to a session on a Sprite; changes nothing",
}
