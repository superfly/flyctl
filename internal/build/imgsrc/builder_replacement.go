package imgsrc

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/azazeal/pause"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
)

// BuilderSession belongs to one deployment, including a transport or
// missing-app retry. Each resolver still creates its own Docker clients.
type BuilderSession struct {
	replacement *BuilderReplacement
	// WireGuard selects a builder without checking HTTPS compatibility.
	// Only the original builder is eligible for an automatic upgrade.
	firstBuilder      atomic.Pointer[dockerBuilderID]
	compatibleBuilder atomic.Pointer[dockerBuilderID]
}

func NewBuilderSession(app *flaps.App, recreate bool) *BuilderSession {
	s := new(BuilderSession)
	if recreate {
		s.replacement = NewBuilderReplacement(app)
	}

	return s
}

// BuilderReplacement is one deploy's explicit --recreate-builder request.
// Only the caller that claims started writes the result. Closing done
// publishes it to the other callers, including on a failed replacement.
type BuilderReplacement struct {
	targetID, targetName, network string
	orgID                         uint64
	started                       atomic.Bool
	done                          chan struct{}

	err                 error
	previousAppID       string
	appName, appID      string
	machineID, volumeID string
}

func NewBuilderReplacement(app *flaps.App) *BuilderReplacement {
	return &BuilderReplacement{
		targetID:   app.ID,
		targetName: app.Name,
		network:    app.Network,
		orgID:      uint64(app.Organization.InternalNumericID),
		done:       make(chan struct{}),
	}
}

func builderInOrg(app *flaps.App, orgID uint64) bool {
	return app != nil && app.ID != "" && app.Name != "" &&
		app.Organization.InternalNumericID > 0 && uint64(app.Organization.InternalNumericID) == orgID
}

func (r *BuilderReplacement) matchesTarget(app *flaps.App) bool {
	return builderInOrg(app, r.orgID) && app.ID == r.targetID && app.Name == r.targetName && app.Network == r.network
}

// ErrBuilderReplacement marks an unsafe or failed replacement. Switching
// transports cannot resolve it and could hide the original error.
var ErrBuilderReplacement = errors.New("remote builder replacement failed")

var errBuilderVolumeUnattached = errors.New("the replacement builder volume is not attached to a Machine")

// During replacement a deleted app can still appear alongside its successor.
// Ignore only that ID. Never choose between other builders by listing order.
func (p *Provisioner) singleBuilder(ctx context.Context, deletedID string) (*flaps.App, error) {
	apps, err := p.remoteBuilderApps(ctx)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var builders []*flaps.App
	for i := range apps {
		if deletedID != "" && apps[i].ID == deletedID && uint64(apps[i].Organization.InternalNumericID) == p.orgID {
			continue
		}
		builders = append(builders, &apps[i])
	}
	switch len(builders) {
	case 0:
		return nil, nil
	case 1:
		return builders[0], nil
	}

	// Only suggest removing apps if the listing identifies distinct builders in this org.
	names, ids := make(map[string]bool), make(map[string]bool)
	for _, app := range builders {
		if app.Name == "" || app.ID == "" || app.Organization.InternalNumericID <= 0 ||
			uint64(app.Organization.InternalNumericID) != p.orgID || names[app.Name] || ids[app.ID] {
			return nil, fmt.Errorf("%w: cannot confirm shared builder identities in %s", ErrBuilderReplacement, p.orgSlug)
		}
		names[app.Name], ids[app.ID] = true, true
	}
	err = fmt.Errorf("%w: multiple shared builders found in %s: %s", ErrBuilderReplacement, p.orgSlug, strings.Join(slices.Sorted(maps.Keys(names)), ", "))

	return nil, flyerr.WithSuggestion(err, "Wait for active builds to finish. Keep one builder and remove only unused extras with 'fly apps destroy <builder-name>', then retry. Removing a builder permanently deletes its cache.")
}

func (p *Provisioner) deletePrevious(ctx context.Context, previous *flaps.App) error {
	// DeleteApp takes a name. Recheck the selection and send the delete once.
	current, err := p.singleBuilder(ctx, "")
	if err != nil {
		return err
	}
	if !builderInOrg(current, p.orgID) || current.Name != previous.Name || current.ID != previous.ID {
		return errors.New("the shared builder changed during replacement, retry the deploy")
	}
	if err := flapsutil.DeleteApp(ctx, previous.Name); err != nil && !isAppNotFound(err) {
		return err
	}

	return p.checkForSuccessor(ctx, previous.ID)
}

// Another deploy may have installed a builder during validation or deletion.
func (p *Provisioner) checkForSuccessor(ctx context.Context, previousID string) error {
	current, err := p.singleBuilder(ctx, previousID)
	if err != nil {
		return err
	}
	if current != nil {
		return errors.New("the shared builder changed during replacement, retry the deploy")
	}

	return nil
}

func builderVolume(m *fly.Machine) string {
	if m.Config == nil || len(m.Config.Mounts) != 1 {
		return ""
	}

	return m.Config.Mounts[0].Volume
}

// Reconnect to the same builder, never repair or replace it here. Listings
// can briefly lag creation, even after waiting for the Machine to start.
func (r *BuilderReplacement) reuse(ctx context.Context, p *Provisioner) (*fly.Machine, *flaps.App, error) {
	select {
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case <-r.done:
	}
	if r.err != nil {
		return nil, nil, r.err
	}

	if r.appID == "" {
		return nil, nil, ErrBuilderReplacement
	}

	// Give the listings the same five attempts as a newly created volume.
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		m, app, err := r.validate(ctx, p)
		if err == nil || errors.Is(err, ErrBuilderReplacement) {
			return m, app, err
		}
		incomplete := err == NoBuilderApp || err == NoBuilderMachine || err == NoBuilderVolume ||
			err == errBuilderVolumeUnattached || isAppNotFound(err)
		if err == BuilderMachineNotStarted && m != nil && m.ID == r.machineID {
			incomplete = m.State == fly.MachineStateCreated || m.State == "starting"
		}
		if !incomplete || attempt == 5 {
			return nil, nil, fmt.Errorf("%w: %w", ErrBuilderReplacement, err)
		}
		pause.For(ctx, time.Second)
	}
}

func (r *BuilderReplacement) validate(ctx context.Context, p *Provisioner) (*fly.Machine, *flaps.App, error) {
	m, err := p.validateBuilderWithVolume(ctx, &flaps.App{Name: r.appName}, r)
	if err != nil {
		return m, nil, err
	}
	if m.ID != r.machineID || builderVolume(m) != r.volumeID {
		return nil, nil, errors.New("the replacement builder Machine or mount changed, retry the deploy")
	}

	// Validation reads by name. Confirm the org still selects this app.
	app, err := p.singleBuilder(ctx, r.previousAppID)
	if err != nil {
		return nil, nil, err
	}
	if app == nil || (r.previousAppID != "" && app.ID == r.previousAppID) {
		return nil, nil, NoBuilderApp
	}
	if app.Name != r.appName || app.ID != r.appID || !builderInOrg(app, r.orgID) {
		return nil, nil, errors.New("the replacement builder changed, retry the deploy")
	}

	return m, app, nil
}
