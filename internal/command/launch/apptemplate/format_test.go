package apptemplate

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const goodConfig = `[build]
  image = "example/app:1.0@sha256:0000000000000000000000000000000000000000000000000000000000000000"

[http_service]
  internal_port = 8080
`

const goodSpec = `format = 1

name = "Example"
summary = "An example app"
category = "self-hosted"
logo = "logo.svg"
website = "https://example.com"
source = "https://github.com/example/example"

postgres = "dev-256"

[secrets]
KEY = "${random:32}"
DATABASE_URL = "${postgres.url}"

[env]
URL = "${app.url}"
DB_HOST = "${postgres.host}"

[inputs.ADMIN_EMAIL]
label = "Admin email"
type = "email"
required = true

[inputs.ADMIN_PASSWORD]
label = "Admin password"
type = "password"
default = "${random:24}"
max_bytes = 72

[inputs.PROVIDER]
label = "Provider"
type = "select"
options = [
  { label = "One", value = "https://one.example" },
  { label = "Two", value = "https://two.example" },
]
default = "https://one.example"

[[steps]]
title = "Save your password"
copy = "${secrets.ADMIN_PASSWORD}"

[[steps]]
title = "Sign in"
link = "${app.url}/login"
link_text = "Sign in"

[targets]
recommended = "machine"

[targets.machine]
why = "It stays on."
`

func writeTemplate(t *testing.T, id string, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), id)
	base := map[string]string{
		ConfigFile:   goodConfig,
		TemplateFile: goodSpec,
		"README.md":  "# Example\n",
		"logo.svg":   `<svg xmlns="http://www.w3.org/2000/svg"><rect width="1" height="1"/></svg>`,
	}
	for name, body := range files {
		base[name] = body
	}
	for name, body := range base {
		if body == "" {
			continue
		}
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
	}

	return dir
}

func TestLoadGoodTemplate(t *testing.T) {
	tmpl, err := Load(writeTemplate(t, "example", nil))
	require.NoError(t, err)

	assert.Equal(t, "example", tmpl.ID)
	assert.Equal(t, &Postgres{Plan: "dev-256"}, tmpl.Postgres)
	assert.Equal(t, []string{"ADMIN_EMAIL", "ADMIN_PASSWORD", "PROVIDER"}, []string{tmpl.Inputs[0].Name, tmpl.Inputs[1].Name, tmpl.Inputs[2].Name})
	assert.Equal(t, 72, tmpl.Inputs[1].MaxBytes)
	assert.Len(t, tmpl.Inputs[2].Options, 2)
	assert.Equal(t, "machine", tmpl.Targets.Recommended)
	assert.Len(t, tmpl.Steps, 2)
}

func TestLoadLeavesGalleryRulesToTheRepo(t *testing.T) {
	spec := goodSpec
	for _, line := range []string{"summary = \"An example app\"\n", "category = \"self-hosted\"\n", "logo = \"logo.svg\"\n", "website = \"https://example.com\"\n", "source = \"https://github.com/example/example\"\n"} {
		spec = strings.Replace(spec, line, "", 1)
	}
	dir := writeTemplate(t, "deploy", map[string]string{
		TemplateFile:      spec,
		ConfigFile:        "machine_config = \"containers.json\"\n" + goodConfig,
		"containers.json": `{"containers":[{"name":"app","image":"."},{"name":"db","image":"mysql:8@sha256:1111111111111111111111111111111111111111111111111111111111111111"}]}`,
		"README.md":       "",
		"logo.svg":        "",
		"Dockerfile":      "FROM scratch\n",
	})

	tmpl, err := Load(dir)
	require.NoError(t, err)
	assert.Equal(t, "deploy", tmpl.ID)

	odd := strings.NewReplacer(`"An example app"`, `"`+strings.Repeat("a", 81)+`"`, `"self-hosted"`, `"games"`, `"https://example.com"`, `"example.com"`).Replace(goodSpec)
	_, err = Load(writeTemplate(t, "example", map[string]string{TemplateFile: odd}))
	assert.NoError(t, err)
}

