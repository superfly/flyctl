package sprites

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	sprites "github.com/superfly/sprites-go"
)

// infoJSON is a sprite as 'info --json' prints it: the sprite, and what it
// may call and be called by.
type infoJSON struct {
	spriteJSON
	Discovery     json.RawMessage    `json:"discovery,omitempty"`
	ServiceGrants json.RawMessage    `json:"service_grants,omitempty"`
	Connectors    *[]spriteConnector `json:"connectors,omitempty"`
	SpendLimit    *spendLimit        `json:"spend_limit,omitempty"`
}

// spriteReach is what 'info' adds about a Sprites 2 sprite: its discovery
// view, the service grants naming it, the organization's connectors as the
// sprite sees them, and its spend limit. A part the API would not give is nil.
type spriteReach struct {
	discovery  json.RawMessage
	grants     json.RawMessage
	connectors []spriteConnector
	spendLimit *spendLimit
}

// spriteConnector is one of the organization's connectors and whether its
// access policy lets the sprite use it.
type spriteConnector struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Provider       string `json:"provider"`
	ConnectionType string `json:"connection_type,omitempty"`
	Allowed        bool   `json:"allowed"`
	AccessReason   string `json:"access_reason"`
}

// readReach reads what a sprite may call and be called by. None of it wakes
// the sprite. A part the API does not have, or the token may not read, is
// left out; other failures are returned as warnings.
func readReach(ctx context.Context, s *session, sprite *sprites.Sprite) (*spriteReach, []error) {
	var current struct {
		Backend    string      `json:"backend"`
		SpendLimit *spendLimit `json:"spend_limit"`
	}
	if err := s.getJSON(ctx, spritePath(sprite.Name(), ""), &current); err != nil {
		return nil, []error{err}
	}

	// On Sprites 1 these paths would reach into the sprite, waking it.
	if current.Backend == "sprites_1" {
		return nil, nil
	}

	var (
		reach    = spriteReach{spendLimit: current.SpendLimit}
		warnings []error
	)

	read := func(what, path string, into *json.RawMessage) {
		var reply struct {
			Data json.RawMessage `json:"data"`
		}

		switch err := s.getJSON(ctx, path, &reply); {
		case err == nil:
			*into = reply.Data
		case !absent(err):
			warnings = append(warnings, fmt.Errorf("failed to read %s: %w", what, err))
		}
	}

	read("discovery", spritePath(sprite.Name(), "discovery"), &reach.discovery)
	read("service grants", spritePath(sprite.Name(), "service-grants"), &reach.grants)

	var conns struct {
		Connections []struct {
			ID                  string         `json:"id"`
			Provider            string         `json:"provider"`
			ProviderAccountName string         `json:"provider_account_name"`
			ConnectionType      string         `json:"connection_type"`
			AccessPolicy        map[string]any `json:"access_policy"`
		} `json:"connections"`
	}

	switch err := s.getJSON(ctx, "/v1/oauth/connections", &conns); {
	case err == nil:
		reach.connectors = []spriteConnector{}

		for _, c := range conns.Connections {
			name := c.ProviderAccountName
			if name == "" {
				name = c.Provider
			}

			allowed, reason := connectorAccess(c.AccessPolicy, sprite.Name(), sprite.Labels)
			reach.connectors = append(reach.connectors, spriteConnector{
				ID: c.ID, Name: name, Provider: c.Provider, ConnectionType: c.ConnectionType,
				Allowed: allowed, AccessReason: reason,
			})
		}

		slices.SortFunc(reach.connectors, func(a, b spriteConnector) int {
			return strings.Compare(strings.ToLower(a.Name)+"\x00"+a.ID, strings.ToLower(b.Name)+"\x00"+b.ID)
		})
	case !absent(err):
		warnings = append(warnings, fmt.Errorf("failed to read connectors: %w", err))
	}

	return &reach, warnings
}

// absent reports whether err means the API lacks the endpoint or the token
// may not read it: a part 'info' leaves out without a warning.
func absent(err error) bool {
	var apiErr *sprites.APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusNotFound || apiErr.StatusCode == http.StatusForbidden
	}

	msg := err.Error()

	return strings.Contains(msg, "status 404") || strings.Contains(msg, "status 403")
}

// connectorAccess applies a connector's access policy to a sprite, as the
// connector gateway does, with its reasons: a policy admits all sprites, or
// those with every label in sprite_labels and a name starting with
// name_prefix. A policy with neither admits none.
func connectorAccess(policy map[string]any, name string, labels []string) (bool, string) {
	const denyAll = "no access policy configured — connection denies all sprites by default"

	if allowAll, _ := policy["allow_all"].(bool); allowAll {
		return true, "This sprite is allowed by the connection's access policy."
	}

	var required []string
	if list, ok := policy["sprite_labels"].([]any); ok {
		for _, l := range list {
			if s, ok := l.(string); ok {
				required = append(required, s)
			}
		}
	}

	prefix, _ := policy["name_prefix"].(string)

	if len(required) == 0 && prefix == "" {
		return false, denyAll
	}

	var missing []string
	for _, l := range required {
		if !slices.Contains(labels, l) {
			missing = append(missing, l)
		}
	}

	switch {
	case len(missing) > 0:
		return false, "sprite is missing required labels: " + strings.Join(missing, ", ")
	case !strings.HasPrefix(name, prefix):
		return false, fmt.Sprintf("sprite name must start with '%s'", prefix)
	default:
		return true, "This sprite is allowed by the connection's access policy."
	}
}

