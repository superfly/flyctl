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

	firstLine := true
	for scanner.Scan() {
		line := scanner.Text()
		if firstLine {
			// Editors on Windows may save the file with a UTF-8 byte order
			// mark; without this it becomes part of the first secret's name
			// (or stops a leading comment from being skipped).
			line = strings.TrimPrefix(line, "\ufeff")
			firstLine = false
		}
		switch parserState {
		case parserStateSingleline:
			// Skip comments and empty lines
			if trimmed := strings.TrimSpace(line); trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}

			key, value, ok := strings.Cut(line, "=")
			if !ok {
				return nil, fmt.Errorf("Secrets must be provided as NAME=VALUE pairs (%s is invalid)", line)
			}
			key = strings.TrimSpace(key)
			// Shell-style .env files prefix assignments with "export "; the
			// secret's name is what follows it. A secret actually named
			// "export" has no space before its "=", so it is unaffected.
			if strings.HasPrefix(key, "export ") || strings.HasPrefix(key, "export\t") {
				key = strings.TrimSpace(key[len("export"):])
			}
			value = strings.TrimLeft(value, " \t")
			if first, ok := strings.CutPrefix(value, `"""`); ok {
				if before, closed := cutTripleQuote(first); closed {
					secrets[key] = before
					continue
				}
				parserState = parserStateMultiline
				parsedKey = key
				parsedVal.WriteString(first)
				parsedVal.WriteString("\n")
			} else {
				if quoted, ok := cutQuotedComment(value); ok {
					value = quoted
				} else {
					value = trimUnquotedComment(value)
				}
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
			if before, ok := cutTripleQuote(line); ok {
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

// cutTripleQuote accepts a closing delimiter followed by spaces, tabs or a
// comment. Hashes before the delimiter belong to the value.
func cutTripleQuote(line string) (string, bool) {
	const delim = `"""`
	for i := 0; i+len(delim) <= len(line); i++ {
		if !strings.HasPrefix(line[i:], delim) {
			continue
		}
		rest := strings.TrimLeft(line[i+len(delim):], " \t")
		if rest == "" || strings.HasPrefix(rest, "#") {
			return line[:i], true
		}
	}

	return "", false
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

// trimUnquotedComment keeps hashes inside paired double quotes (e.g. in JSON).
// Remember the first possible comment until the closing quote confirms it's
// part of the value. A lone quote shouldn't hide a trailing comment.
func trimUnquotedComment(value string) string {
	quoted := false
	comment := -1
	for i := 0; i < len(value); i++ {
		switch value[i] {
		case '\\':
			i++ // Skip escaped quotes and backslashes without unescaping the value.
		case '"':
			quoted = !quoted
			comment = -1
		case '#':
			if comment < 0 && (i == 0 || value[i-1] == ' ' || value[i-1] == '\t') {
				comment = i
			}
		}
		if comment >= 0 && !quoted {
			break
		}
	}
	if comment >= 0 {
		return strings.TrimRight(value[:comment], " \t")
	}

	return value
}
