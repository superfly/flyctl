package sprites

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

func newGrants() *cobra.Command {
	const (
		short = "Manage service grants: which sprites may use which services"

		long = `List, create, change and delete service grants. Sprites get no access to
one another by default. A grant lets matching source sprites use one named
service on matching target sprites, at http://SERVICE--SPRITE.sprite.internal/
for HTTP services and SERVICE--SPRITE.sprite.internal:PORT for TCP ones.

Name exact sprites with --source SPRITE and --target SPRITE/SERVICE, or match
changing pools of sprites by label with --source-label and --target-label; a
sprite matches when it has every label given. A grant from the reserved
source label sprite_public_internet makes the service public on every
matching sprite.

A grant is identified by its service and its ID. Grants whose IDs start with
url-public- are managed: they are a sprite's public URL switches, listed here
but changed only with 'fly sprites config update --url-auth'.
`
	)

	cmd := command.New("grants", short, long, nil)
	cmd.Aliases = []string{"grant", "service-grants"}

	cmd.AddCommand(
		newGrantsList(),
		newGrantsGet(),
		newGrantsPut("create"),
		newGrantsPut("update"),
		newGrantsDelete(),
	)

	return cmd
}

const (
	// managedGrantPrefix starts the IDs of the grants that hold a sprite's
	// public URL switches, which only its URL settings change.
	managedGrantPrefix = "url-public-"

	// defaultCluster is the cluster sprites are in when none is named. Clusters
	// are not exposed yet, so --source and --target name sprites in it.
	defaultCluster = "default"

	publicInternetLabel = "sprite_public_internet"
)

// grantInfo holds the fields of a grant the commands print as text. --json
// prints the API's object as it came.
type grantInfo struct {
	ID          string  `json:"id"`
	ServiceName string  `json:"service_name"`
	Description *string `json:"description"`
	Source      struct {
		LabelsAll []string `json:"labels_all"`
	} `json:"source"`
	Target struct {
		LabelsAll []string `json:"labels_all"`
	} `json:"target"`
	SourceRef string `json:"source_ref"`
	TargetRef string `json:"target_ref"`
}

func (g *grantInfo) managed() bool {
	return strings.HasPrefix(g.ID, managedGrantPrefix)
}

// shortRef drops the default cluster from a ref the API derived, such as
// "default/web" or "default/web/http", since clusters are not exposed yet.
func shortRef(ref string) string {
	return strings.TrimPrefix(ref, defaultCluster+"/")
}

// selectorText describes the sprites a selector matches. A selector of a
// sprite's two system labels, its cluster and its name, names that sprite:
// the API reports it as a ref on some replies only, so it is recognized here
// too.
func selectorText(ref string, labels []string) string {
	if ref == "" {
		ref = spriteRef(labels)
	}

	switch {
	case ref != "":
		return shortRef(ref)
	case len(labels) == 1 && labels[0] == publicInternetLabel:
		return "public internet"
	case len(labels) == 0:
		return "any"
	default:
		return "labels " + strings.Join(labels, ",")
	}
}

// spriteRef returns CLUSTER/SPRITE when labels are exactly a sprite's
// cluster and name labels, or "".
func spriteRef(labels []string) string {
	if len(labels) != 2 {
		return ""
	}

	var cluster, name string
	for _, l := range labels {
		if v, ok := strings.CutPrefix(l, "sprite.cluster:"); ok {
			cluster = v
		} else if v, ok := strings.CutPrefix(l, "sprite.sprite:"); ok {
			name = v
		}
	}

	if cluster == "" || name == "" {
		return ""
	}

	return cluster + "/" + name
}

func (g *grantInfo) source() string {
	return selectorText(g.SourceRef, g.Source.LabelsAll)
}

func (g *grantInfo) target() string {
	if g.TargetRef != "" {
		// The ref names the service too, as SPRITE/SERVICE.
		return shortRef(g.TargetRef)
	}

	if ref := spriteRef(g.Target.LabelsAll); ref != "" {
		return shortRef(ref) + "/" + g.ServiceName
	}

	return selectorText("", g.Target.LabelsAll)
}

func (g *grantInfo) description() string {
	if g.Description == nil {
		return ""
	}

	return *g.Description
}

// grantPath is the API path of an organization's grant.
func grantPath(service, id string) string {
	return "/v1/service-grants/" + url.PathEscape(service) + "/" + url.PathEscape(id)
}