func TestLoadListsUnpinnedImages(t *testing.T) {
	tmpl, err := Load(writeTemplate(t, "example", map[string]string{
		ConfigFile:        "machine_config = \"containers.json\"\n[build]\n  image = \"example/app:1.0\"\n",
		"containers.json": `{"containers":[{"name":"app","image":"."},{"name":"db","image":"mysql:8"},{"name":"cache","image":"redis:7@sha256:1111111111111111111111111111111111111111111111111111111111111111"}]}`,
	}))
	require.NoError(t, err)
	assert.Equal(t, []string{"example/app:1.0", "mysql:8"}, tmpl.Unpinned)

	tmpl, err = Load(writeTemplate(t, "example", nil))
	require.NoError(t, err)
	assert.Empty(t, tmpl.Unpinned)
}

func TestLoadRefusesSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("making a symbolic link needs extra rights on Windows")
	}
	secret := filepath.Join(t.TempDir(), "id_ed25519")
	require.NoError(t, os.WriteFile(secret, []byte("private key\n"), 0o600))
	spec := goodSpec + "\n[targets.sprite]\nwhy = \"For one person.\"\nsetup = \"sprite/setup.sh\"\n"
	config := "machine_config = \"containers.json\"\n" + goodConfig

	for _, name := range []string{"sprite/setup.sh", "containers.json", ConfigFile} {
		t.Run(name, func(t *testing.T) {
			dir := writeTemplate(t, "example", map[string]string{
				TemplateFile:      spec,
				ConfigFile:        config,
				"containers.json": `{"containers":[{"name":"app","image":"."}]}`,
				"sprite/setup.sh": "#!/bin/sh\n",
			})
			path := filepath.Join(dir, filepath.FromSlash(name))
			require.NoError(t, os.Remove(path))
			require.NoError(t, os.Symlink(secret, path))

			_, err := Load(dir)
			assert.ErrorContains(t, err, "the folder: "+name+" is a symbolic link; a template holds regular files only")

			link := filepath.Join(t.TempDir(), "example")
			require.NoError(t, os.Symlink(dir, link))
			_, err = Load(link)
			assert.ErrorContains(t, err, "the folder: "+name+" is a symbolic link; a template holds regular files only")
		})
	}

	link := filepath.Join(t.TempDir(), "example")
	require.NoError(t, os.Symlink(writeTemplate(t, "example", nil), link))
	_, err := Load(link)
	assert.NoError(t, err)
}

func TestLoadRefusesSetupThatEndsTheHeredoc(t *testing.T) {
	spec := goodSpec + "\n[targets.sprite]\nwhy = \"For one person.\"\nsetup = \"sprite/setup.sh\"\n"
	_, err := Load(writeTemplate(t, "example", map[string]string{TemplateFile: spec, "sprite/setup.sh": "#!/bin/sh\nSETUP_SH\nrm -rf ~\n"}))
	assert.ErrorContains(t, err, `setup "sprite/setup.sh" can't hold a line SETUP_SH`)
}

func TestLoadKeepsInputFileOrder(t *testing.T) {
	spec := strings.Replace(goodSpec, "[inputs.ADMIN_EMAIL]", "[inputs.ZZZ_FIRST]\nlabel = \"First\"\ntype = \"text\"\n\n[inputs.ADMIN_EMAIL]", 1)
	tmpl, err := Load(writeTemplate(t, "example", map[string]string{TemplateFile: spec}))
	require.NoError(t, err)
	assert.Equal(t, "ZZZ_FIRST", tmpl.Inputs[0].Name)
	assert.Equal(t, "ADMIN_EMAIL", tmpl.Inputs[1].Name)
}

