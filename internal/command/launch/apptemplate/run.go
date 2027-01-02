package apptemplate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/pflag"
	"github.com/superfly/flyctl/gql"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command/mpg"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/iostreams"
)

func init() {
	for key := range mpg.MPGPlans {
		PostgresPlans = append(PostgresPlans, key)
	}
	sort.Strings(PostgresPlans)
}

type runner struct {
	self   string
	dir    string
	errOut io.Writer
}

var executable = os.Executable

func newRunner(dir string, errOut io.Writer) (*runner, error) {
	self, err := executable()
	if err != nil {
		return nil, err
	}
	return &runner{self: self, dir: dir, errOut: errOut}, nil
}

func (r *runner) show(note string, args ...string) {
	quoted := make([]string, len(args))
	for i, a := range args {
		if a == "" || strings.ContainsAny(a, " \t\"'$") {
			quoted[i] = strconv.Quote(a)
		} else {
			quoted[i] = a
		}
	}
	line := "→ fly " + strings.Join(quoted, " ")
	if note != "" {
		line += "   # " + note
	}
	fmt.Fprintf(r.errOut, "\n%s\n", line)
}

func (r *runner) run(ctx context.Context, args ...string) error {
	r.show("", args...)
	cmd := exec.CommandContext(ctx, r.self, args...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = r.dir, r.errOut, r.errOut
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("fly %s: %w", strings.Join(args[:min(2, len(args))], " "), err)
	}

	return nil
}

func (r *runner) capture(ctx context.Context, note string, stdin string, args ...string) (string, error) {
	r.show(note, args...)
	var stdout bytes.Buffer
	cmd := exec.CommandContext(ctx, r.self, args...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = r.dir, &stdout, r.errOut
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	err := cmd.Run()
	if err != nil {
		return stdout.String(), fmt.Errorf("fly %s: %w", strings.Join(args[:min(2, len(args))], " "), err)
	}

	return stdout.String(), nil
}

type launch struct {
	t        *Template
	org      string
	region   string
	target   string
	app      string
	inputs   []InputValue
	values   *Values
	r        *runner
	rec      *Record
	recFile  string
	shown    map[string]string
	redisKey string
	public   bool
}

var launchFlags = []string{"template", "input", "target", "name", "org", "region", "yes", "auto-confirm", "verbose", "debug"}

func checkFlags(ctx context.Context) error {
	var unused []string
	flag.FromContext(ctx).Visit(func(f *pflag.Flag) {
		if !slices.Contains(launchFlags, f.Name) {
			unused = append(unused, "--"+f.Name)
		}
	})
	if len(unused) == 0 {
		return nil
	}
	err := fmt.Errorf("%s can't be used with --template", strings.Join(unused, ", "))
	if slices.Contains(unused, "--access-token") {
		err = fmt.Errorf("%w: the commands the launch runs use FLY_ACCESS_TOKEN or the saved login, so set FLY_ACCESS_TOKEN instead", err)
	}

	return err
}

// Launch launches the template in ref, a folder or an ID in the templates repo.
func Launch(ctx context.Context, ref string, checkBilling func(context.Context, *uiex.Organization, bool) error) (err error) {
	if err := checkFlags(ctx); err != nil {
		return err
	}
	streams := iostreams.FromContext(ctx)
	out := streams.ErrOut
	ask := streams.IsInteractive() && !flag.GetYes(ctx)

	dir := ref
	if IsID(ref) {
		tmp, err := os.MkdirTemp("", "fly-template-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		if dir, err = Download(ctx, ref, tmp); err != nil {
			return err
		}
		fmt.Fprintf(out, "Downloaded %s from %s\n", ref, sourceName())
	}

	t, err := Load(dir)
	if err != nil {
		return err
	}
	repo := strings.TrimSuffix(os.Getenv("FLY_TEMPLATES_REPO"), "/")
	if err := checkPins(t, IsID(ref) && (repo == "" || strings.EqualFold(repo, defaultRepo)), out); err != nil {
		return err
	}
	fmt.Fprintf(out, "%s: format 1, ready to launch\n", t.ID)

	l := &launch{t: t}
	if l.target, err = chooseTarget(t, flag.GetString(ctx, "target")); err != nil {
		return err
	}
	if l.target == "sprite" && (t.Postgres != nil || t.Redis != nil || t.Storage) {
		return errors.New("--target sprite: the format has no services on a Sprite")
	}
	if l.target == "sprite" {
		if err := checkSpriteSteps(t); err != nil {
			return err
		}
	}

	given, err := ParseInputFlags(t, flag.GetStringArray(ctx, "input"))
	if err != nil {
		return err
	}

	org, err := prompt.Org(ctx)
	if err != nil {
		return err
	}
	l.org = org.Slug
	if err := checkBilling(ctx, org, ask); err != nil {
		return err
	}
	if l.target == "machine" {
		region, err := prompt.Region(ctx, false, prompt.RegionParams{Message: "Choose a region for the app and its services:"})
		if err != nil {
			return err
		}
		l.region = region.Code
	}

	l.app = flag.GetString(ctx, "name")
	if l.app == "" {
		l.app = t.ID + "-" + strings.ToLower(RandomString(4))
		for strings.ContainsAny(l.app[len(l.app)-4:], "0123456789") {
			l.app = t.ID + "-" + strings.ToLower(RandomString(4))
		}
	}
	if l.recFile, err = recordPath(ctx, l.app); err != nil {
		return err
	}
	if l.r, err = newRunner(os.TempDir(), out); err != nil {
		return err
	}
	if err := l.checkName(ctx); err != nil {
		return err
	}
	l.values = NewValues(l.app)
	l.values.OrgSlug = l.org

	if t.Redis != nil {
		if l.redisKey, err = redisPlanName(ctx, t.Redis.Plan); err != nil {
			return err
		}
	}

	if l.inputs, err = CollectInputs(ctx, t, given, ask, out); err != nil {
		return err
	}

	l.describe(out)
	if ask {
		ok, err := prompt.ConfirmYes(ctx, "Create all this?")
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("nothing was created")
		}
	}

	work, err := os.MkdirTemp("", l.app+"-")
	if err != nil {
		return err
	}
	if err := CopyDir(t.Dir, work); err != nil {
		return err
	}
	l.r.dir = work
	l.rec = &Record{App: l.app, Org: l.org, Region: l.region, Template: t.ID, Target: l.target, Dir: work, Created: time.Now().UTC()}

	start := time.Now()
	launchTarget := l.machine
	if l.target == "sprite" {
		launchTarget = l.sprite
	}
	if err := launchTarget(ctx); err != nil {
		fmt.Fprintf(out, "\nThe launch stopped: %v\n", err)
		if _, serr := os.Stat(l.recFile); serr == nil {
			fmt.Fprintf(out, "To remove what it made: fly apps destroy %s --template-app\n", l.app)
		}
		return err
	}

	l.finish(streams.Out, time.Since(start))

	return nil
}