func newGrantsList() *cobra.Command {
	const (
		short = "List the organization's service grants"

		long = `List the organization's service grants: the service each covers, the
sprites it lets in and the sprites it opens. Filter by service, by labels the
selectors require, or by text in the ID or description.
`
	)

	cmd := newOrgCommand("list [flags]", short, long, runGrantsList)
	cmd.Args = cobra.NoArgs
	cmd.Aliases = []string{"ls"}
	cmd.Example = `  fly sprites grants list
  fly sprites grants list --service api --source-label worker --json`

	flag.Add(cmd,
		flag.JSONOutput(),
		flag.String{Name: "service", Description: "Only grants for this service"},
		flag.StringArray{Name: "source-label", Description: "Only grants whose source requires this label (can be repeated)"},
		flag.StringArray{Name: "target-label", Description: "Only grants whose target requires this label (can be repeated)"},
		flag.String{Name: "query", Description: "Only grants whose ID or description contains this text", Aliases: []string{"q"}},
	)

	return cmd
}

// listGrants returns every grant matching query, reading each page.
func (s *session) listGrants(ctx context.Context, query url.Values) ([]json.RawMessage, error) {
	grants := []json.RawMessage{}

	for {
		var page struct {
			Data       []json.RawMessage `json:"data"`
			Pagination struct {
				NextPageToken string `json:"next_page_token"`
			} `json:"pagination"`
		}

		path := "/v1/service-grants"
		if len(query) > 0 {
			path += "?" + query.Encode()
		}

		if err := s.getJSON(ctx, path, &page); err != nil {
			return nil, err
		}

		grants = append(grants, page.Data...)

		if page.Pagination.NextPageToken == "" {
			return grants, nil
		}

		query.Set("page_token", page.Pagination.NextPageToken)
	}
}

func runGrantsList(ctx context.Context, s *session) error {
	if err := s.requireSprites2Org(ctx, "grants"); err != nil {
		return err
	}

	ios := iostreams.FromContext(ctx)

	query := url.Values{}
	if v := flag.GetString(ctx, "service"); v != "" {
		query.Set("service_name", v)
	}
	if v := flag.GetStringArray(ctx, "source-label"); len(v) > 0 {
		query.Set("source_labels", strings.Join(v, ","))
	}
	if v := flag.GetStringArray(ctx, "target-label"); len(v) > 0 {
		query.Set("target_labels", strings.Join(v, ","))
	}
	if v := flag.GetString(ctx, "query"); v != "" {
		query.Set("q", v)
	}

	grants, err := s.listGrants(ctx, query)
	if err != nil {
		return fmt.Errorf("failed to list service grants: %w", err)
	}

	if jsonOutput(ctx) {
		return writeJSON(ios.Out, struct {
			Grants []json.RawMessage `json:"grants"`
		}{grants})
	}

	if len(grants) == 0 {
		fmt.Fprintf(ios.Out, "No service grants found in organization %s\n", s.orgDisplay())

		return nil
	}

	rows := make([][]string, 0, len(grants))
	for _, raw := range grants {
		var g grantInfo
		if err := json.Unmarshal(raw, &g); err != nil {
			return fmt.Errorf("failed to read a service grant: %w", err)
		}

		managed := ""
		if g.managed() {
			managed = "yes"
		}

		rows = append(rows, []string{g.ID, g.ServiceName, g.source(), g.target(), g.description(), managed})
	}

	return render.Table(ios.Out, "", rows, "ID", "Service", "Source", "Target", "Description", "Managed")
}

// grantService returns the service of the grant id: the one --service names,
// or else the one service that has a grant with that ID.
func grantService(ctx context.Context, s *session, id string) (string, error) {
	if service := flag.GetString(ctx, "service"); service != "" {
		return service, nil
	}

	grants, err := s.listGrants(ctx, url.Values{"q": {id}})
	if err != nil {
		return "", fmt.Errorf("failed to look up service grant %s: %w", id, err)
	}

	var services []string
	for _, raw := range grants {
		var g grantInfo
		if json.Unmarshal(raw, &g) == nil && g.ID == id {
			services = append(services, g.ServiceName)
		}
	}

	switch len(services) {
	case 0:
		return "", fmt.Errorf("no service grant %s found in organization %s", id, s.orgDisplay())
	case 1:
		return services[0], nil
	default:
		slices.Sort(services)

		return "", fmt.Errorf("services %s each have a grant %s: pass --service to pick one", strings.Join(services, ", "), id)
	}
}