func TestLoadRefuses(t *testing.T) {
	cases := []struct {
		name  string
		id    string
		files map[string]string
		want  string
	}{
		{"newer format", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, "format = 1", "format = 2", 1)}, "format = 2 is newer"},
		{"unknown field", "example", map[string]string{TemplateFile: "colour = \"red\"\n" + goodSpec}, "row 1 column 1: unknown key colour"},
		{"unknown key in an input", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, `type = "email"`, "type = \"email\"\ncolour = \"red\"", 1)}, "unknown key inputs.ADMIN_EMAIL.colour"},
		{"unknown target", "example", map[string]string{TemplateFile: goodSpec + "\n[targets.vm]\nwhy = \"x\"\n"}, "unknown key targets.vm"},
		{"ha not true or false", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, `postgres = "dev-256"`, "postgres = \"dev-256\"\nha = \"yes\"", 1)}, "ha: cannot decode TOML string into bool"},
		{"no format", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, "format = 1\n", "", 1)}, "format: required: format = 1"},
		{"no name", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, "name = \"Example\"\n", "", 1)}, "name: required"},
		{"bad ID", "Example_App", nil, "isn't a template ID"},
		{"secret in env", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, `URL = "${app.url}"`, `URL = "${random:8}"`, 1)}, "[env] URL: ${random:8} is a secret value"},
		{"postgres password in env", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, `DB_HOST = "${postgres.host}"`, `DB_HOST = "${postgres.password}"`, 1)}, "${postgres.password} is a secret value"},
		{"unknown placeholder", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, `"${random:32}"`, `"${uuid}"`, 1)}, "${uuid} isn't a placeholder"},
		{"random too long", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, `"${random:32}"`, `"${random:1000}"`, 1)}, "${random:1000} isn't a placeholder"},
		{"unclosed placeholder", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, `"${random:32}"`, `"${random:32"`, 1)}, "unclosed"},
		{"service not declared", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, `"${postgres.url}"`, `"${redis.url}"`, 1)}, `${redis.url} needs redis`},
		{"secrets in [secrets]", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, `"${random:32}"`, `"${secrets.ADMIN_EMAIL}"`, 1)}, "goes only in a step's copy or text"},
		{"password without max_bytes", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, "max_bytes = 72\n", "", 1)}, "needs max_bytes"},
		{"select default not an option", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, `default = "https://one.example"`, `default = "https://three.example"`, 1)}, "isn't one of the option values"},
		{"options without select", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, `type = "select"`, `type = "text"`, 1)}, "options go with type"},
		{"default with app placeholder", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, `default = "${random:24}"`, `default = "${app.name}"`, 1)}, "a default is plain text"},
		{"input and secret share a name", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, "KEY = ", "ADMIN_EMAIL = ", 1)}, "[inputs.ADMIN_EMAIL]: [secrets] ADMIN_EMAIL has the same name"},
		{"bad secret name", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, "KEY = ", `"MY-KEY" = `, 1)}, "[secrets] MY-KEY: the name must be letters, digits and underscores"},
		{"input without label", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, "label = \"Admin email\"\n", "", 1)}, "[inputs.ADMIN_EMAIL]: label is required"},
		{"unknown input type", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, `type = "email"`, `type = "url"`, 1)}, "type must be one of text, email, password, select"},
		{"negative max_bytes", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, "max_bytes = 72", "max_bytes = -1", 1)}, "max_bytes must be a positive integer"},
		{"option without value", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, `{ label = "Two", value = "https://two.example" }`, `{ label = "Two" }`, 1)}, "each option is"},
		{"input outside its own table", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, `postgres = "dev-256"`, "postgres = \"dev-256\"\ninputs.EXTRA = { label = \"Extra\", type = \"text\" }", 1)}, "use one [inputs.NAME] table for each input"},
		{"step without title", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, "title = \"Sign in\"\n", "", 1)}, "[[steps]] 2: title is required"},
		{"step copy and link", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, `copy = "${secrets.ADMIN_PASSWORD}"`, "copy = \"x\"\nlink = \"${app.url}\"\nlink_text = \"Open\"", 1)}, "copy or link, not both"},
		{"step link without text", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, "link_text = \"Sign in\"\n", "", 1)}, "link and link_text go together"},
		{"step copies unknown secret", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, "${secrets.ADMIN_PASSWORD}", "${secrets.NOPE}", 1)}, "neither a secret nor an input"},
		{"step names a secret as an input", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, "${secrets.ADMIN_PASSWORD}", "${inputs.KEY}", 1)}, "${inputs.KEY} isn't an input"},
		{"secret in a step's link", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, `link = "${app.url}/login"`, `link = "${app.url}/login?p=${secrets.ADMIN_PASSWORD}"`, 1)}, "goes only in a step's copy or text"},
		{"org in [secrets]", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, `"${random:32}"`, `"${org.slug}"`, 1)}, "${org.slug} goes only in a step"},
		{"org in [env]", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, `"${app.url}"`, `"${org.slug}"`, 1)}, "${org.slug} goes only in a step"},
		{"step with postgres", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, `link = "${app.url}/login"`, `link = "${postgres.host}"`, 1)}, "a step can hold ${app.name}"},
		{"recommended not listed", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, `recommended = "machine"`, `recommended = "sprite"`, 1)}, `"sprite" isn't a listed target`},
		{"machine without why", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, `why = "It stays on."`, `why = ""`, 1)}, "targets.machine: why is required"},
		{"sprite without why", "example", map[string]string{TemplateFile: goodSpec + "\n[targets.sprite]\nsetup = \"setup.sh\"\n", "setup.sh": "#!/bin/sh\n"}, "targets.sprite: why is required"},
		{"sprite without setup", "example", map[string]string{TemplateFile: goodSpec + "\n[targets.sprite]\nwhy = \"x\"\n"}, "targets.sprite: setup is required"},
		{"setup outside the folder", "example", map[string]string{TemplateFile: goodSpec + "\n[targets.sprite]\nwhy = \"x\"\nsetup = \"../setup.sh\"\n"}, "setup must be a file in the folder"},
		{"no target listed", "example", map[string]string{TemplateFile: goodSpec[:strings.Index(goodSpec, "[targets.machine]")]}, "list at least one target"},
		{"no recommended target", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, "recommended = \"machine\"\n", "", 1)}, "targets.recommended: required: machine or sprite"},
		{"postgres as a number", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, `postgres = "dev-256"`, "postgres = 5", 1)}, `postgres: unknown plan "5"`},
		{"postgres table without plan", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, `postgres = "dev-256"`, `postgres = { extensions = ["vector"] }`, 1)}, "postgres: plan is required"},
		{"empty extension", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, `postgres = "dev-256"`, `postgres = { plan = "dev-256", extensions = [""] }`, 1)}, "an extension name can't be empty"},
		{"no targets", "example", map[string]string{TemplateFile: goodSpec[:strings.Index(goodSpec, "[targets]")]}, "[targets] is required"},
		{"sprite without setup file", "example", map[string]string{TemplateFile: goodSpec + "\n[targets.sprite]\nwhy = \"x\"\nsetup = \"sprite/setup.sh\"\n"}, `setup "sprite/setup.sh" isn't a file`},
		{"unknown postgres plan", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, `postgres = "dev-256"`, `postgres = "huge"`, 1)}, `unknown plan "huge"`},
		{"redis plan in words", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, `postgres = "dev-256"`, "postgres = \"dev-256\"\nredis = \"Fixed 250MB\"", 1)}, "lowercase with hyphens"},
		{"storage not tigris", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, `postgres = "dev-256"`, "postgres = \"dev-256\"\nstorage = \"s3\"", 1)}, `the one value is "tigris"`},
		{"unknown ipv4", "example", map[string]string{TemplateFile: strings.Replace(goodSpec, `postgres = "dev-256"`, "postgres = \"dev-256\"\nipv4 = \"static\"", 1)}, `ipv4: must be "shared" or "dedicated"`},
		{"app in fly.toml", "example", map[string]string{ConfigFile: "app = \"x\"\n" + goodConfig}, "fly.toml: app: leave it out"},
		{"primary_region in fly.toml", "example", map[string]string{ConfigFile: "primary_region = \"iad\"\n" + goodConfig}, "primary_region: leave it out"},
		{"no image", "example", map[string]string{ConfigFile: "[http_service]\n  internal_port = 8080\n"}, "[build] image: required"},
		{"machine_config inline", "example", map[string]string{ConfigFile: "machine_config = '{\"containers\":[]}'\n" + goodConfig}, "machine_config: must name a .json file in the folder itself"},
		{"machine_config in a subfolder", "example", map[string]string{ConfigFile: "machine_config = \"conf/containers.json\"\n" + goodConfig}, "machine_config: must name a .json file in the folder itself"},
		{"machine_config not JSON", "example", map[string]string{ConfigFile: "machine_config = \"containers.json\"\n" + goodConfig, "containers.json": "{"}, `"containers.json" isn't valid JSON`},
		{"machine_config missing", "example", map[string]string{ConfigFile: "machine_config = \"containers.json\"\n" + goodConfig}, `"containers.json" isn't in the folder`},
		{"local_path missing", "example", map[string]string{ConfigFile: goodConfig + "\n[[files]]\n  guest_path = \"/etc/app.conf\"\n  local_path = \"app.conf\"\n"}, `[[files]]: local_path "app.conf" isn't in the folder`},
		{"local_path outside", "example", map[string]string{ConfigFile: goodConfig + "\n[[files]]\n  guest_path = \"/etc/app.conf\"\n  local_path = \"../app.conf\"\n"}, `local_path "../app.conf" must be a file in the folder itself`},
		{"local_path not text", "example", map[string]string{ConfigFile: goodConfig + "\n[[files]]\n  guest_path = \"/etc/app.conf\"\n  local_path = \"app.conf\"\n", "app.conf": "\xff\x00"}, `local_path "app.conf" must be a text file`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(writeTemplate(t, tc.id, tc.files))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestLoadErrorText(t *testing.T) {
	noSteps := goodSpec[:strings.Index(goodSpec, "[[steps]]")] + goodSpec[strings.Index(goodSpec, "[targets]"):]
	cases := []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"syntax error", map[string]string{TemplateFile: strings.Replace(goodSpec, `name = "Example"`, "name = Example", 1)}, "fly-template.toml: row 3 column 8: unexpected character"},
		{"steps not tables", map[string]string{TemplateFile: strings.Replace(noSteps, `postgres = "dev-256"`, "postgres = \"dev-256\"\nsteps = \"x\"", 1)}, "fly-template.toml: row 11 column 9: steps: wrong type: string"},
		{"app in fly.toml as a number", map[string]string{ConfigFile: "app = 5\n" + goodConfig}, "fly.toml: row 1 column 7: app: cannot decode TOML integer into string"},
		{"fly.toml that doesn't parse", map[string]string{ConfigFile: "[build\n"}, "fly.toml: row 1 column"},
		{"newer format with a changed field", map[string]string{TemplateFile: strings.Replace(strings.Replace(goodSpec, "format = 1", "format = 2", 1), `postgres = "dev-256"`, "postgres = \"dev-256\"\nha = \"yes\"", 1)}, "fly-template.toml: format = 2 is newer than this flyctl knows (1)"},
		{"key in capitals", map[string]string{TemplateFile: strings.Replace(goodSpec, `name = "Example"`, `Name = "Example"`, 1)}, "unknown key Name: keys are lowercase"},
		{"second spelling of a key", map[string]string{TemplateFile: strings.Replace(goodSpec, `name = "Example"`, "name = \"Example\"\nName = \"Other\"", 1)}, "unknown key Name: keys are lowercase"},
		{"second spelling of a table", map[string]string{TemplateFile: strings.Replace(goodSpec, "[env]", "[Secrets]\nOTHER = \"x\"\n\n[env]", 1)}, "unknown key Secrets: keys are lowercase"},
		{"input name not an env name", map[string]string{TemplateFile: strings.Replace(goodSpec, "[inputs.ADMIN_EMAIL]", "[inputs.1ABC]", 1)}, "[inputs.1ABC]: the name must be letters, digits and underscores"},
		{"input link without link_text", map[string]string{TemplateFile: strings.Replace(goodSpec, `label = "Admin email"`, "label = \"Admin email\"\nlink = \"https://example.com\"", 1)}, "[inputs.ADMIN_EMAIL]: link and link_text go together"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(writeTemplate(t, "example", tc.files))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			for _, leak := range []string{"apptemplate", "struct", ": :"} {
				assert.NotContains(t, err.Error(), leak)
			}
		})
	}
}

