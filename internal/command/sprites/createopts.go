package sprites

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/superfly/flyctl/internal/flag"
)

// createOnlyFlags are the create flags for settings fixed at creation or
// read only then: the image, init, services, access policy and whether the
// sprite starts.
func createOnlyFlags() []flag.Flag {
	return []flag.Flag{
		flag.String{
			Name:        "image",
			Description: "Container image to build the sprite from, with an explicit tag other than latest, or a digest",
		},
		flag.String{
			Name:        "image-auth",
			Description: "Registry credentials for --image, as base64(username:token)",
		},
		flag.Bool{
			Name:        "image-auth-from-docker",
			Description: "Read registry credentials for --image from the Docker config (~/.docker/config.json)",
		},
		flag.String{
			Name:        "init",
			Description: `What runs as the sprite's init: "auto", "systemd" or "none"`,
		},
		flag.Bool{
			Name:        "no-start",
			Description: "Create the sprite without starting it",
		},
		flag.StringArray{
			Name:        "service",
			Description: "Service to declare, as NAME:PORT or NAME:PORT:http|tcp (can be repeated)",
		},
		flag.StringArray{
			Name:        "required-label",
			Description: "Label a token must allow to reach the sprite (can be repeated)",
		},
		flag.String{
			Name:        "external-group-id",
			Description: "Your own identifier for grouping sprites",
		},
	}
}

// accessFlags are the update flags for the access policy and group ID.
func accessFlags() []flag.Flag {
	return []flag.Flag{
		flag.StringArray{
			Name:        "required-label",
			Description: "Label a token must allow to reach the sprite, replacing the current ones (can be repeated)",
		},
		flag.Bool{
			Name:        "clear-required-labels",
			Description: "Remove the labels a token must allow to reach the sprite",
		},
		flag.String{
			Name:        "external-group-id",
			Description: "Your own identifier for grouping sprites",
		},
	}
}

// createOptions adds what the create-only flags set to the sprite config and
// returns the other fields of the create request, or nil when they set
// none. config may be nil and is returned, created when needed.
func createOptions(ctx context.Context, config map[string]any) (map[string]any, map[string]any, error) {
	set := func(key string, v any) {
		if config == nil {
			config = map[string]any{}
		}

		config[key] = v
	}

	image := flag.GetString(ctx, "image")
	imageAuth := flag.GetString(ctx, "image-auth")
	fromDocker := flag.GetBool(ctx, "image-auth-from-docker")

	switch {
	case imageAuth != "" && fromDocker:
		return nil, nil, errors.New("--image-auth and --image-auth-from-docker cannot be combined")
	case (imageAuth != "" || fromDocker) && image == "":
		return nil, nil, errors.New("--image-auth and --image-auth-from-docker need --image")
	}

	if image != "" {
		if err := validateImageRef(image); err != nil {
			return nil, nil, err
		}

		set("image_url", image)
	}

	if fromDocker {
		auth, err := dockerImageAuth(image)
		if err != nil {
			return nil, nil, err
		}

		imageAuth = auth
	}

	if imageAuth != "" {
		set("image_auth", imageAuth)
	}

	initMode, err := initOption(ctx)
	if err != nil {
		return nil, nil, err
	}
	if initMode != "" {
		set("init", initMode)
	}

	extra := map[string]any{}

	if flag.GetBool(ctx, "no-start") {
		extra["start"] = false
	}

	services, err := parseServices(flag.GetStringArray(ctx, "service"))
	if err != nil {
		return nil, nil, err
	}
	if services != nil {
		extra["services"] = services
	}

	access, err := accessOptions(ctx)
	if err != nil {
		return nil, nil, err
	}
	for k, v := range access {
		extra[k] = v
	}

	if len(extra) == 0 {
		extra = nil
	}

	return config, extra, nil
}

// initOption returns the init --init sets, or "" when it is not set.
func initOption(ctx context.Context) (string, error) {
	if !flag.IsSpecified(ctx, "init") {
		return "", nil
	}

	initMode := flag.GetString(ctx, "init")
	if initMode != "auto" && initMode != "systemd" && initMode != "none" {
		return "", fmt.Errorf(`invalid --init %q: must be "auto", "systemd" or "none"`, initMode)
	}

	return initMode, nil
}

