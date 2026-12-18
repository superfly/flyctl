package ips

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/tracing"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func confirmAlloc(ctx context.Context, msg string) error {
	// Skip all confirmation if the user provided a `--yes` flag
	if flag.GetBool(ctx, "yes") {
		return nil
	}

	switch confirmed, err := prompt.Confirm(ctx, msg); {
	case err == nil:
		if !confirmed {
			return tracing.MachineFailureSite(ctx, "ip.declined", fmt.Errorf("user aborted"))
		}

		return nil
	case prompt.IsNonInteractive(err):
		return tracing.MachineFailureSite(ctx, "ip.non_interactive", prompt.NonInteractiveError("--yes flag must be specified when not running interactively"))
	default:
		return tracing.MachineFailureSite(ctx, "ip.confirm", err)
	}
}

func newAllocatev4() *cobra.Command {
	const (
		long = `Allocate a public IPv4 address to the app. By default this is a
dedicated IPv4, which is a paid feature: fly asks you to confirm, and
without a terminal you need ` + "`--yes`" + `. Pass ` + "`--shared`" + ` to allocate a free
shared IPv4 instead, with no prompt. See the result with
` + "`fly ips list`" + `.`
		short = `Allocate an IPv4 address`
	)

	cmd := command.New("allocate-v4", short, long, runAllocateIPAddressV4,
		command.RequireSession,
		command.RequireAppName,
	)

	flag.Add(cmd,
		flag.Bool{
			Name:        "shared",
			Description: "Allocates a shared IPv4",
			Default:     false,
		},
		flag.Yes(),
		flag.App(),
		flag.AppConfig(),
		flag.Region(),
	)

	return cmd
}

func newAllocatev6() *cobra.Command {
	const (
		long = `Allocate a dedicated public IPv6 address to the app, without a prompt.

With ` + "`--private`" + `, allocate a private Flycast IPv6 address instead, for
traffic from inside Fly's private network; ` + "`--org`" + ` (or ` + "`FLY_ORG`" + `) and
` + "`--network`" + ` apply only to these. See the result with ` + "`fly ips list`" + `.`
		short = `Allocate an IPv6 address`
	)

	cmd := command.New("allocate-v6", short, long, runAllocateIPAddressV6,
		command.RequireSession,
		command.RequireAppName,
	)

	flag.Add(cmd,
		flag.App(),
		flag.AppConfig(),
		flag.Region(),
		flag.Bool{
			Name:        "private",
			Description: "Allocate a private IPv6 address",
		},
		flag.Org(),
		flag.String{
			Name:        "network",
			Description: "Target network name for a Flycast private IPv6 address",
		},
	)

	return cmd
}

func newAllocateEgress() *cobra.Command {
	const (
		long = `Allocate a pair of static egress addresses (one IPv4, one IPv6) for the
app in the region given by ` + "`--region`" + `, which is required. Machines in that
region use them for outgoing connections; they can't be used to reach the
app. Newly allocated egress IPs can take 5 to 10 minutes to apply to
existing Machines.

fly asks you to confirm, and asks again if the app has no Machines in that
region. Pass ` + "`--yes`" + ` to skip the prompts; it's required without a terminal.
Release them with ` + "`fly ips release-egress`" + `.`
		short = `Allocate app-scoped egress IPs`
	)

	cmd := command.New("allocate-egress", short, long, runAllocateEgressIPAddresses,
		command.RequireSession,
		command.RequireAppName)

	flag.Add(cmd,
		flag.App(),
		flag.AppConfig(),
		flag.Region(),
		flag.Yes(),
	)

	return cmd
}

func runAllocateIPAddressV4(ctx context.Context) error {
	addrType := flaps.IPAssignmentTypeV4
	if flag.GetBool(ctx, "shared") {
		addrType = flaps.IPAssignmentTypeSharedV4
	} else if !flag.GetBool(ctx, "yes") {
		msg := `Looks like you're accessing a paid feature. Dedicated IPv4 addresses now cost $2/mo.
Are you ok with this? Alternatively, you could allocate a shared IPv4 address with the --shared flag.`

		if err := confirmAlloc(ctx, msg); err != nil {
			return err
		}
	}

	return runAllocateIPAddress(ctx, addrType, "", "")
}

func runAllocateIPAddressV6(ctx context.Context) (err error) {
	if flag.GetBool(ctx, "private") {
		network := flapsutil.NormalizeNetworkName(flag.GetString(ctx, "network"))

		return runAllocateIPAddress(ctx, flaps.IPAssignmentTypePrivateV6, flag.GetOrg(ctx), network)
	}

	return runAllocateIPAddress(ctx, flaps.IPAssignmentTypeV6, "", "")
}

func runAllocateIPAddress(ctx context.Context, addrType flaps.IPAssignmentType, orgSlug string, network string) (err error) {
	flapsClient := flapsutil.ClientFromContext(ctx)
	appName := appconfig.NameFromContext(ctx)

	res, err := tracing.WorkflowStep(ctx, "allocate_ip", func(ctx context.Context) (*flaps.AssignIPResponse, error) {
		region := regionForIPType(ctx, addrType)
		response, err := flapsClient.AssignIP(ctx, appName, flaps.AssignIPRequest{
			Type:         addrType,
			Region:       region,
			Organization: orgSlug,
			Network:      network,
		})
		if err != nil {
			recordAllocationFailure(ctx, addrType, region != "", err)
		}

		return response, err
	})
	if err != nil {
		return err
	}

	renderAssignedIP(ctx, appName, res)

	return nil
}