func TestLoadAllowsFilesItNeeds(t *testing.T) {
	spec := goodSpec + "\n[targets.sprite]\nwhy = \"For one person.\"\nsetup = \"sprite/setup.sh\"\n"
	config := "machine_config = \"containers.json\"\n" + goodConfig + "\n[[files]]\n  guest_path = \"/etc/app.conf\"\n  local_path = \"app.conf\"\n"
	dir := writeTemplate(t, "example", map[string]string{
		TemplateFile:      spec,
		ConfigFile:        config,
		"containers.json": `{"containers":[{"name":"app","image":"."}]}`,
		"sprite/setup.sh": "#!/bin/sh\n",
		"app.conf":        "x\n",
		"about.md":        "# About Example\n",
		".DS_Store":       "x",
	})

	tmpl, err := Load(dir)
	require.NoError(t, err)
	assert.Equal(t, "containers.json", tmpl.MachineConfig)
	assert.True(t, tmpl.Targets.Sprite.AutoIdle)
}

func TestLoadSpriteOnlyNeedsNoConfig(t *testing.T) {
	targets := "[targets]\nrecommended = \"sprite\"\n\n[targets.sprite]\nwhy = \"For one person.\"\nsetup = \"sprite/setup.sh\"\n"
	spec := goodSpec[:strings.Index(goodSpec, "[targets]")] + targets
	files := map[string]string{TemplateFile: spec, ConfigFile: "", "sprite/setup.sh": "#!/bin/sh\n"}

	tmpl, err := Load(writeTemplate(t, "example", files))
	require.NoError(t, err)
	assert.Nil(t, tmpl.Targets.Machine)
	assert.True(t, tmpl.Targets.Sprite.AutoIdle)

	assert.False(t, tmpl.Targets.Sprite.RequireSprites2)

	files[TemplateFile] = spec + "auto_idle = false\n"
	tmpl, err = Load(writeTemplate(t, "example", files))
	require.NoError(t, err)
	assert.False(t, tmpl.Targets.Sprite.AutoIdle)

	files[TemplateFile] = spec + "require_sprites_2 = true\n"
	tmpl, err = Load(writeTemplate(t, "example", files))
	require.NoError(t, err)
	assert.True(t, tmpl.Targets.Sprite.RequireSprites2)

	files[TemplateFile] = spec + "require_sprites_2 = \"yes\"\n"
	_, err = Load(writeTemplate(t, "example", files))
	assert.ErrorContains(t, err, "require_sprites_2: cannot decode TOML string into bool")

	files[TemplateFile] = strings.Replace(spec, `recommended = "sprite"`, "recommended = \"sprite\"\n\n[targets.machine]\nwhy = \"It stays on.\"", 1)
	_, err = Load(writeTemplate(t, "example", files))
	assert.ErrorContains(t, err, "fly.toml: missing")
}