// accessOptions returns the request fields the access flags set: the access
// policy and the external group ID, or nil when they set none. A flag the
// command doesn't have reads as unset.
func accessOptions(ctx context.Context) (map[string]any, error) {
	fields := map[string]any{}

	labels := normalizeLabels(flag.GetStringArray(ctx, "required-label"))
	clearLabels := flag.GetBool(ctx, "clear-required-labels")

	switch {
	case clearLabels && len(labels) > 0:
		return nil, errors.New("--required-label and --clear-required-labels cannot be combined: --required-label already replaces the current labels")
	case clearLabels:
		fields["access_policy"] = map[string]any{"required_labels": []string{}}
	case len(labels) > 0:
		fields["access_policy"] = map[string]any{"required_labels": labels}
	}

	if flag.IsSpecified(ctx, "external-group-id") {
		id := strings.TrimSpace(flag.GetString(ctx, "external-group-id"))
		if id == "" {
			return nil, errors.New("invalid --external-group-id: must not be empty")
		}

		fields["external_group_id"] = id
	}

	if len(fields) == 0 {
		return nil, nil
	}

	return fields, nil
}

// normalizeLabels trims labels and drops empty and repeated ones, as the API
// does.
func normalizeLabels(values []string) []string {
	var labels []string

	seen := map[string]bool{}
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			continue
		}

		seen[v] = true
		labels = append(labels, v)
	}

	return labels
}

// parseServices reads --service NAME:PORT[:http|tcp] values into the services
// a create request declares, or nil when there are none.
func parseServices(values []string) (map[string]any, error) {
	if len(values) == 0 {
		return nil, nil
	}

	services := make(map[string]any, len(values))

	for _, v := range values {
		parts := strings.SplitN(v, ":", 3)
		if len(parts) < 2 {
			return nil, fmt.Errorf("invalid --service %q: must be NAME:PORT or NAME:PORT:http|tcp", v)
		}

		name := strings.TrimSpace(parts[0])
		if name == "" {
			return nil, fmt.Errorf("invalid --service %q: the name is empty", v)
		}

		port, err := strconv.Atoi(parts[1])
		if err != nil || port < 1 || port > 65535 {
			return nil, fmt.Errorf("invalid --service %q: the port must be a number from 1 to 65535", v)
		}

		protocol := "http"
		if len(parts) == 3 {
			protocol = strings.TrimSpace(parts[2])
		}

		if protocol != "http" && protocol != "tcp" {
			return nil, fmt.Errorf(`invalid --service %q: the protocol must be "http" or "tcp"`, v)
		}

		if _, dup := services[name]; dup {
			return nil, fmt.Errorf("invalid --service %q: service %s is declared twice", v, name)
		}

		services[name] = map[string]any{"endpoint": map[string]any{"port": port, "protocol": protocol}}
	}

	return services, nil
}

// validateImageRef refuses what the API refuses as implicit_or_latest_tag: a
// reference without a digest or an explicit tag other than "latest".
func validateImageRef(ref string) error {
	if strings.Contains(ref, "@sha256:") {
		return nil
	}

	name, _, _ := strings.Cut(ref, "@")
	last := name[strings.LastIndex(name, "/")+1:]

	if _, tag, ok := strings.Cut(last, ":"); ok && tag != "" && tag != "latest" {
		return nil
	}

	return fmt.Errorf("invalid --image %q: the image needs an explicit tag other than \"latest\", or a digest, such as ubuntu:24.04 or ubuntu@sha256:<digest>", ref)
}

// imageRegistry is the registry host an image reference names, Docker Hub's
// when it names none, read the way the API does.
func imageRegistry(ref string) string {
	name, _, _ := strings.Cut(ref, "@")

	first, _, ok := strings.Cut(name, "/")
	if ok && (strings.ContainsAny(first, ".:") || first == "localhost") {
		host := strings.ToLower(first)
		// Docker Hub goes by several names; docker login stores one key for them all.
		if host == "docker.io" || host == "index.docker.io" || host == "registry-1.docker.io" {
			return "registry-1.docker.io"
		}

		return host
	}

	return "registry-1.docker.io"
}