func sourceName() string {
	repo, ref := os.Getenv("FLY_TEMPLATES_REPO"), os.Getenv("FLY_TEMPLATES_REF")
	if repo == "" {
		repo = defaultRepo
	}
	if ref == "" {
		ref = defaultRef
	}

	return repo + "@" + ref
}

func checkPins(t *Template, gallery bool, out io.Writer) error {
	for _, image := range t.Unpinned {
		if gallery {
			return fmt.Errorf("image %s isn't pinned by digest (@sha256:…), and every image in a template from %s must be", image, defaultRepo)
		}
		fmt.Fprintf(out, "warning: image %s isn't pinned by digest, so a new push to its tag changes what runs\n", image)
	}

	return nil
}

func chooseTarget(t *Template, target string) (string, error) {
	if target == "" {
		target = t.Targets.Recommended
	}
	switch target {
	case "machine":
		if t.Targets.Machine == nil {
			return "", errors.New("the template has no [targets.machine]")
		}
	case "sprite":
		if t.Targets.Sprite == nil {
			return "", errors.New("the template has no [targets.sprite]")
		}
	default:
		return "", fmt.Errorf("--target %q: use machine or sprite", target)
	}

	return target, nil
}

func redisPlanName(ctx context.Context, key string) (string, error) {
	client := flyutil.ClientFromContext(ctx).GenqClient()
	result, err := gql.ListAddOnPlans(ctx, client, gql.AddOnTypeUpstashRedis)
	if err != nil {
		return "", fmt.Errorf("listing Redis plans: %w", err)
	}
	var keys []string
	for _, plan := range result.AddOnPlans.Nodes {
		k := strings.ToLower(strings.Join(strings.Fields(plan.DisplayName), "-"))
		if k == key {
			return plan.DisplayName, nil
		}
		keys = append(keys, k)
	}

	return "", fmt.Errorf("%s: redis plan %q isn't one of %s", TemplateFile, key, strings.Join(keys, ", "))
}

