package secrets

import (
	"bufio"
	"fmt"
	"io"
	"strings"
)

const (
	parserStateSingleline = iota
	parserStateMultiline  = iota
)

func parseSecrets(reader io.Reader) (map[string]string, error) {
	secrets := map[string]string{}
	scanner := bufio.NewScanner(reader)
	parserState := parserStateSingleline
	parsedKey := ""
	parsedVal := strings.Builder{}

	for scanner.Scan() {
		line := scanner.Text()
		switch parserState {
		case parserStateSingleline:
			// Skip comments and empty lines
			if strings.HasPrefix(line, "#") || strings.TrimSpace(line) == "" {
				continue
			}

			key, value, ok := strings.Cut(line, "=")
			if !ok {
				return nil, fmt.Errorf("Secrets must be provided as NAME=VALUE pairs (%s is invalid)", line)
			}
			key = strings.TrimSpace(key)
			value = strings.TrimLeft(value, " \t")
			if quoted, ok := cutQuotedComment(value); ok {
				value = quoted
			} else if l, _, ok := strings.Cut(value, "#"); ok && strings.Count(l, `"`)%2 == 0 {
				value = strings.TrimRight(l, " \t")
			}

			// Spaces or tabs after closing quotes are not part of the value.
			if closed := strings.TrimRight(value, " \t"); strings.HasPrefix(closed, `"""`) && strings.HasSuffix(closed, `"""`) && len(closed) >= 6 {
				// Single-line triple-quoted string
				secrets[key] = closed[3 : len(closed)-3]
			} else if strings.HasPrefix(value, `"""`) {
				// Switch to multiline
				parserState = parserStateMultiline
				parsedKey = key
				parsedVal.WriteString(strings.TrimPrefix(value, `"""`))
				parsedVal.WriteString("\n")
			} else {
				if len(value) >= 2 && strings.HasPrefix(value, `"`) && strings.HasSuffix(value, `"`) {
					// Remove double quotes
					value = value[1 : len(value)-1]
				} else if len(value) >= 2 && strings.HasPrefix(value, `'`) && strings.HasSuffix(value, `'`) {
					// Remove single quotes
					value = value[1 : len(value)-1]
				}
				secrets[key] = value
			}
		case parserStateMultiline:
			if before, ok := strings.CutSuffix(strings.TrimRight(line, " \t"), `"""`); ok {
				// End of multiline
				parsedVal.WriteString(before)
				secrets[parsedKey] = parsedVal.String()
				parsedVal.Reset()
				parserState = parserStateSingleline
				parsedKey = ""
			} else {
				parsedVal.WriteString(line + "\n")
			}

		}
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("failed to read secrets: %w", err)
	}

	if parserState == parserStateMultiline {
		return nil, fmt.Errorf("Secret %s starts a multiline value with \"\"\" that is never closed", parsedKey)
	}

	return secrets, nil
}

// cutQuotedComment returns a value that starts with a quote up to its closing
// quote, when only spaces, tabs or a "# comment" follow it, so a "#" inside the
// quotes is kept.
func cutQuotedComment(value string) (string, bool) {
	if len(value) < 2 || (value[0] != '"' && value[0] != '\'') {
		return "", false
	}
	end := strings.IndexByte(value[1:], value[0])
	if end < 0 {
		return "", false
	}
	quoted, rest := value[:end+2], strings.TrimLeft(value[end+2:], " \t")
	if rest != "" && !strings.HasPrefix(rest, "#") {
		return "", false
	}

	return quoted, true
}
