// Package apptemplate launches an app template: a folder with fly.toml and
// fly-template.toml, in the format = 1 that the templates repo's FORMAT.md
// describes.
package apptemplate

import (
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/pelletier/go-toml/v2"
)

const (
	TemplateFile = "fly-template.toml"
	ConfigFile   = "fly.toml"
)

type Template struct {
	ID  string
	Dir string

	Name     string
	Summary  string
	Category string
	Logo     string
	Website  string
	Source   string
	HA       bool

	Postgres *Postgres
	Redis    *Redis
	Storage  bool
	IPv4     string

	Secrets     []Pair
	SecretFiles []Pair
	Env         []Pair
	Inputs      []Input
	Steps       []Step
	Targets     Targets

	MachineConfig string
	Warnings      []string
}

type Pair struct {
	Name  string
	Value string
}

type Postgres struct {
	Plan       string
	Extensions []string
}

type Redis struct {
	Plan     string
	Eviction bool
}

type Input struct {
	Name     string
	Label    string
	Type     string
	Required bool
	Default  string
	Options  []Option
	MaxBytes int
	Help     string
	Link     string
	LinkText string
}

type Option struct {
	Label string
	Value string
}

type Step struct {
	Title    string
	Text     string
	Copy     string
	Link     string
	LinkText string
}

type Targets struct {
	Recommended string
	Machine     *MachineTarget
	Sprite      *SpriteTarget
}

type MachineTarget struct {
	Why string
}

type SpriteTarget struct {
	Why      string
	Setup    string
	AutoIdle bool
}

// Problems lists every way a folder breaks the format, each as "file: where: reason".
type Problems []string

func (p Problems) Error() string {
	return "the template doesn't follow FORMAT.md:\n  " + strings.Join(p, "\n  ")
}

var (
	idPattern   = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	namePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	inputHeader = regexp.MustCompile(`(?m)^[ \t]*\[[ \t]*inputs\.([A-Za-z0-9_]+)[ \t]*\]`)

	topFields    = []string{"format", "name", "summary", "category", "logo", "website", "source", "ha", "postgres", "redis", "storage", "ipv4", "secrets", "secret_files", "env", "inputs", "steps", "targets"}
	inputFields  = []string{"label", "type", "required", "default", "options", "max_bytes", "help", "link", "link_text"}
	stepFields   = []string{"title", "text", "copy", "link", "link_text"}
	categories   = []string{"agents", "ai", "self-hosted", "data"}
	inputTypes   = []string{"text", "email", "password", "select"}
	targetFields = []string{"recommended", "machine", "sprite"}
)

// PostgresPlans are the plan keys that fly mpg create takes. Load checks a
// template's plan against them before anything is created.
var PostgresPlans []string

type checker struct {
	file     string
	problems Problems
	warnings []string
}

func (c *checker) line(where, format string, args ...any) string {
	reason := fmt.Sprintf(format, args...)
	if where == "" {
		return fmt.Sprintf("%s: %s", c.file, reason)
	}

	return fmt.Sprintf("%s: %s: %s", c.file, where, reason)
}

func (c *checker) add(where, format string, args ...any) {
	c.problems = append(c.problems, c.line(where, format, args...))
}

func (c *checker) warn(where, format string, args ...any) {
	c.warnings = append(c.warnings, c.line(where, format, args...))
}

