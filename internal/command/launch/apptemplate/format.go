// Package apptemplate launches an app template: a folder with fly.toml and
// fly-template.toml, in the format = 1 that the templates repo's FORMAT.md
// describes.
package apptemplate

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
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

	Name string
	HA   bool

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
	Unpinned      []string
}

type Pair struct {
	Name  string
	Value string
}

type Postgres struct {
	Plan       string   `toml:"plan"`
	Extensions []string `toml:"extensions"`
}

// UnmarshalText reads postgres = "plan", the short form of the table.
func (p *Postgres) UnmarshalText(plan []byte) error {
	p.Plan = string(plan)
	return nil
}

type Redis struct {
	Plan     string `toml:"plan"`
	Eviction bool   `toml:"eviction"`
}

// UnmarshalText reads redis = "plan", the short form of the table.
func (r *Redis) UnmarshalText(plan []byte) error {
	r.Plan = string(plan)
	return nil
}

type Input struct {
	Name     string   `toml:"-"`
	Label    string   `toml:"label"`
	Type     string   `toml:"type"`
	Required bool     `toml:"required"`
	Default  string   `toml:"default"`
	Options  []Option `toml:"options"`
	MaxBytes int      `toml:"max_bytes"`
	Help     string   `toml:"help"`
	Link     string   `toml:"link"`
	LinkText string   `toml:"link_text"`
}

type Option struct {
	Label string `toml:"label"`
	Value string `toml:"value"`
}

type Step struct {
	Title    string `toml:"title"`
	Text     string `toml:"text"`
	Copy     string `toml:"copy"`
	Link     string `toml:"link"`
	LinkText string `toml:"link_text"`
}

type Targets struct {
	Recommended string
	Machine     *MachineTarget
	Sprite      *SpriteTarget
}

type MachineTarget struct {
	Why string `toml:"why"`
}

type SpriteTarget struct {
	Why             string
	Setup           string
	AutoIdle        bool
	RequireSprites2 bool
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

	inputTypes = []string{"text", "email", "password", "select"}
)

type spec struct {
	Format                                   int    `toml:"format"`
	Name                                     string `toml:"name"`
	Summary, Category, Logo, Website, Source string
	HA                                       bool              `toml:"ha"`
	Postgres                                 *Postgres         `toml:"postgres"`
	Redis                                    *Redis            `toml:"redis"`
	Storage                                  string            `toml:"storage"`
	IPv4                                     string            `toml:"ipv4"`
	Secrets                                  map[string]string `toml:"secrets"`
	SecretFiles                              map[string]string `toml:"secret_files"`
	Env                                      map[string]string `toml:"env"`
	Inputs                                   map[string]Input  `toml:"inputs"`
	Steps                                    []Step            `toml:"steps"`
	Targets                                  *struct {
		Recommended string         `toml:"recommended"`
		Machine     *MachineTarget `toml:"machine"`
		Sprite      *struct {
			Why             string `toml:"why"`
			Setup           string `toml:"setup"`
			AutoIdle        *bool  `toml:"auto_idle"`
			RequireSprites2 bool   `toml:"require_sprites_2"`
		} `toml:"sprite"`
	} `toml:"targets"`
}

// PostgresPlans are the plan keys that fly mpg create takes. Load checks a
// template's plan against them before anything is created.
var PostgresPlans []string

type checker struct {
	file     string
	problems Problems
}

func (c *checker) add(where, format string, args ...any) {
	reason := fmt.Sprintf(format, args...)
	if where == "" {
		c.problems = append(c.problems, fmt.Sprintf("%s: %s", c.file, reason))
	} else {
		c.problems = append(c.problems, fmt.Sprintf("%s: %s: %s", c.file, where, reason))
	}
}

// Load reads the template in dir and checks it against FORMAT.md. It returns
// Problems when the folder breaks the format.
func Load(dir string) (*Template, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if abs, err = filepath.EvalSymlinks(abs); err != nil {
		return nil, err
	}

	t := &Template{ID: filepath.Base(abs), Dir: abs}
	text, err := os.ReadFile(filepath.Join(abs, TemplateFile))
	if err != nil {
		return nil, fmt.Errorf("%s has no %s: %w", dir, TemplateFile, err)
	}

	c := &checker{file: TemplateFile}
	if !idPattern.MatchString(t.ID) {
		c.add("", "the folder's name %q isn't a template ID: lowercase letters, digits and hyphens", t.ID)
	}

	var raw map[string]any
	if err := toml.Unmarshal(text, &raw); err != nil {
		return nil, fmt.Errorf("%s: %s", TemplateFile, decodeReason(err))
	}
	if n, _ := raw["format"].(int64); n > 1 {
		return nil, fmt.Errorf("%s: format = %d is newer than this flyctl knows (1)", TemplateFile, n)
	}
	checkCase(c, "", raw)

	var s spec
	err = toml.NewDecoder(bytes.NewReader(text)).DisallowUnknownFields().Decode(&s)
	var strict *toml.StrictMissingError
	switch {
	case errors.As(err, &strict):
		for _, e := range strict.Errors {
			row, col := e.Position()
			c.add("", "row %d column %d: unknown key %s", row, col, strings.Join(e.Key(), "."))
		}
	case err != nil:
		return nil, fmt.Errorf("%s: %s", TemplateFile, decodeReason(err))
	}

	t.parseSpec(c, &s, string(text))
	t.checkConfig(c)
	t.checkFiles(c)

	if len(c.problems) > 0 {
		return nil, c.problems
	}

	return t, nil
}