func (l *launch) describe(out io.Writer) {
	t := l.t
	creates := []string{"the app " + l.app}
	if t.Postgres != nil {
		pg := fmt.Sprintf("Managed Postgres %s (%s-db)", t.Postgres.Plan, l.app)
		if len(t.Postgres.Extensions) > 0 {
			pg += " with " + strings.Join(t.Postgres.Extensions, ", ")
		}
		creates = append(creates, pg)
	}
	if t.Redis != nil {
		creates = append(creates, fmt.Sprintf("Upstash Redis %s (%s-redis)", l.redisKey, l.app))
	}
	if t.Storage {
		creates = append(creates, fmt.Sprintf("a Tigris bucket (%s-files)", l.app))
	}
	if t.IPv4 == "dedicated" {
		creates = append(creates, "a dedicated IPv4 address, if fly.toml has a public service ($2 a month)")
	}
	machines := "one Machine for each process"
	if t.HA {
		machines = "two Machines for each process"
	}
	if l.target == "sprite" {
		creates = []string{"the Sprite " + l.app}
		machines = "setup script " + t.Targets.Sprite.Setup
		if !t.Targets.Sprite.AutoIdle {
			machines += ", stays awake"
		}
	}

	fmt.Fprintf(out, "\nLaunching %s (%s)\n", t.Name, t.ID)
	fmt.Fprintf(out, "  Organization  %s\n", l.org)
	if l.region != "" {
		fmt.Fprintf(out, "  Region        %s\n", l.region)
	}
	fmt.Fprintf(out, "  Target        %s, %s\n", l.target, machines)
	fmt.Fprintf(out, "  Creates       %s\n", strings.Join(creates, "\n                "))
	if l.target == "sprite" {
		fmt.Fprintf(out, "  Inputs        %d, passed to the setup script with PUBLIC_URL\n", len(l.inputs))
	} else {
		fmt.Fprintf(out, "  Secrets       %d from [secrets], %d from [secret_files], %d from inputs\n", len(t.Secrets), len(t.SecretFiles), len(l.inputs))
	}
	fmt.Fprintln(out)
}

func (l *launch) save() error {
	return saveRecord(l.recFile, l.rec)
}

func (l *launch) checkName(ctx context.Context) error {
	if l.target == "sprite" {
		out, err := l.r.capture(ctx, "", "", "sprites", "list", "-o", l.org, "--prefix", l.app, "--quiet")
		if err != nil {
			return err
		}
		if slices.Contains(strings.Fields(out), l.app) {
			return fmt.Errorf("the Sprite %s exists already: choose another name with --name", l.app)
		}

		return nil
	}
	found, err := lookupApp(ctx, l.app)
	if err != nil {
		return err
	}
	if found != nil {
		return fmt.Errorf("the app %s exists already: choose another name with --name", l.app)
	}

	return nil
}

