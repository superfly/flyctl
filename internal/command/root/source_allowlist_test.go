package root

// Files that break a source rule today, with how many times. See
// source_rules_test.go. When you fix one, lower its count (delete the entry
// at 0); the test fails if a count is higher than needed. Never add an entry
// for a new file: follow the rule, or if it really doesn't fit, add an
// exception with the reason to the rule itself.

// Calls to survey outside internal/prompt.
var surveyOutsidePromptAllowlist = map[string]int{}

// "... not running interactively" errors that aren't prompt.NonInteractiveError.
var untypedNonInteractiveAllowlist = map[string]int{
	"internal/command/auth/login.go":               1,
	"internal/command/launch/launch_frameworks.go": 1,
	"internal/command/machine/select.go":           1,
	"internal/command/mcp/config.go":               2,
	"internal/command/sprites/manage.go":           3,
	"internal/command/sprites/sessions.go":         1,
	"internal/command/volumes/volumes.go":          1,
	"internal/command/wireguard/others.go":         1,
}

// Colors from aurora's package functions instead of iostreams' ColorScheme.
var auroraColorAllowlist = map[string]int{
	"internal/appconfig/validation.go":                   6,
	"internal/cmdfmt/messages.go":                        2,
	"internal/command/deploy/deploy.go":                  1,
	"internal/command/deploy/machines_releasecommand.go": 1,
	"internal/command/deploy/machines.go":                1,
	"internal/command/launch/cmd.go":                     2,
	"internal/command/launch/sourceinfo.go":              4,
	"internal/command/mpg/v1/run_connect.go":             1,
	"internal/command/mpg/v2/run_connect.go":             1,
	"internal/flyerr/flyerr.go":                          1,
	"internal/logger/logger.go":                          5,
	"internal/render/logs.go":                            10,
	"internal/render/render.go":                          3,
	"internal/sentry/sentry.go":                          1,
	"scanner/django.go":                                  7,
}

// fmt.Print*, println, os.Stdout or colorable stdout in commands and renderers.
// Most hand os.Stdout to a subprocess or print a progress line; both should
// use iostreams.
var directStdoutAllowlist = map[string]int{
	"internal/command/agent/run.go":                  2,
	"internal/command/doctor/app_checks.go":          3,
	"internal/command/doctor/diag/diag.go":           6,
	"internal/command/doctor/doctor.go":              2,
	"internal/command/extensions/kubernetes/auth.go": 1,
	"internal/command/ips/allocate.go":               4,
	"internal/command/ips/list.go":                   1,
	"internal/command/ips/release.go":                1,
	"internal/command/launch/cmd.go":                 5,
	"internal/command/launch/plan_commands.go":       1,
	"internal/command/machine/egress_ip.go":          8,
	"internal/command/mcp/launch.go":                 2,
	"internal/command/mcp/list.go":                   7,
	"internal/command/mcp/mcp.go":                    1,
	"internal/command/mcp/proxy.go":                  1,
	"internal/command/mcp/proxy/passthru.go":         2,
	"internal/command/mcp/server.go":                 2,
	"internal/command/ping/ping.go":                  3,
	"internal/command/postgres/barman.go":            1,
	"internal/command/postgres/connect.go":           1,
	"internal/command/postgres/failover.go":          10,
	"internal/command/postgres/import.go":            1,
	"internal/command/sprites/file.go":               1,
	"internal/command/sprites/proxy_ssh.go":          2,
	"internal/command/sprites/terminal.go":           1,
	"internal/command/ssh/console_windows.go":        1,
	"internal/command/ssh/console.go":                2,
	"internal/command/ssh/sftp.go":                   16,
	"internal/command/tokens/attenuate.go":           1,
	"internal/command/tokens/debug.go":               1,
	"internal/command/volumes/snapshots/create.go":   1,
	"internal/command/wireguard/others.go":           1,
}

// os.Stdin in commands. Most hand the terminal to a subprocess or remote
// session, which should pass iostreams.In instead.
var directStdinAllowlist = map[string]int{
	"internal/command/agent/run.go":           1,
	"internal/command/launch/cmd.go":          1,
	"internal/command/mcp/launch.go":          1,
	"internal/command/mcp/mcp.go":             1,
	"internal/command/mcp/proxy.go":           1,
	"internal/command/mcp/proxy/passthru.go":  1,
	"internal/command/mcp/server.go":          1,
	"internal/command/postgres/connect.go":    1,
	"internal/command/postgres/import.go":     1,
	"internal/command/secrets/import.go":      1,
	"internal/command/sprites/api.go":         1,
	"internal/command/sprites/exec.go":        1,
	"internal/command/sprites/file.go":        1,
	"internal/command/sprites/proxy_ssh.go":   2,
	"internal/command/sprites/sessions.go":    1,
	"internal/command/sprites/terminal.go":    2,
	"internal/command/ssh/console_windows.go": 1,
	"internal/command/ssh/console.go":         1,
}

// os.Exit outside main and internal/cli.
var osExitAllowlist = map[string]int{
	"internal/command/launch/plan_builder.go": 1,
	"internal/command/mcp/proxy/passthru.go":  1,
	"internal/command/mcp/server.go":          1,
	"internal/command/mcp/wrap.go":            1,
	"internal/update/update.go":               2,
}
