package pages

import (
	"strings"
	"testing"
)

func rulesByFrom(rules []importedRule) map[string]importedRule {
	m := map[string]importedRule{}
	for _, r := range rules {
		m[r.from] = r
	}
	return m
}

// A compiled nginx map as landing emits it: the erb writes both the with- and
// without-trailing-slash variant of each source, all → the same target, wrapped
// in a `map $uri $x { … }` block with a header comment.
const landingMap = `# Copied into an nginx map block.
map $uri $redirect_to_uri {
  hostnames;

  /docs/speedrun/ /speedrun/;
  /docs/speedrun /speedrun/;

  /docs/app-guides/nginx-at-the-edge/ /docs/app-guides/global-nginx-proxy/;
  /docs/app-guides/nginx-at-the-edge /docs/app-guides/global-nginx-proxy/;
}
`

func TestParseNginxMap_LandingShape(t *testing.T) {
	rules, warns := parseNginxMap(landingMap, true)
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}
	// Parsing is faithful to the source: both trailing-slash variants of each
	// source are read (normalized to the same `from`); dedup is mergeRules' job.
	if len(rules) != 4 {
		t.Fatalf("want 4 raw rules, got %d: %+v", len(rules), rules)
	}

	// End to end, the variants collapse to one rule per source.
	merged, mwarns := mergeRules(rules)
	if len(merged) != 2 {
		t.Fatalf("want 2 rules after collapse, got %d: %+v", len(merged), merged)
	}
	if len(mwarns) != 0 {
		t.Fatalf("identical variants must collapse silently, got: %v", mwarns)
	}
	m := rulesByFrom(merged)
	got, ok := m["/docs/speedrun"]
	if !ok {
		t.Fatalf("missing /docs/speedrun rule; got %+v", merged)
	}
	if got.to != "/speedrun/" || got.status != 301 || !got.force {
		t.Errorf("bad rule: %+v", got)
	}
	if _, ok := m["/docs/app-guides/nginx-at-the-edge"]; !ok {
		t.Errorf("missing second rule; got %+v", merged)
	}
}

func TestParseNginxMap_SkipsBadLines(t *testing.T) {
	in := `# comment
/ok /target;
notapath /target;
/varunused $scheme://x;
/only-one-field;
`
	rules, warns := parseNginxMap(in, false)
	if len(rules) != 1 || rules[0].from != "/ok" {
		t.Fatalf("want only /ok, got %+v", rules)
	}
	if rules[0].force {
		t.Errorf("--no-force should yield force=false, got %+v", rules[0])
	}
	// non-path source, variable target, and malformed line each warn.
	if len(warns) != 3 {
		t.Fatalf("want 3 warnings, got %d: %v", len(warns), warns)
	}
}

// The hardcoded rewrite rules landing keeps in .fly/nginx.conf.
const landingConf = `
    location / {
        root /usr/share/nginx/html;
    }

    rewrite ^/docs/pricing/$ /docs/about/pricing/ permanent;
    rewrite ^/docs/support/$ /docs/about/support/ permanent;
    rewrite ^/docs/architecture/$ /docs/reference/architecture/ permanent;

    if ($redirect_to_uri) {
        return 301 $redirect_to_uri;
    }
`

func TestParseNginxRewrites_Landing(t *testing.T) {
	rules, warns := parseNginxRewrites(landingConf, true)
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}
	if len(rules) != 3 {
		t.Fatalf("want 3 rewrite rules, got %d: %+v", len(rules), rules)
	}
	m := rulesByFrom(rules)
	got, ok := m["/docs/pricing"] // trailing slash normalized off
	if !ok {
		t.Fatalf("missing /docs/pricing; got %+v", rules)
	}
	if got.to != "/docs/about/pricing/" || got.status != 301 || !got.force {
		t.Errorf("bad rule: %+v", got)
	}
}

