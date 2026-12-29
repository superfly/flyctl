package scanner

import (
	"regexp"
	"strings"
)

// A semicolon in a URL belongs to the URL. A direct reference needs
// whitespace before its marker.
var pythonRequirementMarker = regexp.MustCompile(`^[^;@#]*(?:@\s*\S+\s+)?;(.+)$`)

func pythonRequirementApplies(dep string) bool {
	if !strings.Contains(dep, ";") {
		return true
	}
	m := pythonRequirementMarker.FindStringSubmatch(dep)

	return m == nil || pythonMarkerAllowsLinux(m[1])
}

const pythonMarkerOperand = `("[^"]*"|'[^']*'|[a-zA-Z_][a-zA-Z_0-9.]*)`

var pythonComparison = regexp.MustCompile(`^` + pythonMarkerOperand + `\s*(===|==|!=|~=|[<>]=?|not\s+in|in)\s*` + pythonMarkerOperand)

// The image is Linux, regardless of where fly launch runs. Other values,
// such as the Python version or CPU architecture, may vary at build time.
func pythonMarkerValue(s string) (string, bool) {
	switch s {
	case "sys_platform", "sys.platform":
		return "linux", true
	case "platform_system":
		return "Linux", true
	case "os_name", "os.name":
		return "posix", true
	}
	if s[0] == '"' || s[0] == '\'' {
		return s[1 : len(s)-1], true
	}

	return "", false
}

func pythonComparisonMatches(left, op, right string) bool {
	a, knownA := pythonMarkerValue(left)
	b, knownB := pythonMarkerValue(right)
	if !knownA || !knownB {
		return true
	}
	switch {
	case op == "==":
		return a == b
	case op == "!=":
		return a != b
	case op == "in":
		return strings.Contains(b, a)
	case strings.HasPrefix(op, "not"):
		return !strings.Contains(b, a)
	default:
		return true
	}
}

// Only discard requirements we know cannot apply. Treating unknown
// comparisons as possible matches works because markers combine them
// with "and" and "or", never with a unary "not".
func pythonMarkerAllowsLinux(marker string) bool {
	// "and" binds more tightly than "or". Each group tracks the previous
	// alternatives and the current chain of comparisons joined by "and".
	type group struct{ any, all bool }
	var parents []group
	g := group{all: true}
	s := strings.TrimSpace(marker)
	for {
		for strings.HasPrefix(s, "(") {
			parents = append(parents, g)
			g = group{all: true}
			s = strings.TrimSpace(s[1:])
		}
		m := pythonComparison.FindStringSubmatch(s)
		if m == nil {
			return true
		}
		g.all = g.all && pythonComparisonMatches(m[1], m[2], m[3])
		s = strings.TrimSpace(s[len(m[0]):])
		for strings.HasPrefix(s, ")") && len(parents) > 0 {
			match := g.any || g.all
			g = parents[len(parents)-1]
			parents = parents[:len(parents)-1]
			g.all = g.all && match
			s = strings.TrimSpace(s[1:])
		}
		switch {
		case strings.HasPrefix(s, "and"):
			s = strings.TrimSpace(s[3:])
		case strings.HasPrefix(s, "or"):
			g = group{any: g.any || g.all, all: true}
			s = strings.TrimSpace(s[2:])
		case s == "", strings.HasPrefix(s, "#"), strings.HasPrefix(s, "--"):
			return len(parents) != 0 || g.any || g.all
		default:
			return true
		}
	}
}