// regionForIPType returns the --region flag for IP types that support regional allocation.
// Shared v4 and private v6 addresses are not regional and the API rejects a region for them.
func regionForIPType(ctx context.Context, addrType flaps.IPAssignmentType) string {
	switch addrType {
	case flaps.IPAssignmentTypeV4, flaps.IPAssignmentTypeV6:
		return flag.GetRegion(ctx)
	default:
		return ""
	}
}

func runAllocateEgressIPAddresses(ctx context.Context) (err error) {
	flapsClient := flapsutil.ClientFromContext(ctx)
	appName := appconfig.NameFromContext(ctx)
	region := flag.GetRegion(ctx)
	if region == "" {
		return fmt.Errorf("a region must be provided when allocating an app-scoped egress IP address")
	}

	if !flag.GetBool(ctx, "yes") {
		msg := `You are allocating an egress IP address. This type of IPs are used when your machine accesses an external resource, and cannot be used to access your app.
If you don't know what this is, you probably want to allocate an Anycast ingress IP using allocate-v4 or allocate-v6 instead.
Please confirm that this is what you need.`

		if err := confirmAlloc(ctx, msg); err != nil {
			return err
		}

		machines, err := flapsClient.List(ctx, appName, "")

		if err == nil && !slices.ContainsFunc(machines, func(m *fly.Machine) bool {
			return m.Region == region
		}) {
			msg = fmt.Sprintf(`You are allocating an egress IP in region %s but your app has no machines there (yet).
Only machines in the same region can make use of egress IPs in that region.
If this is intentional, type Y to continue.`, region)

			if err := confirmAlloc(ctx, msg); err != nil {
				return err
			}
		}
	}

	res, err := flapsClient.AssignIP(ctx, appName, flaps.AssignIPRequest{
		Type:   flaps.IPAssignmentTypeEgressPair,
		Region: region,
	})
	if err != nil {
		return err
	}
	if res.IPPair == nil {
		return fmt.Errorf("expected an egress IP pair for region %s but the API returned none", region)
	}

	fmt.Printf("Allocated egress IPs for region %s:\n", region)
	fmt.Printf("%s\n", res.IPPair.V4)
	fmt.Printf("%s\n", res.IPPair.V6)
	fmt.Println("Newly-allocated egress IPs may need 5 - 10 minutes to take effect on existing machines.")

	SanityCheckAppScopedEgressIps(ctx, nil, nil, nil, "")

	return nil
}

// A 422 alone does not identify the type of address or whether allocation
// was constrained to a region. Never export a network, address or region.
func recordAllocationFailure(ctx context.Context, t flaps.IPAssignmentType, regional bool, err error) {
	span := trace.SpanFromContext(ctx)
	if !span.IsRecording() {
		return
	}
	kind := "unknown"
	switch t {
	case flaps.IPAssignmentTypeV4:
		kind = "dedicated_v4"
	case flaps.IPAssignmentTypeSharedV4:
		kind = "shared_v4"
	case flaps.IPAssignmentTypeV6:
		kind = "public_v6"
	case flaps.IPAssignmentTypePrivateV6:
		kind = "private_v6"
	}
	span.SetAttributes(attribute.String("ip.allocation.type", kind), attribute.Bool("ip.allocation.regional", regional),
		attribute.String("ip.allocation.refusal", allocationRefusal(err)))
}

var unavailableIPv4 = regexp.MustCompile(`^Unable to assign IPv4 in [a-z0-9-]{1,32} region, please contact billing@fly\.io$`)
var billingLink = regexp.MustCompile(`^https://fly\.io/dashboard/[a-zA-Z0-9_-]+/billing$`)

// The IP endpoint returns a JSON error string with the same 422 status for
// quota, billing and address availability. Match only known response shapes.
// Never attach the response text, billing link or organization slug.
func allocationRefusal(err error) string {
	// AssignIP returns a Flaps error, possibly wrapped with operation context.
	for depth := 0; depth < 8 && err != nil; depth++ {
		api, ok := err.(*flaps.FlapsError)
		if !ok {
			err = errors.Unwrap(err)
			continue
		}
		if api == nil || api.ResponseStatusCode != 422 || len(api.ResponseBody) > 4096 {
			return "unknown"
		}
		var response struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(api.ResponseBody, &response) != nil {
			return "unknown"
		}
		switch response.Error {
		case "Org has reached its IP address limit within the last hour":
			return "hourly_limit"
		case "reached the maximum (65536) number of ipv6 for your app!":
			return "ipv6_limit"
		}
		if unavailableIPv4.MatchString(response.Error) {
			return "ipv4_unavailable"
		}
		message, link, ok := strings.Cut(response.Error, " https://")
		if !ok || !billingLink.MatchString("https://"+link) {
			return "unknown"
		}
		switch message {
		case "Your organization has no payment method. Add a payment method to continue:",
			"Your organization is suspended because it has no payment method. Add a payment method to restore service:",
			"Your organization is suspended for non-payment. Pay the overdue invoices to restore service:",
			"Your account has overdue invoices. Please update your payment information:",
			"We need your payment information to continue! Add a credit card or buy credit:",
			"Dedicated IPv4 addresses need a card on file. Add one in the dashboard:":
			return "billing"
		}

		return "unknown"
	}

	return "unknown"
}