// Load reads the template in dir and checks it against FORMAT.md. It returns
// Problems when the folder breaks the format.
func Load(dir string) (*Template, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}

	t := &Template{ID: filepath.Base(abs), Dir: abs}
	text, err := os.ReadFile(filepath.Join(abs, TemplateFile))
	if err != nil {
		return nil, fmt.Errorf("%s has no %s: %w", dir, TemplateFile, err)
	}

	c := &checker{file: TemplateFile}
	if !idPattern.MatchString(t.ID) || t.ID == "deploy" {
		c.add("", "the folder's name %q isn't a template ID: lowercase letters, digits and hyphens, and not \"deploy\"", t.ID)
	}

	spec := map[string]any{}
	if err := toml.Unmarshal(text, &spec); err != nil {
		var derr *toml.DecodeError
		if errors.As(err, &derr) {
			row, col := derr.Position()
			return nil, fmt.Errorf("%s: row %d column %d: %s", TemplateFile, row, col, derr.Error())
		}

		return nil, fmt.Errorf("%s: %w", TemplateFile, err)
	}

	t.parseSpec(c, spec, string(text))
	t.checkConfig(c)
	t.checkFiles(c)

	if len(c.problems) > 0 {
		return nil, c.problems
	}
	t.Warnings = c.warnings

	return t, nil
}

func (t *Template) parseSpec(c *checker, spec map[string]any, text string) {
	for _, key := range sortedKeys(spec) {
		if !slices.Contains(topFields, key) {
			c.add(key, "unknown field")
		}
	}

	switch format, ok := spec["format"].(int64); {
	case !ok:
		c.add("format", "required, as an integer")
	case format > 1:
		c.add("format", "format = %d is newer than this flyctl knows (1)", format)
	case format != 1:
		c.add("format", "must be 1")
	}

	t.Name = requiredString(c, spec, "name")
	t.Summary = requiredString(c, spec, "summary")
	t.Category = requiredString(c, spec, "category")
	t.Logo = requiredString(c, spec, "logo")
	t.Website = requiredString(c, spec, "website")
	t.Source = requiredString(c, spec, "source")

	if n := len([]rune(t.Summary)); n > 80 {
		c.add("summary", "%d characters; at most 80", n)
	}
	if t.Category != "" && !slices.Contains(categories, t.Category) {
		c.add("category", "%q isn't one of %s", t.Category, strings.Join(categories, ", "))
	}
	for _, key := range []string{"website", "source"} {
		if v, _ := spec[key].(string); v != "" && !strings.HasPrefix(v, "https://") && !strings.HasPrefix(v, "http://") {
			c.add(key, "must be a URL")
		}
	}
	if t.Logo != "" {
		t.checkLogo(c)
	}

	if v, ok := spec["ha"]; ok {
		ha, isBool := v.(bool)
		if !isBool {
			c.add("ha", "must be true or false")
		}
		t.HA = ha
	}

	t.parseServices(c, spec)

	t.IPv4 = "shared"
	if v, ok := spec["ipv4"]; ok {
		ipv4, _ := v.(string)
		if ipv4 != "shared" && ipv4 != "dedicated" {
			c.add("ipv4", "must be \"shared\" or \"dedicated\"")
		}
		t.IPv4 = ipv4
	}

	t.Secrets = stringTable(c, spec, "secrets")
	t.SecretFiles = stringTable(c, spec, "secret_files")
	t.Env = stringTable(c, spec, "env")
	t.parseInputs(c, spec, text)
	t.parseSteps(c, spec)
	t.parseTargets(c, spec)

	for _, s := range t.Secrets {
		checkValue(c, "[secrets] "+s.Name, s.Value, inSecrets, t)
	}
	t.checkKeys(c)
	for _, f := range t.SecretFiles {
		t.checkSecretFile(c, f)
		if slices.ContainsFunc(t.Secrets, func(s Pair) bool { return s.Name == f.Name }) {
			c.add("[secret_files] "+f.Name, "also in [secrets]")
		}
		if slices.ContainsFunc(t.Env, func(e Pair) bool { return e.Name == f.Name }) {
			c.add("[secret_files] "+f.Name, "also in [env]")
		}
	}
	for _, e := range t.Env {
		checkValue(c, "[env] "+e.Name, e.Value, inEnv, t)
		if slices.ContainsFunc(t.Secrets, func(s Pair) bool { return s.Name == e.Name }) {
			c.add("[env] "+e.Name, "also in [secrets]")
		}
	}
	for _, in := range t.Inputs {
		if slices.ContainsFunc(t.Secrets, func(s Pair) bool { return s.Name == in.Name }) {
			c.add("[inputs."+in.Name+"]", "a secret has the same name")
		}
		if slices.ContainsFunc(t.SecretFiles, func(f Pair) bool { return f.Name == in.Name }) {
			c.add("[inputs."+in.Name+"]", "a secret file has the same name")
		}
		if slices.ContainsFunc(t.Env, func(e Pair) bool { return e.Name == in.Name }) {
			c.add("[inputs."+in.Name+"]", "an [env] value has the same name")
		}
	}
	for i, step := range t.Steps {
		t.checkStep(c, i+1, step)
	}
}