// grant is the part of a service grant 'info' prints.
type grant struct {
	ID          string  `json:"id"`
	Scope       string  `json:"scope"`
	ServiceName string  `json:"service_name"`
	Description *string `json:"description"`
	Source      *struct {
		LabelsAll []string `json:"labels_all"`
	} `json:"source"`
	Target *struct {
		LabelsAll []string `json:"labels_all"`
	} `json:"target"`
	SourceRef    *string `json:"source_ref"`
	TargetRef    *string `json:"target_ref"`
	Destinations []struct {
		Name      string `json:"name"`
		ClusterID string `json:"cluster_id"`
		Status    string `json:"status"`
	} `json:"destinations"`
	DestinationsTruncated bool `json:"destinations_truncated"`
}

// side describes the sprites one end of a grant covers.
func (g *grant) side(ref *string, sel *struct {
	LabelsAll []string `json:"labels_all"`
},
) string {
	switch {
	case ref != nil && *ref != "":
		return *ref
	case sel != nil && len(sel.LabelsAll) > 0:
		return "labels " + strings.Join(sel.LabelsAll, ",")
	default:
		return "any sprite"
	}
}

// printReach writes the sections 'info' adds: services, outbound and inbound
// grants, and connectors.
func printReach(w io.Writer, reach *spriteReach) {
	if reach.discovery != nil {
		var d struct {
			Sprite struct {
				Services map[string]struct {
					Port        int    `json:"port"`
					Protocol    string `json:"protocol"`
					InternalURL string `json:"internal_url"`
					Exposure    string `json:"exposure"`
				} `json:"services"`
			} `json:"sprite"`
			ServiceGrants          []grant `json:"service_grants"`
			ServiceGrantsTruncated bool    `json:"service_grants_truncated"`
		}

		if json.Unmarshal(reach.discovery, &d) == nil {
			fmt.Fprintln(w, "\nServices reachable from other sprites:")

			if len(d.Sprite.Services) == 0 {
				fmt.Fprintln(w, "  (none)")
			}

			names := make([]string, 0, len(d.Sprite.Services))
			for n := range d.Sprite.Services {
				names = append(names, n)
			}
			slices.Sort(names)

			for _, n := range names {
				svc := d.Sprite.Services[n]
				fmt.Fprintf(w, "  %-14s %d/%s  %s  (%s)\n", n, svc.Port, svc.Protocol, svc.InternalURL, svc.Exposure)
			}

			fmt.Fprintln(w, "\nMay call (outbound service grants):")

			if len(d.ServiceGrants) == 0 {
				fmt.Fprintln(w, "  (none)")
			}

			for _, g := range d.ServiceGrants {
				dests := make([]string, 0, len(g.Destinations))
				for _, dest := range g.Destinations {
					dests = append(dests, dest.Name)
				}

				to := strings.Join(dests, ", ")
				if to == "" {
					to = "no sprites yet"
				}

				if g.DestinationsTruncated {
					to += ", ..."
				}

				fmt.Fprintf(w, "  %-14s on %s  (%s grant %s)\n", g.ServiceName, to, g.Scope, g.ID)
			}

			if d.ServiceGrantsTruncated {
				fmt.Fprintln(w, "  ... more grants not shown; see --json")
			}
		}
	}

	if reach.grants != nil {
		var grants struct {
			Target []grant `json:"target"`
		}

		if json.Unmarshal(reach.grants, &grants) == nil {
			fmt.Fprintln(w, "\nMay be called by (inbound service grants):")

			if len(grants.Target) == 0 {
				fmt.Fprintln(w, "  (none)")
			}

			for _, g := range grants.Target {
				fmt.Fprintf(w, "  %-14s from %s  (%s grant %s)\n", g.ServiceName, g.side(g.SourceRef, g.Source), g.Scope, g.ID)
			}
		}
	}

	if reach.connectors != nil {
		fmt.Fprintln(w, "\nConnectors:")

		if len(reach.connectors) == 0 {
			fmt.Fprintln(w, "  (none in the organization)")
		}

		for _, c := range reach.connectors {
			access := "allowed"
			if !c.Allowed {
				access = "denied: " + c.AccessReason
			}

			fmt.Fprintf(w, "  %-20s %-14s %s\n", c.Name, c.Provider, access)
		}
	}
}