func serviceFlag(description string) flag.String {
	return flag.String{Name: "service", Description: description}
}

const grantServiceLookup = "The grant's service; needed only when grants for several services share the ID"

func newGrantsGet() *cobra.Command {
	const (
		short = "Show a service grant"

		long = `Show one service grant. A grant is identified by its service and ID; --service
is needed only when grants for several services share the ID.
`
	)

	cmd := newOrgCommand("get [flags] <id>", short, long, runGrantsGet)
	cmd.Args = cobra.ExactArgs(1)
	cmd.Aliases = []string{"show"}
	cmd.Example = `  fly sprites grants get workers-to-api
  fly sprites grants get workers-to-api --service api --json`

	flag.Add(cmd, flag.JSONOutput(), serviceFlag(grantServiceLookup))

	return cmd
}

func runGrantsGet(ctx context.Context, s *session) error {
	if err := s.requireSprites2Org(ctx, "grants"); err != nil {
		return err
	}

	id := flag.FirstArg(ctx)

	service, err := grantService(ctx, s, id)
	if err != nil {
		return err
	}

	var reply struct {
		Data json.RawMessage `json:"data"`
	}
	if err := s.getJSON(ctx, grantPath(service, id), &reply); err != nil {
		return fmt.Errorf("failed to get service grant %s: %w", id, err)
	}

	return printGrant(ctx, reply.Data, "")
}

// printGrant prints a grant the API returned: as JSON with --json, otherwise
// its details after an optional line saying what was done.
func printGrant(ctx context.Context, raw json.RawMessage, done string) error {
	ios := iostreams.FromContext(ctx)
	colorize := ios.ColorScheme()

	if jsonOutput(ctx) {
		return writeJSON(ios.Out, raw)
	}

	var g grantInfo
	if err := json.Unmarshal(raw, &g); err != nil {
		return fmt.Errorf("failed to read the service grant: %w", err)
	}

	if done != "" {
		fmt.Fprintf(ios.Out, "%s %s service grant %s for service %s\n", colorize.SuccessIcon(), done, colorize.Bold(g.ID), colorize.Bold(g.ServiceName))
	}

	if done == "Deleted" {
		return nil
	}

	field := func(label, value string) {
		if value != "" {
			fmt.Fprintf(ios.Out, "%-14s %s\n", label+":", value)
		}
	}

	field("ID", g.ID)
	field("Service", g.ServiceName)
	field("Description", g.description())
	field("Source", g.source())
	field("Target", g.target())
	if g.managed() {
		field("Managed", "yes, by the sprite's URL settings ('fly sprites config update --url-auth')")
	}

	return nil
}

// newGrantsPut builds 'create' or 'update'.
func newGrantsPut(action string) *cobra.Command {
	var short, long, example string

	switch action {
	case "create":
		short = "Create a service grant"
		long = `Create a service grant with the given ID, letting the source sprites use a
service on the target sprites. Name the service with --service, or with
--target SPRITE/SERVICE, which also names the one target sprite. Name one
source sprite with --source, or match sprites by label with --source-label;
likewise --target-label for targets. -f reads the grant as JSON, as the
Sprites API takes it: service_name, description, and source and target as
{"labels_all": [...]}.
`
		example = `  fly sprites grants create web-to-db --source web --target db/postgres
  fly sprites grants create workers-to-api --service api --source-label worker --target-label backend \
    --description 'Workers may call the backend API service'
  fly sprites grants create public-dashboards --service dashboard \
    --source-label sprite_public_internet --target-label public-dashboard`
	default:
		short = "Change a service grant"
		long = `Change a service grant's description, source or target. A new source or
target replaces the old one; settings left out keep their values. A grant's
service cannot change: delete it and create another. --service is needed only
when grants for several services share the ID. -f reads the changes as JSON,
as the Sprites API takes them.
`
		example = `  fly sprites grants update workers-to-api --description 'Workers call the API'
  fly sprites grants update web-to-db --source api`
	}

	cmd := newOrgCommand(action+" [flags] <id>", short, long, func(ctx context.Context, s *session) error {
		return runGrantsPut(ctx, s, action)
	})
	cmd.Args = cobra.ExactArgs(1)
	cmd.Example = example

	serviceDescription := "The service the grant covers"
	if action == "update" {
		serviceDescription = grantServiceLookup
	}

	flag.Add(cmd,
		flag.YesNoop(),
		flag.JSONOutput(),
		serviceFlag(serviceDescription),
		flag.String{Name: "target", Description: "The one target sprite and its service, as SPRITE/SERVICE"},
		flag.String{Name: "source", Description: "The one sprite allowed to use the service"},
		flag.StringArray{Name: "source-label", Description: "Allow sprites with this label; repeat to require several"},
		flag.StringArray{Name: "target-label", Description: "Open the service on sprites with this label; repeat to require several"},
		flag.String{Name: "description", Description: "What the grant is for"},
		flag.String{Name: "file", Shorthand: "f", Description: "JSON file with the grant, or - for standard input, instead of the flags above"},
	)

	return cmd
}