func (t *Template) checkLogo(c *checker) {
	path := filepath.Join(t.Dir, t.Logo)
	ext := strings.ToLower(filepath.Ext(t.Logo))
	if strings.Contains(t.Logo, "/") || (ext != ".svg" && ext != ".png") {
		c.warn("logo", "%q must be an SVG or PNG file in the folder", t.Logo)
		return
	}

	data, err := os.ReadFile(path)
	if err != nil {
		c.warn("logo", "%q isn't in the folder", t.Logo)
		return
	}

	if ext == ".png" {
		f, err := os.Open(path)
		if err != nil {
			c.warn("logo", "%v", err)
			return
		}
		defer f.Close()
		cfg, err := png.DecodeConfig(f)
		switch {
		case err != nil:
			c.warn("logo", "%q isn't a PNG: %v", t.Logo, err)
		case cfg.Width < 256 && cfg.Height < 256:
			c.warn("logo", "%q is %dx%d; a PNG must be at least 256 px", t.Logo, cfg.Width, cfg.Height)
		}

		return
	}

	svg := strings.ToLower(string(data))
	switch {
	case strings.Contains(svg, "<script"):
		c.warn("logo", "the SVG holds a <script>")
	case regexp.MustCompile(`\son[a-z]+\s*=`).MatchString(svg):
		c.warn("logo", "the SVG holds an on… attribute")
	case regexp.MustCompile(`href\s*=\s*["']\s*(https?:|//)`).MatchString(svg),
		regexp.MustCompile(`url\(\s*["']?\s*(https?:|//)`).MatchString(svg):
		c.warn("logo", "the SVG links to an outside file")
	}
}

func (t *Template) parseServices(c *checker, spec map[string]any) {
	switch v := spec["postgres"].(type) {
	case nil:
	case string:
		t.Postgres = &Postgres{Plan: v}
	case map[string]any:
		t.Postgres = &Postgres{}
		for _, key := range sortedKeys(v) {
			if key != "plan" && key != "extensions" {
				c.add("postgres."+key, "unknown key")
			}
		}
		if plan, ok := v["plan"].(string); ok {
			t.Postgres.Plan = plan
		} else {
			c.add("postgres.plan", "required, as a string")
		}
		if exts, ok := v["extensions"]; ok {
			list, isList := exts.([]any)
			if !isList {
				c.add("postgres.extensions", "must be a list of strings")
			}
			for _, e := range list {
				name, isString := e.(string)
				if !isString || name == "" {
					c.add("postgres.extensions", "must be a list of strings")
					break
				}
				t.Postgres.Extensions = append(t.Postgres.Extensions, name)
			}
		}
	default:
		c.add("postgres", "must be a plan or a table")
	}
	if t.Postgres != nil && t.Postgres.Plan != "" && len(PostgresPlans) > 0 && !slices.Contains(PostgresPlans, t.Postgres.Plan) {
		c.add("postgres", "unknown plan %q; fly mpg plans lists them: %s", t.Postgres.Plan, strings.Join(PostgresPlans, ", "))
	}

	switch v := spec["redis"].(type) {
	case nil:
	case string:
		t.Redis = &Redis{Plan: v}
	case map[string]any:
		t.Redis = &Redis{}
		for _, key := range sortedKeys(v) {
			if key != "plan" && key != "eviction" {
				c.add("redis."+key, "unknown key")
			}
		}
		if plan, ok := v["plan"]; ok {
			s, isString := plan.(string)
			if !isString {
				c.add("redis.plan", "must be a string")
			}
			t.Redis.Plan = s
		}
		if eviction, ok := v["eviction"]; ok {
			b, isBool := eviction.(bool)
			if !isBool {
				c.add("redis.eviction", "must be true or false")
			}
			t.Redis.Eviction = b
		}
	default:
		c.add("redis", "must be a plan or a table")
	}
	if t.Redis != nil {
		if t.Redis.Plan == "" {
			t.Redis.Plan = "fixed-250mb"
		}
		if t.Redis.Plan != strings.ToLower(t.Redis.Plan) || strings.Contains(t.Redis.Plan, " ") {
			c.add("redis", "plan %q must be lowercase with hyphens, such as fixed-250mb", t.Redis.Plan)
		}
	}

	switch v := spec["storage"].(type) {
	case nil:
	case string:
		if v != "tigris" {
			c.add("storage", "the one value is \"tigris\"")
		}
		t.Storage = true
	default:
		c.add("storage", "the one value is \"tigris\"")
	}
}

