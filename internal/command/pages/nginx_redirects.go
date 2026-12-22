package pages

// Converting nginx redirects into a _redirects file, for fly pages redirects
// import. Ported from the flypages CLI.
//
// Two nginx shapes are read: a map file body (lines of SOURCE TARGET;) and
// rewrite directives (rewrite ^/old/$ /new/ permanent;). Both fire before
// nginx serves a file, so they become forced rules (301!) by default. Only
// exact-literal sources translate; anything else is skipped with a warning,
// never dropped silently.

import (
	"fmt"
	"strings"
)

// importedRule is one translated redirect. from is normalized (no trailing
// slash except root) so trailing-slash variants dedupe; to is kept as is.
type importedRule struct {
	from   string
	to     string
	status int
	force  bool
}

// parseNginxMap reads `SOURCE TARGET;` lines from an nginx map body. Directive
// and comment lines are ignored; a source that isn't a root-relative path, or a
// target carrying an nginx variable, is skipped with a warning.
func parseNginxMap(text string, force bool) (rules []importedRule, warnings []string) {
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(stripInlineComment(raw))
		if line == "" {
			continue
		}
		// Skip map-block scaffolding: `map $uri $x {`, the closing `}`, and
		// map directives that aren't key/value pairs.
		if line == "}" || strings.HasSuffix(line, "{") {
			continue
		}
		line = strings.TrimSuffix(line, ";")
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "map", "default", "hostnames", "include", "volatile", "}":
			continue
		}
		if len(fields) != 2 {
			warnings = append(warnings, fmt.Sprintf("map line %q is not a SOURCE TARGET pair — skipped", strings.TrimSpace(raw)))
			continue
		}
		from := unquote(fields[0])
		to := unquote(fields[1])
		if !strings.HasPrefix(from, "/") {
			warnings = append(warnings, fmt.Sprintf("map source %q is not a root-relative path — skipped", from))
			continue
		}
		if strings.Contains(to, "$") {
			warnings = append(warnings, fmt.Sprintf("map target %q uses an nginx variable — skipped", to))
			continue
		}
		rules = append(rules, importedRule{from: normalizeFrom(from), to: to, status: 301, force: force})
	}

	return rules, warnings
}

// parseNginxRewrites reads `rewrite <regex> <target> <flag>;` directives.
// `permanent` → 301, `redirect` → 302; other flags (break/last, internal
// rewrites) are skipped. A regex that isn't an anchored literal path, or a target
// with an nginx variable, is skipped with a warning.
func parseNginxRewrites(text string, force bool) (rules []importedRule, warnings []string) {
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(stripInlineComment(raw))
		if line == "" {
			continue
		}
		line = strings.TrimSuffix(line, ";")
		fields := strings.Fields(line)
		if len(fields) < 4 || fields[0] != "rewrite" {
			continue
		}
		re, target, flag := fields[1], fields[2], fields[3]

		var status int
		switch flag {
		case "permanent":
			status = 301
		case "redirect":
			status = 302
		default:
			warnings = append(warnings, fmt.Sprintf("rewrite %q uses flag %q (not permanent/redirect) — skipped", re, flag))
			continue
		}
		from, ok := nginxRegexToLiteralPath(re)
		if !ok {
			warnings = append(warnings, fmt.Sprintf("rewrite regex %q isn't a literal path (has capture groups / metacharacters) — skipped", re))
			continue
		}
		if strings.Contains(target, "$") {
			warnings = append(warnings, fmt.Sprintf("rewrite target %q uses a capture/variable — skipped", target))
			continue
		}
		if !strings.HasPrefix(target, "/") && !strings.Contains(target, "://") {
			warnings = append(warnings, fmt.Sprintf("rewrite target %q is neither a path nor an absolute URL — skipped", target))
			continue
		}
		rules = append(rules, importedRule{from: normalizeFrom(from), to: target, status: status, force: force})
	}

	return rules, warnings
}

// nginxRegexToLiteralPath converts an anchored literal-path regex (e.g.
// `^/docs/pricing/$`) into a path. It requires a `^` anchor and rejects anything
// with unescaped regex metacharacters (groups, alternation, quantifiers), which
// can't be expressed as an exact flypages `from`. A trailing `$`, and an optional
// `/?` / `/` before it, are stripped (flypages ignores trailing slashes anyway).
func nginxRegexToLiteralPath(re string) (string, bool) {
	if !strings.HasPrefix(re, "^") {
		return "", false
	}
	s := strings.TrimPrefix(re, "^")
	s = strings.TrimSuffix(s, "$")
	s = strings.TrimSuffix(s, "/?")

	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' && i+1 < len(s) {
			i++
			b.WriteByte(s[i]) // escaped metachar → its literal
			continue
		}
		if strings.IndexByte(`.*+?()[]{}|^$`, c) >= 0 {
			return "", false // unescaped metachar → not a literal path
		}
		b.WriteByte(c)
	}
	p := b.String()
	if !strings.HasPrefix(p, "/") {
		return "", false
	}

	return p, true
}

// mergeRules concatenates rule groups in order, keeping the first rule per
// normalized source. A later duplicate with a different target/status is dropped
// with a warning (nginx precedence: the earlier source already won).
func mergeRules(groups ...[]importedRule) (out []importedRule, warnings []string) {
	seen := map[string]importedRule{}
	for _, g := range groups {
		for _, r := range g {
			if prev, ok := seen[r.from]; ok {
				if prev.to != r.to || prev.status != r.status {
					warnings = append(warnings, fmt.Sprintf("source %q redirects to both %q and %q — kept the first", r.from, prev.to, r.to))
				}
				continue
			}
			seen[r.from] = r
			out = append(out, r)
		}
	}

	return out, warnings
}

// renderRedirects formats rules as an aligned `_redirects` file with a generated-
// by header naming the sources.
func renderRedirects(rules []importedRule, sources []string) string {
	var b strings.Builder
	b.WriteString("# _redirects — generated by `fly pages redirects import`.\n")
	if len(sources) > 0 {
		b.WriteString("# Source: " + strings.Join(sources, ", ") + ".\n")
	}
	b.WriteString("# Edit the nginx source(s) and re-run rather than hand-editing this file.\n")
	if len(rules) == 0 {
		return b.String()
	}
	b.WriteString("\n")

	fromW, toW := 0, 0
	for _, r := range rules {
		fromW = max(fromW, len(r.from))
		toW = max(toW, len(r.to))
	}
	for _, r := range rules {
		status := fmt.Sprintf("%d", r.status)
		if r.force {
			status += "!"
		}
		fmt.Fprintf(&b, "%-*s  %-*s  %s\n", fromW, r.from, toW, r.to, status)
	}

	return b.String()
}

// normalizeFrom trims a single trailing slash (root "/" is left as-is) so the
// with/without-trailing-slash variants nginx spells out collapse to one rule.
func normalizeFrom(p string) string {
	if p == "/" {
		return p
	}
	return strings.TrimRight(p, "/")
}

// stripInlineComment removes an nginx `#` comment — one at line start or
// preceded by whitespace — leaving `#fragment`-style targets intact.
func stripInlineComment(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
			return s[:i]
		}
	}

	return s
}

func unquote(s string) string {
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		return s[1 : len(s)-1]
	}
	return s
}