// dockerHubServer is the key Docker stores Docker Hub's credentials under.
const dockerHubServer = "https://index.docker.io/v1/"

// runCredentialHelper runs docker-credential-<helper> get for server and
// returns its output. Tests replace it.
var runCredentialHelper = func(helper, server string) ([]byte, error) {
	cmd := exec.Command("docker-credential-"+helper, "get") // #nosec G204 -- the helper is named by the user's own Docker config
	cmd.Stdin = strings.NewReader(server)

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String() + string(out)); msg != "" {
			return nil, fmt.Errorf("%w: %s", err, msg)
		}

		return nil, err
	}

	return out, nil
}

// dockerImageAuth returns the registry credentials the Docker config holds
// for the image's registry, as the base64(username:token) the API takes: an
// "auths" entry, or what the registry's credential helper, or the default
// credential store, returns.
func dockerImageAuth(image string) (string, error) {
	registry := imageRegistry(image)

	dir := os.Getenv("DOCKER_CONFIG")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("failed to find the Docker config: %w", err)
		}

		dir = filepath.Join(home, ".docker")
	}

	path := filepath.Join(dir, "config.json")

	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("failed to read the Docker config for --image-auth-from-docker: %w", err)
	}

	var cfg struct {
		Auths map[string]struct {
			Auth          string `json:"auth"`
			Username      string `json:"username"`
			Password      string `json:"password"`
			IdentityToken string `json:"identitytoken"`
		} `json:"auths"`
		CredsStore  string            `json:"credsStore"`
		CredHelpers map[string]string `json:"credHelpers"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return "", fmt.Errorf("failed to read the Docker config %s: %w", path, err)
	}

	// The keys Docker may have stored the registry's credentials under.
	server := registry
	keys := []string{registry, "https://" + registry, "http://" + registry}
	if registry == "registry-1.docker.io" {
		server = dockerHubServer
		keys = []string{dockerHubServer, "index.docker.io", "docker.io", "registry-1.docker.io", "https://index.docker.io", "https://registry-1.docker.io"}
	}

	var helper string
	for _, key := range append([]string{registry}, keys...) {
		if helper = cfg.CredHelpers[strings.TrimPrefix(key, "https://")]; helper != "" {
			break
		}
	}

	if helper == "" {
	search:
		for _, key := range keys {
			entry, ok := cfg.Auths[key]
			if !ok {
				continue
			}

			switch {
			case entry.Auth != "":
				return entry.Auth, nil
			case entry.Username != "" && entry.Password != "":
				return base64.StdEncoding.EncodeToString([]byte(entry.Username + ":" + entry.Password)), nil
			case entry.IdentityToken != "":
				return "", fmt.Errorf("the Docker config holds only an identity token for %s, which can't be passed to the Sprites API; pass --image-auth", registry)
			}

			// An empty entry: the credential store holds it, under this key.
			server = key

			break search
		}

		helper = cfg.CredsStore
	}

	if helper == "" {
		return "", fmt.Errorf("the Docker config %s has no credentials for %s; run 'docker login %s' or pass --image-auth", path, registry, strings.TrimPrefix(server, "https://"))
	}

	out, err := runCredentialHelper(helper, server)
	if err != nil {
		return "", fmt.Errorf("failed to get credentials for %s from docker-credential-%s: %w", registry, helper, err)
	}

	var creds struct {
		Username string `json:"Username"`
		Secret   string `json:"Secret"`
	}
	if err := json.Unmarshal(out, &creds); err != nil {
		return "", fmt.Errorf("failed to read credentials for %s from docker-credential-%s: %w", registry, helper, err)
	}

	switch {
	case creds.Secret == "":
		return "", fmt.Errorf("docker-credential-%s has no credentials for %s; run 'docker login' or pass --image-auth", helper, registry)
	case creds.Username == "<token>":
		return "", fmt.Errorf("docker-credential-%s holds only an identity token for %s, which can't be passed to the Sprites API; pass --image-auth", helper, registry)
	}

	return base64.StdEncoding.EncodeToString([]byte(creds.Username + ":" + creds.Secret)), nil
}