func (t *Template) parseInputs(c *checker, spec map[string]any, text string) {
	raw, ok := spec["inputs"]
	if !ok {
		return
	}
	inputs, isTable := raw.(map[string]any)
	if !isTable {
		c.add("inputs", "use [inputs.NAME] tables")
		return
	}

	var order []string
	for _, m := range inputHeader.FindAllStringSubmatch(text, -1) {
		order = append(order, m[1])
	}
	if !slices.Equal(slices.Sorted(slices.Values(order)), sortedKeys(inputs)) {
		c.add("inputs", "use one [inputs.NAME] table for each input")
		order = sortedKeys(inputs)
	}

	for _, name := range order {
		where := "[inputs." + name + "]"
		table, ok := inputs[name].(map[string]any)
		if !ok {
			c.add(where, "must be a table")
			continue
		}
		if !namePattern.MatchString(name) {
			c.add(where, "the name must be letters, digits and underscores, as an environment variable")
		}
		for _, key := range sortedKeys(table) {
			if !slices.Contains(inputFields, key) {
				c.add(where, "unknown key %q", key)
			}
		}

		in := Input{Name: name}
		in.Label = requiredString(&checker{}, table, "label")
		if in.Label == "" {
			c.add(where, "label is required")
		}
		in.Type, _ = table["type"].(string)
		if !slices.Contains(inputTypes, in.Type) {
			c.add(where, "type must be one of %s", strings.Join(inputTypes, ", "))
		}
		if v, ok := table["required"]; ok {
			b, isBool := v.(bool)
			if !isBool {
				c.add(where, "required must be true or false")
			}
			in.Required = b
		}
		in.Default = optionalString(c, where, table, "default")
		in.Help = optionalString(c, where, table, "help")
		in.Link = optionalString(c, where, table, "link")
		in.LinkText = optionalString(c, where, table, "link_text")
		if (in.Link == "") != (in.LinkText == "") {
			c.add(where, "link and link_text go together")
		}

		if v, ok := table["max_bytes"]; ok {
			n, isInt := v.(int64)
			if !isInt || n < 1 {
				c.add(where, "max_bytes must be a positive integer")
			}
			in.MaxBytes = int(n)
		}
		if in.Type == "password" && in.MaxBytes == 0 {
			c.add(where, "a password input needs max_bytes")
		}

		if v, ok := table["options"]; ok {
			list, isList := v.([]any)
			if !isList {
				c.add(where, "options must be a list of { label, value } tables")
			}
			for _, o := range list {
				opt, isTable := o.(map[string]any)
				label, _ := opt["label"].(string)
				value, _ := opt["value"].(string)
				if !isTable || label == "" || value == "" || len(opt) != 2 {
					c.add(where, "each option is { label = \"…\", value = \"…\" }")
					continue
				}
				in.Options = append(in.Options, Option{Label: label, Value: value})
			}
		}
		if (in.Type == "select") != (len(in.Options) > 0) {
			c.add(where, "options go with type = \"select\", and a select needs them")
		}

		if in.Default != "" {
			if in.Type == "select" {
				if !slices.ContainsFunc(in.Options, func(o Option) bool { return o.Value == in.Default }) {
					c.add(where, "the default %q isn't one of the option values", in.Default)
				}
			} else {
				checkValue(c, where+" default", in.Default, inDefault, t)
			}
		}

		t.Inputs = append(t.Inputs, in)
	}
}