// grantAttrFlags are the flags that build a grant, which -f replaces.
var grantAttrFlags = []string{"target", "source", "source-label", "target-label", "description"}

// spriteSelector selects the one sprite named name. Grants are org-scoped,
// so it names the sprite by the system labels the API gives every sprite:
// its cluster and its name. The API reports such a grant's source_ref or
// target_ref, and deletes it with the sprite.
func spriteSelector(name string) map[string]any {
	return map[string]any{"labels_all": []string{"sprite.cluster:" + defaultCluster, "sprite.sprite:" + name}}
}

// grantBody builds the body of a create or update from the flags or the -f
// file, as the SSH 'service-grant create|update --scope org' command does.
// It returns the service the grant covers when the flags name one.
func grantBody(ctx context.Context, id string) (body map[string]any, service string, err error) {
	fs := flag.FromContext(ctx)
	service = flag.GetString(ctx, "service")

	if path := flag.GetString(ctx, "file"); path != "" {
		for _, name := range grantAttrFlags {
			if fs.Changed(name) {
				return nil, "", fmt.Errorf("--file replaces --%s: pass one or the other", name)
			}
		}

		data, err := readPolicyFile(iostreams.FromContext(ctx), path)
		if err != nil {
			return nil, "", err
		}

		if err := json.Unmarshal(data, &body); err != nil || body == nil {
			return nil, "", fmt.Errorf(`%s must hold a JSON object, such as {"service_name": "api", "source": {"labels_all": ["worker"]}}`, path)
		}

		if v, ok := body["service_name"].(string); ok && v != "" {
			if service != "" && service != v {
				return nil, "", fmt.Errorf("--service %s and %s's service_name %s differ", service, path, v)
			}

			service = v
		} else if service != "" {
			body["service_name"] = service
		}

		body["id"], body["scope"] = id, "org"

		return body, service, nil
	}

	var (
		source       = flag.GetString(ctx, "source")
		target       = flag.GetString(ctx, "target")
		sourceLabels = flag.GetStringArray(ctx, "source-label")
		targetLabels = flag.GetStringArray(ctx, "target-label")
	)

	body = map[string]any{"id": id, "scope": "org"}

	if source != "" {
		if len(sourceLabels) > 0 {
			return nil, "", errors.New("pass --source or --source-label, not both")
		}

		if strings.Contains(source, "/") {
			return nil, "", fmt.Errorf("invalid --source %q: name one sprite", source)
		}

		body["source"] = spriteSelector(source)
	} else if len(sourceLabels) > 0 {
		body["source"] = map[string]any{"labels_all": sourceLabels}
	}

	if target != "" {
		if len(targetLabels) > 0 {
			return nil, "", errors.New("pass --target or --target-label, not both")
		}

		sprite, targetService, ok := strings.Cut(target, "/")
		if !ok || sprite == "" || targetService == "" || strings.Contains(targetService, "/") {
			return nil, "", fmt.Errorf("invalid --target %q: name a sprite and its service, as SPRITE/SERVICE", target)
		}

		if service != "" && service != targetService {
			return nil, "", fmt.Errorf("--service %s and --target %s name different services", service, target)
		}

		service = targetService
		body["target"] = spriteSelector(sprite)
	} else if len(targetLabels) > 0 {
		body["target"] = map[string]any{"labels_all": targetLabels}
	}

	if fs.Changed("description") {
		body["description"] = flag.GetString(ctx, "description")
	}

	if service != "" {
		body["service_name"] = service
	}

	return body, service, nil
}