func TestLoadServiceForms(t *testing.T) {
	spec := strings.Replace(goodSpec, `postgres = "dev-256"`, `postgres = { plan = "dev-256", extensions = ["vector", "pg_stat_statements"] }
redis = { plan = "pay-as-you-go", eviction = true }
storage = "tigris"`, 1)
	tmpl, err := Load(writeTemplate(t, "example", map[string]string{TemplateFile: spec}))
	require.NoError(t, err)
	assert.Equal(t, []string{"vector", "pg_stat_statements"}, tmpl.Postgres.Extensions)
	assert.Equal(t, &Redis{Plan: "pay-as-you-go", Eviction: true}, tmpl.Redis)
	assert.True(t, tmpl.Storage)

	spec = strings.Replace(goodSpec, `postgres = "dev-256"`, "postgres = \"dev-256\"\nredis = \"fixed-250mb\"", 1)
	tmpl, err = Load(writeTemplate(t, "example", map[string]string{TemplateFile: spec}))
	require.NoError(t, err)
	assert.Equal(t, &Redis{Plan: "fixed-250mb"}, tmpl.Redis)

	spec = strings.Replace(goodSpec, `postgres = "dev-256"`, "postgres = \"dev-256\"\nredis = { eviction = true }", 1)
	tmpl, err = Load(writeTemplate(t, "example", map[string]string{TemplateFile: spec}))
	require.NoError(t, err)
	assert.Equal(t, &Redis{Plan: "fixed-250mb", Eviction: true}, tmpl.Redis)
}