func (t *Template) parseSteps(c *checker, spec map[string]any) {
	raw, ok := spec["steps"]
	if !ok {
		return
	}
	list, isList := raw.([]any)
	if !isList {
		c.add("steps", "use [[steps]] tables")
		return
	}

	for i, s := range list {
		where := fmt.Sprintf("[[steps]] %d", i+1)
		table, ok := s.(map[string]any)
		if !ok {
			c.add(where, "must be a table")
			continue
		}
		for _, key := range sortedKeys(table) {
			if !slices.Contains(stepFields, key) {
				c.add(where, "unknown key %q", key)
			}
		}
		step := Step{
			Title:    optionalString(c, where, table, "title"),
			Text:     optionalString(c, where, table, "text"),
			Copy:     optionalString(c, where, table, "copy"),
			Link:     optionalString(c, where, table, "link"),
			LinkText: optionalString(c, where, table, "link_text"),
		}
		t.Steps = append(t.Steps, step)
	}
}

func (t *Template) checkStep(c *checker, n int, step Step) {
	where := fmt.Sprintf("[[steps]] %d", n)
	if step.Title == "" {
		c.add(where, "title is required")
	}
	if step.Copy != "" && step.Link != "" {
		c.add(where, "a step has copy or link, not both")
	}
	if (step.Link == "") != (step.LinkText == "") {
		c.add(where, "link and link_text go together")
	}

	checkValue(c, where+" copy", step.Copy, inStepCopy, t)
	checkValue(c, where+" link", step.Link, inStep, t)
	checkValue(c, where+" title", step.Title, inStep, t)
	checkValue(c, where+" text", step.Text, inStepText, t)
}