func decodeReason(err error) string {
	var derr *toml.DecodeError
	if !errors.As(err, &derr) {
		return err.Error()
	}
	row, col := derr.Position()
	where := fmt.Sprintf("row %d column %d: ", row, col)
	if key := derr.Key(); len(key) > 0 {
		where += strings.Join(key, ".") + ": "
	}
	reason := strings.TrimPrefix(derr.Error(), "toml: ")
	if got, want, ok := strings.Cut(reason, " into "); ok {
		want = want[strings.LastIndex(want, " ")+1:]
		reason = got + " into " + want
		if strings.ContainsAny(want, ".[}") {
			reason = "wrong type:" + strings.TrimPrefix(got, "cannot decode TOML")
		}
	}

	return where + reason
}

func checkCase(c *checker, path string, v any) {
	switch v := v.(type) {
	case []any:
		for _, e := range v {
			checkCase(c, path, e)
		}
	case map[string]any:
		named := slices.Contains([]string{"secrets.", "secret_files.", "env.", "inputs."}, path)
		for _, key := range sortedKeys(v) {
			if !named && key != strings.ToLower(key) {
				c.add("", "unknown key %s%s: keys are lowercase", path, key)
			}
			checkCase(c, path+key+".", v[key])
		}
	}
}

func (t *Template) parseSpec(c *checker, s *spec, text string) {
	if s.Format != 1 {
		c.add("format", "required: format = 1")
	}
	if t.Name = s.Name; strings.TrimSpace(t.Name) == "" {
		c.add("name", "required")
	}
	t.HA = s.HA
	t.parseServices(c, s)
	if t.IPv4 = cmp.Or(s.IPv4, "shared"); t.IPv4 != "shared" && t.IPv4 != "dedicated" {
		c.add("ipv4", "must be \"shared\" or \"dedicated\"")
	}
	t.Secrets = pairs(c, "secrets", s.Secrets)
	t.SecretFiles = pairs(c, "secret_files", s.SecretFiles)
	t.Env = pairs(c, "env", s.Env)
	t.parseInputs(c, s.Inputs, text)
	t.Steps = s.Steps
	t.parseTargets(c, s)

	t.checkKeys(c)
	first := map[string]string{}
	claim := func(where, name string) {
		if other, ok := first[name]; ok {
			c.add(where, "%s has the same name", other)
		} else {
			first[name] = where
		}
	}
	for _, p := range t.Secrets {
		checkValue(c, "[secrets] "+p.Name, p.Value, inSecrets, t)
		claim("[secrets] "+p.Name, p.Name)
	}
	for _, f := range t.SecretFiles {
		t.checkSecretFile(c, f)
		claim("[secret_files] "+f.Name, f.Name)
	}
	for _, e := range t.Env {
		checkValue(c, "[env] "+e.Name, e.Value, inEnv, t)
		claim("[env] "+e.Name, e.Name)
	}
	for _, in := range t.Inputs {
		claim("[inputs."+in.Name+"]", in.Name)
	}
	for i, step := range t.Steps {
		where := fmt.Sprintf("[[steps]] %d", i+1)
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
}

func (t *Template) parseServices(c *checker, s *spec) {
	if t.Postgres = s.Postgres; t.Postgres != nil {
		switch {
		case t.Postgres.Plan == "":
			c.add("postgres", "plan is required")
		case len(PostgresPlans) > 0 && !slices.Contains(PostgresPlans, t.Postgres.Plan):
			c.add("postgres", "unknown plan %q; fly mpg plans lists them: %s", t.Postgres.Plan, strings.Join(PostgresPlans, ", "))
		}
		if slices.Contains(t.Postgres.Extensions, "") {
			c.add("postgres.extensions", "an extension name can't be empty")
		}
	}
	if t.Redis = s.Redis; t.Redis != nil {
		t.Redis.Plan = cmp.Or(t.Redis.Plan, "fixed-250mb")
		if t.Redis.Plan != strings.ToLower(t.Redis.Plan) || strings.Contains(t.Redis.Plan, " ") {
			c.add("redis", "plan %q must be lowercase with hyphens, such as fixed-250mb", t.Redis.Plan)
		}
	}
	if s.Storage != "" && s.Storage != "tigris" {
		c.add("storage", "the one value is \"tigris\"")
	}
	t.Storage = s.Storage != ""
}

func (t *Template) parseInputs(c *checker, inputs map[string]Input, text string) {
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
		in := inputs[name]
		in.Name = name
		if !namePattern.MatchString(name) {
			c.add(where, "the name must be letters, digits and underscores, as an environment variable")
		}
		if strings.TrimSpace(in.Label) == "" {
			c.add(where, "label is required")
		}
		if !slices.Contains(inputTypes, in.Type) {
			c.add(where, "type must be one of %s", strings.Join(inputTypes, ", "))
		}
		if (in.Link == "") != (in.LinkText == "") {
			c.add(where, "link and link_text go together")
		}
		if in.MaxBytes < 0 {
			c.add(where, "max_bytes must be a positive integer")
		}
		if in.Type == "password" && in.MaxBytes <= 0 {
			c.add(where, "a password input needs max_bytes")
		}
		if slices.ContainsFunc(in.Options, func(o Option) bool { return o.Label == "" || o.Value == "" }) {
			c.add(where, "each option is { label = \"…\", value = \"…\" }")
		}
		if (in.Type == "select") != (len(in.Options) > 0) {
			c.add(where, "options go with type = \"select\", and a select needs them")
		}

		switch {
		case in.Default == "":
		case in.Type != "select":
			checkValue(c, where+" default", in.Default, inDefault, t)
		case !slices.ContainsFunc(in.Options, func(o Option) bool { return o.Value == in.Default }):
			c.add(where, "the default %q isn't one of the option values", in.Default)
		}

		t.Inputs = append(t.Inputs, in)
	}
}