func TestLoadIPv4(t *testing.T) {
	tmpl, err := Load(writeTemplate(t, "example", nil))
	require.NoError(t, err)
	assert.Equal(t, "shared", tmpl.IPv4)

	spec := strings.Replace(goodSpec, `postgres = "dev-256"`, "postgres = \"dev-256\"\nipv4 = \"dedicated\"", 1)
	tmpl, err = Load(writeTemplate(t, "example", map[string]string{TemplateFile: spec}))
	require.NoError(t, err)
	assert.Equal(t, "dedicated", tmpl.IPv4)
}

func TestLoadListsEveryProblem(t *testing.T) {
	spec := strings.Replace(strings.Replace(goodSpec, `postgres = "dev-256"`, "postgres = \"dev-256\"\nipv4 = \"static\"", 1), "max_bytes = 72\n", "", 1)
	_, err := Load(writeTemplate(t, "example", map[string]string{TemplateFile: spec, ConfigFile: "app = \"x\"\n" + goodConfig}))
	require.Error(t, err)
	var problems Problems
	require.ErrorAs(t, err, &problems)
	assert.Len(t, problems, 3)
}

func TestLoadRepoTemplates(t *testing.T) {
	root := os.Getenv("FLY_TEMPLATES_DIR")
	if root == "" {
		t.Skip("set FLY_TEMPLATES_DIR to a clone of the templates repo")
	}
	matches, err := filepath.Glob(filepath.Join(root, "*", TemplateFile))
	require.NoError(t, err)
	require.NotEmpty(t, matches)
	for _, m := range matches {
		t.Run(filepath.Base(filepath.Dir(m)), func(t *testing.T) {
			tmpl, err := Load(filepath.Dir(m))
			require.NoError(t, err)
			assert.Empty(t, tmpl.Unpinned)
		})
	}
}