func (t *Template) parseTargets(c *checker, spec map[string]any) {
	raw, ok := spec["targets"]
	if !ok {
		c.add("targets", "[targets] is required")
		return
	}
	targets, isTable := raw.(map[string]any)
	if !isTable {
		c.add("targets", "must be a table")
		return
	}
	for _, key := range sortedKeys(targets) {
		if !slices.Contains(targetFields, key) {
			c.add("targets."+key, "unknown target; the targets are machine and sprite")
		}
	}

	if m, ok := targets["machine"]; ok {
		table, isTable := m.(map[string]any)
		if !isTable {
			c.add("targets.machine", "must be a table")
		} else {
			for _, key := range sortedKeys(table) {
				if key != "why" {
					c.add("targets.machine", "unknown key %q", key)
				}
			}
			t.Targets.Machine = &MachineTarget{Why: optionalString(c, "targets.machine", table, "why")}
			if t.Targets.Machine.Why == "" {
				c.add("targets.machine", "why is required")
			}
		}
	}

	if s, ok := targets["sprite"]; ok {
		table, isTable := s.(map[string]any)
		if !isTable {
			c.add("targets.sprite", "must be a table")
		} else {
			for _, key := range sortedKeys(table) {
				if key != "why" && key != "setup" && key != "auto_idle" {
					c.add("targets.sprite", "unknown key %q", key)
				}
			}
			sprite := &SpriteTarget{
				Why:      optionalString(c, "targets.sprite", table, "why"),
				Setup:    optionalString(c, "targets.sprite", table, "setup"),
				AutoIdle: true,
			}
			if v, ok := table["auto_idle"]; ok {
				b, isBool := v.(bool)
				if !isBool {
					c.add("targets.sprite", "auto_idle must be true or false")
				}
				sprite.AutoIdle = b
			}
			if sprite.Why == "" {
				c.add("targets.sprite", "why is required")
			}
			switch {
			case sprite.Setup == "":
				c.add("targets.sprite", "setup is required")
			case filepath.IsAbs(sprite.Setup) || strings.Contains(sprite.Setup, ".."):
				c.add("targets.sprite", "setup must be a file in the folder")
			default:
				data, err := os.ReadFile(filepath.Join(t.Dir, sprite.Setup))
				switch {
				case err != nil:
					c.add("targets.sprite", "setup %q isn't a file in the folder", sprite.Setup)
				case slices.Contains(strings.Split(string(data), "\n"), spriteSetupEnd):
					c.add("targets.sprite", "setup %q can't hold a line %s", sprite.Setup, spriteSetupEnd)
				}
			}
			t.Targets.Sprite = sprite
		}
	}

	if t.Targets.Machine == nil && t.Targets.Sprite == nil {
		c.add("targets", "list at least one target: [targets.machine] or [targets.sprite]")
	}

	t.Targets.Recommended, _ = targets["recommended"].(string)
	switch t.Targets.Recommended {
	case "":
		c.add("targets.recommended", "required: machine or sprite")
	case "machine":
		if t.Targets.Machine == nil {
			c.add("targets.recommended", "\"machine\" isn't a listed target")
		}
	case "sprite":
		if t.Targets.Sprite == nil {
			c.add("targets.recommended", "\"sprite\" isn't a listed target")
		}
	default:
		c.add("targets.recommended", "must be machine or sprite")
	}
}