func (l *launch) machine(ctx context.Context) error {
	t, r := l.t, l.r

	if err := l.writeConfig(nil); err != nil {
		return err
	}
	if err := l.save(); err != nil {
		return err
	}
	if err := r.run(ctx, "apps", "create", l.app, "--org", l.org); err != nil {
		return err
	}
	found, err := lookupApp(ctx, l.app)
	if err != nil {
		return err
	}
	if found != nil {
		l.rec.AppID = found.ID
		if err := l.save(); err != nil {
			return err
		}
	}

	setByServices := map[string]bool{}

	if t.Postgres != nil {
		name := l.app + "-db"
		out, err := r.capture(ctx, "prints the cluster as JSON", "", "mpg", "create", "--name", name, "--org", l.org, "--region", l.region, "--plan", t.Postgres.Plan, "--json")
		var created struct {
			ID string `json:"id"`
		}
		if jerr := json.Unmarshal([]byte(out), &created); jerr == nil && created.ID != "" {
			l.rec.Postgres = created.ID
			if serr := l.save(); serr != nil {
				return serr
			}
		}
		if err != nil {
			return err
		}
		if created.ID == "" {
			return errors.New("fly mpg create printed no cluster ID")
		}

		out, err = r.capture(ctx, "prints the URL, with its password: not shown", "", "mpg", "attach", created.ID, "-a", l.app)
		if err != nil {
			return err
		}
		uri := ""
		for _, line := range strings.Split(out, "\n") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(line), "DATABASE_URL="); ok {
				uri = v
			}
		}
		if uri == "" {
			return errors.New("fly mpg attach printed no DATABASE_URL")
		}
		if err := l.values.SetPostgres(uri); err != nil {
			return err
		}
		setByServices["DATABASE_URL"] = true

		for _, ext := range t.Postgres.Extensions {
			if err := r.run(ctx, "mpg", "databases", "extensions", "enable", ext, "--cluster", created.ID, "--database", l.values.Service["postgres.database"]); err != nil {
				return err
			}
		}
	}

	if t.Redis != nil {
		name := l.app + "-redis"
		args := []string{"redis", "create", "--name", name, "--org", l.org, "--region", l.region, "--plan", l.redisKey}
		if t.Redis.Eviction {
			args = append(args, "--enable-eviction")
		} else {
			args = append(args, "--disable-eviction")
		}
		args = append(args, "--enable-prodpack=false", "--no-replicas")
		if strings.HasPrefix(t.Redis.Plan, "fixed") {
			args = append(args, "--enable-auto-upgrade=false")
		}
		out, err := r.capture(ctx, "prints the URL, with its password: not shown", "", args...)
		if strings.Contains(out, name) || err == nil {
			l.rec.Redis = name
			if serr := l.save(); serr != nil {
				return serr
			}
		}
		if err != nil {
			return err
		}
		if err := l.values.SetRedis(out); err != nil {
			return err
		}
	}

	if t.Storage {
		name := l.app + "-files"
		out, err := r.capture(ctx, "prints the keys: not shown", "", "storage", "create", "--name", name, "-a", l.app, "--yes")
		if strings.Contains(out, "AWS_ACCESS_KEY_ID") || err == nil {
			l.rec.Storage = name
			if serr := l.save(); serr != nil {
				return serr
			}
		}
		if err != nil {
			return err
		}
		if err := l.values.SetStorage(out); err != nil {
			return err
		}
		for name := range storageSecretNames {
			setByServices[name] = true
		}
	}

	secrets, err := l.secrets()
	if err != nil {
		return err
	}

	var unset []string
	for name := range setByServices {
		if _, named := secrets[name]; !named {
			unset = append(unset, name)
		}
	}
	if len(unset) > 0 {
		sort.Strings(unset)
		args := append([]string{"secrets", "unset", "--stage", "-a", l.app}, unset...)
		if err := r.run(ctx, args...); err != nil {
			return err
		}
	}

	if len(secrets) > 0 {
		names := make([]string, 0, len(secrets))
		var lines strings.Builder
		for _, name := range sortedKeys(secrets) {
			names = append(names, name)
			fmt.Fprintf(&lines, "%s=\"\"\"%s\"\"\"\n", name, secrets[name])
		}
		out, err := r.capture(ctx, "standard input: "+strings.Join(names, ", "), lines.String(), "secrets", "import", "--stage", "-a", l.app)
		fmt.Fprint(r.errOut, out)
		if err != nil {
			return err
		}
	}

	env := map[string]string{}
	for _, e := range t.Env {
		v, err := l.values.Fill(e.Value)
		if err != nil {
			return fmt.Errorf("[env] %s: %w", e.Name, err)
		}
		env[e.Name] = v
	}
	if err := l.writeConfig(env); err != nil {
		return err
	}
	added := fmt.Sprintf("app, primary_region and %d [env] values from %s", len(env), TemplateFile)
	if t.MachineConfig != "" {
		added = fmt.Sprintf("app, primary_region, %d [env] values from %s and %s inline", len(env), TemplateFile, t.MachineConfig)
	}
	fmt.Fprintf(r.errOut, "\nAdded %s to %s\n", added, filepath.Join(r.dir, ConfigFile))

	if l.public {
		v4 := []string{"ips", "allocate-v4", "--shared", "-a", l.app}
		if t.IPv4 == "dedicated" {
			v4 = []string{"ips", "allocate-v4", "--yes", "-a", l.app}
		}
		if err := r.run(ctx, v4...); err != nil {
			return err
		}
		if err := r.run(ctx, "ips", "allocate-v6", "-a", l.app); err != nil {
			return err
		}
	}

	if err := r.run(ctx, "config", "validate", "--strict", "-c", ConfigFile); err != nil {
		fmt.Fprintf(r.errOut, "warning: fly config validate --strict failed: %v\n", err)
	}

	return r.run(ctx, "deploy", "-a", l.app, "-c", ConfigFile, "--ha="+strconv.FormatBool(t.HA))
}

