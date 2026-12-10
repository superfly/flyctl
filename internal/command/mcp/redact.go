package mcp

// redactedValue replaces a credential in `fly mcp list` output. The list is a
// convenience view that people paste into issues and logs, so it shows the
// shape of an entry without printing the secret inside it.
const redactedValue = "<redacted>"

var redactedArgFlags = map[string]bool{
	"--bearer-token": true,
	"--password":     true,
}

// Kept as literals so this file does not depend on the env-credential change
// landing first; both spell the same variables.
var redactedEnvKeys = map[string]bool{
	"FLY_MCP_BEARER_TOKEN": true,
	"FLY_MCP_PASSWORD":     true,
}

// redactServerMap returns a copy of a config file's server map with every
// entry's credentials replaced.
func redactServerMap(servers map[string]any) map[string]any {
	redacted := make(map[string]any, len(servers))
	for name, entry := range servers {
		typed, ok := entry.(map[string]any)
		if !ok {
			redacted[name] = entry

			continue
		}

		redacted[name] = redactServerEntry(typed)
	}

	return redacted
}

// redactServerEntry returns a copy of one entry with credentials replaced.
func redactServerEntry(entry map[string]any) map[string]any {
	redacted := make(map[string]any, len(entry))
	for key, value := range entry {
		switch key {
		case "args":
			redacted[key] = redactArgs(value)
		case "env":
			redacted[key] = redactEnv(value)
		case "bearer-token", "password":
			redacted[key] = redactedValue
		default:
			redacted[key] = value
		}
	}

	return redacted
}

func redactArgs(raw any) any {
	args, ok := raw.([]any)
	if !ok {
		return raw
	}

	redacted := make([]any, len(args))
	copy(redacted, args)

	for i := 0; i < len(redacted); i++ {
		name, _ := redacted[i].(string)
		if redactedArgFlags[name] && i+1 < len(redacted) {
			redacted[i+1] = redactedValue
			i++
		}
	}

	return redacted
}

func redactEnv(raw any) any {
	env, ok := raw.(map[string]any)
	if !ok {
		return raw
	}

	redacted := make(map[string]any, len(env))
	for key, value := range env {
		if redactedEnvKeys[key] {
			redacted[key] = redactedValue

			continue
		}

		redacted[key] = value
	}

	return redacted
}