func (t *Template) parseTargets(c *checker, s *spec) {
	if s.Targets == nil {
		c.add("targets", "[targets] is required")
		return
	}
	t.Targets = Targets{Recommended: s.Targets.Recommended, Machine: s.Targets.Machine}
	if t.Targets.Machine != nil && t.Targets.Machine.Why == "" {
		c.add("targets.machine", "why is required")
	}

	if raw := s.Targets.Sprite; raw != nil {
		sprite := &SpriteTarget{Why: raw.Why, Setup: raw.Setup, AutoIdle: raw.AutoIdle == nil || *raw.AutoIdle, RequireSprites2: raw.RequireSprites2}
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

	if t.Targets.Machine == nil && t.Targets.Sprite == nil {
		c.add("targets", "list at least one target: [targets.machine] or [targets.sprite]")
	}

	switch r := t.Targets.Recommended; {
	case r != "machine" && r != "sprite":
		c.add("targets.recommended", "required: machine or sprite")
	case r == "machine" && t.Targets.Machine == nil, r == "sprite" && t.Targets.Sprite == nil:
		c.add("targets.recommended", "%q isn't a listed target", r)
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
	var cfg struct {
		App           *string `toml:"app"`
		PrimaryRegion *string `toml:"primary_region"`
		MachineConfig *string `toml:"machine_config"`
		Build         struct {
			Image string `toml:"image"`
		} `toml:"build"`
		Files []struct {
			LocalPath string `toml:"local_path"`
		} `toml:"files"`
	}
	if err := toml.Unmarshal(text, &cfg); err != nil {
		fc.add("", "%s", decodeReason(err))
		return
	}

	if cfg.App != nil {
		fc.add("app", "leave it out: the launch adds it")
	}
	if cfg.PrimaryRegion != nil {
		fc.add("primary_region", "leave it out: the launch adds it")
	}
	if image := cfg.Build.Image; image == "" {
		fc.add("[build] image", "required: a public image, pinned by digest")
	} else if !strings.Contains(image, "@sha256:") {
		t.Unpinned = append(t.Unpinned, image)
	}

	for _, f := range cfg.Files {
		name := f.LocalPath
		if name == "" {
			continue
		}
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

	if cfg.MachineConfig == nil {
		return
	}
	name := *cfg.MachineConfig
	if strings.ContainsAny(name, `/\{`) || !strings.HasSuffix(name, ".json") {
		fc.add("machine_config", "must name a .json file in the folder itself, such as containers.json")
		return
	}
	data, err := os.ReadFile(filepath.Join(t.Dir, name))
	if err != nil {
		fc.add("machine_config", "%q isn't in the folder", name)
		return
	}

	var config struct {
		Containers []struct {
			Image string `json:"image"`
		} `json:"containers"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		fc.add("machine_config", "%q isn't valid JSON", name)
		return
	}
	for _, ctr := range config.Containers {
		if ctr.Image != "" && ctr.Image != "." && !strings.Contains(ctr.Image, "@sha256:") {
			t.Unpinned = append(t.Unpinned, ctr.Image)
		}
	}
	t.MachineConfig = name
}

func (t *Template) checkFiles(parent *checker) {
	c := &checker{file: "the folder"}
	defer func() { parent.problems = append(parent.problems, c.problems...) }()

	_ = filepath.WalkDir(t.Dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(t.Dir, path)
		if rel == "." {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			c.add("", "%s is a symbolic link; a template holds regular files only", filepath.ToSlash(rel))
		}

		return nil
	})
}

func pairs(c *checker, section string, values map[string]string) []Pair {
	var out []Pair
	for _, name := range sortedKeys(values) {
		if !namePattern.MatchString(name) {
			c.add("["+section+"] "+name, "the name must be letters, digits and underscores, as an environment variable")
		}
		out = append(out, Pair{Name: name, Value: values[name]})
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
