package services

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

func newList() *cobra.Command {
	const (
		long = `List the services configured on the app's active Machines. Each row shows
the protocol, external and internal ports, handlers, whether HTTPS is
forced, and the process groups, regions and number of Machines that have the
service. The app comes from --app, FLY_APP or fly.toml. With --json, it prints
the same fields as a JSON array.`
		short = "List services"
	)

	cmd := command.New("list", short, long, runList, command.RequireSession, command.RequireAppName)
	cmd.Aliases = []string{"ls"}
	flag.Add(cmd,
		flag.App(),
		flag.AppConfig(),
		flag.JSONOutput(),
	)

	return cmd
}

// listedService is one row of fly services list: a port that one or more
// Machines expose.
type listedService struct {
	Protocol      string   `json:"protocol"`
	Port          string   `json:"port"`
	InternalPort  int      `json:"internal_port"`
	Handlers      []string `json:"handlers"`
	ForceHTTPS    bool     `json:"force_https"`
	ProcessGroups []string `json:"process_groups"`
	Regions       []string `json:"regions"`
	Machines      int      `json:"machines"`
}

func runList(ctx context.Context) error {
	io := iostreams.FromContext(ctx)
	appName := appconfig.NameFromContext(ctx)
	jsonOutput := config.FromContext(ctx).JSONOutput

	machines, err := machine.ListActive(ctx, appName)
	if err != nil {
		return err
	}

	services := listServices(machines)

	if jsonOutput {
		return render.JSON(io.Out, services)
	}

	if len(machines) == 0 {
		fmt.Fprintln(io.ErrOut, "No machines found")

		return nil
	}

	rows := make([][]string, 0, len(services))
	for _, s := range services {
		handlers := make([]string, 0, len(s.Handlers))
		for _, h := range s.Handlers {
			handlers = append(handlers, strings.ToUpper(h))
		}

		rows = append(rows, []string{
			strings.ToUpper(s.Protocol),
			fmt.Sprintf("%s => %d", s.Port, s.InternalPort),
			fmt.Sprintf("[%s]", strings.Join(handlers, ",")),
			cases.Title(language.English, cases.Compact).String(fmt.Sprint(s.ForceHTTPS)),
			strings.Join(s.ProcessGroups, ","),
			strings.Join(s.Regions, ","),
			fmt.Sprint(s.Machines),
		})
	}

	_ = render.Table(io.Out, "Services", rows, "Protocol", "Ports", "Handlers", "Force HTTPS", "Process Group", "Regions", "Machines")

	return nil
}

// listServices groups the ports the Machines expose into one entry per
// distinct protocol, port, handlers and force_https, sorted so the output is
// stable from run to run.
func listServices(machines []*fly.Machine) []listedService {
	type serviceKey struct {
		protocol, port, handlers string
		internalPort             int
		forceHTTPS               bool
	}

	byKey := map[serviceKey]*listedService{}
	var keys []serviceKey

	for _, m := range machines {
		if m.Config == nil {
			continue
		}

		for _, service := range m.Config.Services {
			for _, port := range service.Ports {
				handlers := append([]string{}, port.Handlers...)
				key := serviceKey{
					protocol:     service.Protocol,
					port:         formatPort(port),
					handlers:     strings.Join(handlers, ","),
					internalPort: service.InternalPort,
					forceHTTPS:   port.ForceHTTPS,
				}

				s, ok := byKey[key]
				if !ok {
					s = &listedService{
						Protocol:      key.protocol,
						Port:          key.port,
						InternalPort:  key.internalPort,
						Handlers:      handlers,
						ForceHTTPS:    key.forceHTTPS,
						ProcessGroups: []string{},
						Regions:       []string{},
					}
					byKey[key] = s
					keys = append(keys, key)
				}

				s.Machines++
				if !slices.Contains(s.Regions, m.Region) {
					s.Regions = append(s.Regions, m.Region)
				}
				if group := m.ProcessGroup(); group != "" && !slices.Contains(s.ProcessGroups, group) {
					s.ProcessGroups = append(s.ProcessGroups, group)
				}
			}
		}
	}

	services := make([]listedService, 0, len(keys))
	for _, k := range keys {
		services = append(services, *byKey[k])
	}

	slices.SortStableFunc(services, func(a, b listedService) int {
		return cmp.Or(
			cmp.Compare(a.InternalPort, b.InternalPort),
			cmp.Compare(a.Port, b.Port),
			cmp.Compare(a.Protocol, b.Protocol),
			cmp.Compare(strings.Join(a.Handlers, ","), strings.Join(b.Handlers, ",")),
		)
	})

	return services
}

// formatPort returns a service's public port, or its range when it's set with
// start_port and end_port.
func formatPort(port fly.MachinePort) string {
	switch {
	case port.Port != nil:
		return strconv.Itoa(*port.Port)
	case port.StartPort != nil && port.EndPort != nil:
		return fmt.Sprintf("%d-%d", *port.StartPort, *port.EndPort)
	case port.StartPort != nil:
		return fmt.Sprintf("%d-", *port.StartPort)
	case port.EndPort != nil:
		return fmt.Sprintf("-%d", *port.EndPort)
	default:
		return "-"
	}
}