func (l *launch) sprite(ctx context.Context) error {
	t, r := l.t, l.r

	args := []string{"sprites", "create", l.app, "-o", l.org, "--skip-console"}
	if !t.Targets.Sprite.AutoIdle {
		args = append(args, "--no-auto-idle")
	}
	if t.Targets.Sprite.RequireSprites2 {
		args = append(args, "--require-sprites-2")
	}
	if err := r.run(ctx, args...); err != nil {
		return err
	}
	l.rec.Sprite = l.app
	if err := l.save(); err != nil {
		return err
	}

	out, err := r.capture(ctx, "", "", "sprites", "url", l.app, "-o", l.org, "--json")
	if err != nil {
		return err
	}
	var info struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal([]byte(out), &info); err != nil || info.URL == "" {
		return fmt.Errorf("fly sprites url printed no URL")
	}
	l.values.AppURL = strings.TrimRight(info.URL, "/")
	l.values.AppHost = strings.TrimPrefix(strings.TrimPrefix(l.values.AppURL, "https://"), "http://")
	l.public = true

	given := map[string]string{}
	for _, in := range l.inputs {
		given[in.Input.Name] = in.Value
	}
	l.keepShown(given)

	script, err := os.ReadFile(filepath.Join(r.dir, t.Targets.Sprite.Setup))
	if err != nil {
		return err
	}
	sent := []string{"PUBLIC_URL"}
	for _, in := range l.inputs {
		sent = append(sent, in.Input.Name)
	}
	args = []string{"sprites", "exec", "-o", l.org, "-s", l.app, "--", "bash"}
	r.show("standard input: "+strings.Join(append(sent, t.Targets.Sprite.Setup), ", "), args...)
	cmd := exec.CommandContext(ctx, r.self, args...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = r.dir, r.errOut, r.errOut
	cmd.Stdin = strings.NewReader(spriteSetup(string(script), l.values.AppURL, l.inputs))

	return cmd.Run()
}

func checkSpriteSteps(t *Template) error {
	for i, step := range t.Steps {
		for _, name := range StepNames(step.Copy + " " + step.Text) {
			if slices.ContainsFunc(t.Secrets, func(p Pair) bool { return p.Name == name }) || slices.ContainsFunc(t.SecretFiles, func(p Pair) bool { return p.Name == name }) {
				return fmt.Errorf("--target sprite: step %d shows the secret %s, and a Sprite gets no [secrets]", i+1, name)
			}
		}
	}

	return nil
}

const spriteSetupEnd = "SETUP_SH"

func spriteSetup(script, url string, inputs []InputValue) string {
	var b strings.Builder
	export := func(name, value string) {
		fmt.Fprintf(&b, "export %s='%s'\n", name, strings.ReplaceAll(value, "'", `'\''`))
	}
	export("PUBLIC_URL", url)
	for _, in := range inputs {
		export(in.Input.Name, in.Value)
	}
	fmt.Fprintf(&b, "set -e\ncat > ~/setup.sh <<'%s'\n", spriteSetupEnd)
	b.WriteString(strings.TrimRight(script, "\n"))
	fmt.Fprintf(&b, "\n%s\nbash ~/setup.sh\n", spriteSetupEnd)

	return b.String()
}

func (l *launch) secrets() (map[string]string, error) {
	out := map[string]string{}
	var made keys
	for _, s := range l.t.Secrets {
		fill := l.values.Fill
		if isKey(s.Value) {
			fill = made.fill
		}
		v, err := fill(s.Value)
		if err != nil {
			return nil, fmt.Errorf("[secrets] %s: %w", s.Name, err)
		}
		if strings.Contains(v, "\r") || strings.Contains(v, `"""`) {
			return nil, fmt.Errorf("[secrets] %s: the value can't hold a carriage return or \"\"\"", s.Name)
		}
		out[s.Name] = v
	}
	for _, f := range l.t.SecretFiles {
		out[f.Name] = fillSecretFile(f.Value, out)
	}
	for _, in := range l.inputs {
		out[in.Input.Name] = in.Value
	}
	l.keepShown(out)

	return out, nil
}

func (l *launch) keepShown(values map[string]string) {
	l.shown = map[string]string{}
	for _, step := range l.t.Steps {
		for _, name := range StepNames(step.Copy + " " + step.Text) {
			if v, ok := values[name]; ok && !l.t.keyNamed(name) {
				l.shown[name] = v
			}
		}
	}
}

func (l *launch) writeConfig(env map[string]string) error {
	path := filepath.Join(l.r.dir, ConfigFile)
	cfg, err := appconfig.LoadConfig(filepath.Join(l.t.Dir, ConfigFile))
	if err != nil {
		return err
	}
	cfg.AppName = l.app
	cfg.PrimaryRegion = l.region
	l.public = cfg.HTTPService != nil
	for _, svc := range cfg.Services {
		if len(svc.Ports) > 0 {
			l.public = true
		}
	}
	if len(env) > 0 {
		cfg.SetEnvVariables(env)
	}
	if l.t.MachineConfig != "" {
		data, err := os.ReadFile(filepath.Join(l.r.dir, l.t.MachineConfig))
		if err != nil {
			return err
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, data); err != nil {
			return fmt.Errorf("%s: %w", l.t.MachineConfig, err)
		}
		cfg.MachineConfig = compact.String()
	}

	for i, f := range cfg.Files {
		if f.LocalPath == "" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(l.r.dir, f.LocalPath))
		if err != nil {
			return err
		}
		cfg.Files[i].LocalPath, cfg.Files[i].RawValue = "", string(data)
	}

	return cfg.WriteToFile(path)
}