func (t *Template) checkConfig(c *checker) {
	fc := &checker{file: ConfigFile}
	defer func() { c.problems = append(c.problems, fc.problems...) }()

	text, err := os.ReadFile(filepath.Join(t.Dir, ConfigFile))
	if errors.Is(err, fs.ErrNotExist) && t.Targets.Machine == nil {
		return
	}
	if err != nil {
		fc.add("", "missing")
		return
	}
	cfg := map[string]any{}
	if err := toml.Unmarshal(text, &cfg); err != nil {
		fc.add("", "%v", err)
		return
	}

	if _, ok := cfg["app"]; ok {
		fc.add("app", "leave it out: the launch adds it")
	}
	if _, ok := cfg["primary_region"]; ok {
		fc.add("primary_region", "leave it out: the launch adds it")
	}

	build, _ := cfg["build"].(map[string]any)
	image, _ := build["image"].(string)
	switch {
	case image == "":
		fc.add("[build] image", "required: a public image, pinned by digest")
	case !strings.Contains(image, "@sha256:"):
		fc.add("[build] image", "%q must be pinned by digest (@sha256:…)", image)
	}

	for _, name := range configLocalFiles(filepath.Join(t.Dir, ConfigFile)) {
		data, err := os.ReadFile(filepath.Join(t.Dir, filepath.Base(name)))
		switch {
		case strings.ContainsAny(name, `/\`):
			fc.add("[[files]]", "local_path %q must be a file in the folder itself", name)
		case err != nil:
			fc.add("[[files]]", "local_path %q isn't in the folder", name)
		case !utf8.Valid(data):
			fc.add("[[files]]", "local_path %q must be a text file", name)
		}
	}

	mc, ok := cfg["machine_config"]
	if !ok {
		return
	}
	name, isString := mc.(string)
	if !isString || name == "" || strings.HasPrefix(strings.TrimSpace(name), "{") {
		fc.add("machine_config", "must name a JSON file in the folder, such as containers.json")
		return
	}
	if strings.ContainsAny(name, `/\`) || !strings.HasSuffix(name, ".json") {
		fc.add("machine_config", "%q must be a .json file in the folder itself", name)
		return
	}
	data, err := os.ReadFile(filepath.Join(t.Dir, name))
	if err != nil {
		fc.add("machine_config", "%q isn't in the folder", name)
		return
	}

	jc := &checker{file: name}
	defer func() { fc.problems = append(fc.problems, jc.problems...) }()
	var config struct {
		Containers []struct {
			Name  string `json:"name"`
			Image string `json:"image"`
		} `json:"containers"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		jc.add("", "%v", err)
		return
	}
	for _, ctr := range config.Containers {
		if ctr.Image != "" && ctr.Image != "." && !strings.Contains(ctr.Image, "@sha256:") {
			jc.add("container "+ctr.Name, "image %q must be pinned by digest (@sha256:…)", ctr.Image)
		}
	}
	t.MachineConfig = name
}

func (t *Template) checkFiles(parent *checker) {
	c := &checker{file: "the folder"}
	defer func() { parent.problems = append(parent.problems, c.problems...) }()
	allowed := map[string]bool{ConfigFile: true, TemplateFile: true, "README.md": true, "about.md": true}
	if t.Logo != "" {
		allowed[t.Logo] = true
	}
	if t.MachineConfig != "" {
		allowed[t.MachineConfig] = true
	}
	if t.Targets.Sprite != nil {
		allowed[filepath.ToSlash(filepath.Clean(t.Targets.Sprite.Setup))] = true
	}
	for _, f := range configLocalFiles(filepath.Join(t.Dir, ConfigFile)) {
		allowed[filepath.ToSlash(filepath.Clean(f))] = true
	}

	if _, err := os.Stat(filepath.Join(t.Dir, "README.md")); err != nil {
		c.add("", "the folder has no README.md")
	}

	_ = filepath.WalkDir(t.Dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(t.Dir, path)
		if rel == "." {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") && !allowed[filepath.ToSlash(rel)] {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			c.add("", "%s is a symbolic link; a template holds regular files only", filepath.ToSlash(rel))
			return nil
		}
		if !allowed[filepath.ToSlash(rel)] {
			c.add("", "%s isn't a file the template needs (FORMAT.md, rule 8)", filepath.ToSlash(rel))
		}

		return nil
	})
}

func configLocalFiles(path string) []string {
	text, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var cfg struct {
		Files []struct {
			LocalPath string `toml:"local_path"`
		} `toml:"files"`
	}
	if toml.Unmarshal(text, &cfg) != nil {
		return nil
	}
	var out []string
	for _, f := range cfg.Files {
		if f.LocalPath != "" {
			out = append(out, f.LocalPath)
		}
	}

	return out
}

func requiredString(c *checker, table map[string]any, key string) string {
	v, ok := table[key].(string)
	if !ok || strings.TrimSpace(v) == "" {
		c.add(key, "required, as a string")
	}
	return v
}

func optionalString(c *checker, where string, table map[string]any, key string) string {
	v, ok := table[key]
	if !ok {
		return ""
	}
	s, isString := v.(string)
	if !isString {
		c.add(where, "%s must be a string", key)
	}

	return s
}

func stringTable(c *checker, spec map[string]any, section string) []Pair {
	raw, ok := spec[section]
	if !ok {
		return nil
	}
	table, isTable := raw.(map[string]any)
	if !isTable {
		c.add("["+section+"]", "must be a table of strings")
		return nil
	}
	var out []Pair
	for _, name := range sortedKeys(table) {
		value, isString := table[name].(string)
		where := "[" + section + "] " + name
		if !namePattern.MatchString(name) {
			c.add(where, "the name must be letters, digits and underscores, as an environment variable")
		}
		if !isString {
			c.add(where, "must be a string")
			continue
		}
		out = append(out, Pair{Name: name, Value: value})
	}

	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	return keys
}