func runGrantsPut(ctx context.Context, s *session, action string) error {
	if err := s.requireSprites2Org(ctx, "grants"); err != nil {
		return err
	}

	id := flag.FirstArg(ctx)

	body, service, err := grantBody(ctx, id)
	if err != nil {
		return err
	}

	var (
		method = http.MethodPost
		path   = "/v1/service-grants"
		done   = "Created"
	)

	if action == "create" {
		if service == "" {
			return errors.New("name the grant's service with --service or --target SPRITE/SERVICE")
		}
	} else {
		if err := refuseManagedGrant(id, action); err != nil {
			return err
		}

		delete(body, "id")
		if len(body) == 1 || (len(body) == 2 && body["service_name"] != nil) {
			return errors.New("nothing to change: pass --description, --source, --source-label, --target, --target-label or --file")
		}

		if service == "" {
			if service, err = grantService(ctx, s, id); err != nil {
				return err
			}
		}

		method, path, done = http.MethodPatch, grantPath(service, id), "Updated"
	}

	grant, err := s.grantStream(ctx, method, path, body, "service_grant")
	if err != nil {
		return fmt.Errorf("failed to %s service grant %s: %w", action, id, err)
	}

	return printGrant(ctx, grant, done)
}

// refuseManagedGrant fails for a grant only a sprite's URL settings change.
// The API refuses too; this says what to do instead.
func refuseManagedGrant(id, action string) error {
	if !strings.HasPrefix(id, managedGrantPrefix) {
		return nil
	}

	return fmt.Errorf("cannot %s service grant %s: it is managed by a sprite's public URL settings; change those with 'fly sprites config update --url-auth'", action, id)
}

// grantStream sends a grant change and returns the grant the API's NDJSON
// reply reports in an event of type want.
func (s *session) grantStream(ctx context.Context, method, path string, body any, want string) (json.RawMessage, error) {
	resp, err := s.apiStream(ctx, method, path, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck

	var grant json.RawMessage

	err = readEvents(resp.Body, func(ev *apiEvent) error {
		switch ev.Type {
		case "error":
			return ev.err()
		case want:
			var fields map[string]json.RawMessage
			if err := ev.decode(&fields); err != nil {
				return err
			}

			delete(fields, "type")

			data, err := json.Marshal(fields)
			if err != nil {
				return err
			}

			grant = data
		}

		return nil
	})

	switch {
	case err != nil:
		return nil, err
	case grant == nil:
		return nil, errors.New("the Sprites API ended the stream without a result")
	}

	return grant, nil
}

func newGrantsDelete() *cobra.Command {
	const (
		short = "Delete a service grant"

		long = `Delete a service grant. Sprites it let in lose access to the service at
once. It asks for confirmation unless --yes is set; --service is needed only
when grants for several services share the ID.
`
	)

	cmd := newOrgCommand("delete [flags] <id>", short, long, runGrantsDelete)
	cmd.Args = cobra.ExactArgs(1)
	cmd.Aliases = []string{"rm", "remove"}
	cmd.Example = `  fly sprites grants delete workers-to-api
  fly sprites grants delete workers-to-api --service api --yes`

	flag.Add(cmd, flag.Yes(), flag.JSONOutput(), serviceFlag(grantServiceLookup))

	return cmd
}

func runGrantsDelete(ctx context.Context, s *session) error {
	if err := s.requireSprites2Org(ctx, "grants"); err != nil {
		return err
	}

	id := flag.FirstArg(ctx)

	if err := refuseManagedGrant(id, "delete"); err != nil {
		return err
	}

	service, err := grantService(ctx, s, id)
	if err != nil {
		return err
	}

	if !flag.GetYes(ctx) {
		msg := fmt.Sprintf("Delete service grant %s for service %s? The sprites it lets in lose access at once.", id, service)

		switch confirmed, err := confirm(ctx, msg, "deleting a service grant"); {
		case err != nil:
			return err
		case !confirmed:
			printCancelled(ctx)
			return nil
		}
	}

	grant, err := s.grantStream(ctx, http.MethodDelete, grantPath(service, id), nil, "service_grant_deleted")
	if err != nil {
		return fmt.Errorf("failed to delete service grant %s: %w", id, err)
	}

	return printGrant(ctx, grant, "Deleted")
}