func (l *launch) finish(out io.Writer, took time.Duration) {
	where := "at " + l.values.AppURL
	if !l.public {
		where = "as " + l.app + ", with no public address"
	}
	fmt.Fprintf(out, "\n%s is deployed %s, %s after the first command.\n", l.t.Name, where, took.Round(time.Second))

	if len(l.t.Steps) > 0 {
		fmt.Fprintln(out, "\nNext steps")
		for i, step := range l.t.Steps {
			n := ""
			if len(l.t.Steps) > 1 {
				n = fmt.Sprintf("%d. ", i+1)
			}
			title, _ := l.values.Fill(step.Title)
			fmt.Fprintf(out, "\n  %s%s\n", n, title)
			pad := strings.Repeat(" ", 2+len(n))
			if step.Text != "" {
				fmt.Fprintf(out, "%s%s\n", pad, l.values.FillStep(step.Text, l.shown, false))
			}
			if name, ok := SecretCopy(step.Copy); ok {
				printenv := fmt.Sprintf("fly ssh console -a %s -C \"printenv %s\"", l.app, name)
				switch {
				case l.target == "sprite":
					fmt.Fprintf(out, "%s%s\n%s(shown once)\n", pad, l.shown[name], pad)
				case l.t.keyNamed(name):
					fmt.Fprintf(out, "%s$ %s\n", pad, printenv)
				default:
					fmt.Fprintf(out, "%s%s\n%s(shown once; later: %s)\n", pad, l.shown[name], pad, printenv)
				}
			} else if step.Copy != "" {
				fmt.Fprintf(out, "%s$ %s\n", pad, l.values.FillStep(step.Copy, l.shown, true))
			}
			if step.Link != "" {
				link, _ := l.values.Fill(step.Link)
				fmt.Fprintf(out, "%s%s: %s\n", pad, step.LinkText, link)
			}
		}
	}

	if l.target == "sprite" {
		fmt.Fprintf(out, "\nThe Sprite's address is private: fly sprites url %s -o %s shows who may reach it.\n", l.app, l.org)
	} else {
		fmt.Fprintf(out, "\nThe work copy of the folder: %s (fly deploy there deploys again)\n", l.r.dir)
	}
	fmt.Fprintf(out, "Destroy the app and everything it made: fly apps destroy %s --template-app\n", l.app)
}