func TestParseNginxRewrites_SkipsUntranslatable(t *testing.T) {
	in := `
    rewrite ^/blog/(.*)$ /news/$1 permanent;   # capture group — can't express
    rewrite ^/old/$ /new/ break;               # non-redirect flag
    rewrite ^/a\.html$ /b/ permanent;          # escaped dot is a literal
    rewrite ^/x/$ $scheme://host/y permanent;  # variable target
`
	rules, warns := parseNginxRewrites(in, true)
	// Only the escaped-dot literal survives.
	if len(rules) != 1 || rules[0].from != "/a.html" || rules[0].to != "/b/" {
		t.Fatalf("want only /a.html rule, got %+v", rules)
	}
	if len(warns) != 3 {
		t.Fatalf("want 3 warnings for the skipped rules, got %d: %v", len(warns), warns)
	}
}

func TestNginxRegexToLiteralPath(t *testing.T) {
	cases := []struct {
		in, want string
		ok       bool
	}{
		{`^/docs/pricing/$`, "/docs/pricing/", true},
		{`^/docs/pricing$`, "/docs/pricing", true},
		{`^/docs/x/?$`, "/docs/x", true},
		{`^/a\.html$`, "/a.html", true},
		{`^/blog/(.*)$`, "", false}, // capture group
		{`^/a.b$`, "", false},       // unescaped metachar
		{`/no-anchor/$`, "", false}, // no ^ anchor
		{`^docs/rel$`, "", false},   // not root-relative
	}
	for _, c := range cases {
		got, ok := nginxRegexToLiteralPath(c.in)
		if ok != c.ok || got != c.want {
			t.Errorf("nginxRegexToLiteralPath(%q) = (%q,%v), want (%q,%v)", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestMergeRules_ConfWinsOverMap(t *testing.T) {
	conf := []importedRule{{from: "/dup", to: "/from-conf", status: 301, force: true}}
	mapr := []importedRule{
		{from: "/dup", to: "/from-map", status: 301, force: true},
		{from: "/only-map", to: "/x", status: 301, force: true},
	}
	out, warns := mergeRules(conf, mapr)
	if len(out) != 2 {
		t.Fatalf("want 2 merged rules, got %d: %+v", len(out), out)
	}
	m := rulesByFrom(out)
	if m["/dup"].to != "/from-conf" {
		t.Errorf("conf should win for /dup, got %+v", m["/dup"])
	}
	if len(warns) != 1 || !strings.Contains(warns[0], "/dup") {
		t.Errorf("want a conflict warning about /dup, got %v", warns)
	}
}

func TestMergeRules_IdenticalDuplicateNoWarning(t *testing.T) {
	// The trailing-slash variants already collapse to identical rules — a repeat
	// with the same target must NOT warn.
	g := []importedRule{
		{from: "/a", to: "/b", status: 301, force: true},
		{from: "/a", to: "/b", status: 301, force: true},
	}
	out, warns := mergeRules(g)
	if len(out) != 1 || len(warns) != 0 {
		t.Fatalf("identical dup should dedupe silently: rules=%+v warns=%v", out, warns)
	}
}

func TestRenderRedirects_ParsesUnderGrammar(t *testing.T) {
	rules := []importedRule{
		{from: "/docs/pricing", to: "/docs/about/pricing/", status: 301, force: true},
		{from: "/docs/speedrun", to: "/speedrun/", status: 301, force: true},
	}
	out := renderRedirects(rules, []string{"nginx.conf", "redirects.map"})

	if !strings.HasPrefix(out, "#") {
		t.Errorf("expected a header comment, got: %q", out)
	}
	// Every non-comment, non-blank line must be a valid flypages rule:
	// `<from starting with /> <to> <301!>`.
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 3 {
			t.Fatalf("line is not 3 fields: %q", line)
		}
		if !strings.HasPrefix(f[0], "/") {
			t.Errorf("from not root-relative: %q", line)
		}
		if f[2] != "301!" {
			t.Errorf("want forced 301, got status %q in %q", f[2], line)
		}
	}
}

func TestRenderRedirects_Empty(t *testing.T) {
	out := renderRedirects(nil, []string{"x"})
	for _, line := range strings.Split(out, "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			t.Errorf("empty render should be comments only, got: %q", line)
		}
	}
}
