package deploy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
)

var errReleaseCommandStartTimedOut = errors.New("release command Start timed out while the Machine was starting")

// Carries an already-verified exit through the existing Start retry loop.
type verifiedReleaseExitError struct {
	exit *releaseExitReceipt
}

func (e *verifiedReleaseExitError) Error() string {
	return fmt.Sprintf("release command already exited with status %d", *e.exit.ExitCode)
}

func (md *machineDeployment) checkReleaseCommandStart(ctx context.Context, expected *fly.Machine, startErr error) error {
	if releaseCommandStartTimedOut(startErr) {
		return errReleaseCommandStartTimedOut
	}
	exit, err := md.finishReleaseCommandStart(ctx, expected, startErr)
	if exit != nil {
		return &verifiedReleaseExitError{exit: exit}
	}

	return err
}

func (md *machineDeployment) explicitReleaseExit(ctx context.Context, expected *fly.Machine, eventID string) (*releaseExitReceipt, error) {
	if expected == nil || expected.ID == "" || expected.InstanceID == "" || eventID == "" {
		return nil, errors.New("missing Machine, version, or exit event identity")
	}
	reader, ok := md.flapsClient.(releaseHistoryReader)
	if !ok {
		return nil, errors.New("client does not support release history reads")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var receipt struct {
		ID         string
		InstanceID string `json:"instance_id"`
		Version    string
		Events     []releaseHistoryEvent
	}
	if err := reader.GetMachineVersion(ctx, md.app.Name, expected.ID, expected.InstanceID, &receipt); err != nil {
		return nil, err
	}
	if receipt.ID != expected.ID || receipt.InstanceID != expected.InstanceID || (receipt.Version != "" && receipt.Version != expected.InstanceID) {
		return nil, errors.New("Machine identity or version changed")
	}
	for _, event := range receipt.Events {
		if event.ID != eventID {
			continue
		}
		if event.Type != "exit" || event.Status != "stopped" {
			return nil, errors.New("event identity does not refer to an exit")
		}

		return event.exitReceipt()
	}

	return nil, errors.New("release command exit event changed during verification")
}

func releaseCommandStartTimedOut(err error) bool {
	var flapsErr *flaps.FlapsError
	return errors.As(err, &flapsErr) && flapsErr.ResponseStatusCode == http.StatusRequestTimeout &&
		flapsErr.Error() == "deadline_exceeded: failed to wait for machine to be started"
}

func (md *machineDeployment) finishReleaseCommandStart(ctx context.Context, expected *fly.Machine, startErr error) (*releaseExitReceipt, error) {
	var refusal *flaps.FlapsError
	if !errors.As(startErr, &refusal) || refusal.ResponseStatusCode != http.StatusConflict ||
		(refusal.Error() != "aborted: machine exited abruptly" && refusal.Error() != "aborted: machine failed to start, currently stopped") {
		return nil, startErr
	}
	exit, err := md.verifyFastReleaseExit(ctx, expected)
	if err != nil {
		return nil, fmt.Errorf("%w (could not verify release command exit: %v)", startErr, err)
	}

	return exit, nil
}

// Start recovery needs an explicit exit_code. The SDK otherwise decodes a
// missing code as zero.
type releaseExitReceipt struct {
	ExitCode      *int      `json:"exit_code"`
	GuestExitCode *int      `json:"guest_exit_code"`
	Signal        int       `json:"signal"`
	GuestSignal   int       `json:"guest_signal"`
	OOMKilled     bool      `json:"oom_killed"`
	RequestedStop bool      `json:"requested_stop"`
	Restarting    bool      `json:"restarting"`
	Error         string    `json:"error"`
	GuestError    string    `json:"guest_error"`
	ExitedAt      time.Time `json:"exited_at"`
}

type releaseHistoryEvent struct {
	ID, Type, Status string
	Request          struct {
		Exit    *releaseExitReceipt `json:"exit_event"`
		Monitor *struct {
			Exit *releaseExitReceipt `json:"exit_event"`
		} `json:"MonitorEvent"`
	}
}

func (e releaseHistoryEvent) exitReceipt() (*releaseExitReceipt, error) {
	x := e.Request.Exit
	if e.Request.Monitor != nil && e.Request.Monitor.Exit != nil {
		if x != nil {
			return nil, errors.New("exit event has conflicting payloads")
		}
		x = e.Request.Monitor.Exit
	}
	if x == nil || x.ExitCode == nil {
		return nil, errors.New("release command exit event has no explicit exit code")
	}

	return x, nil
}

func releaseExitFromRequest(req *fly.MachineRequest) (*releaseExitReceipt, error) {
	if req == nil {
		return nil, errors.New("missing release command exit request")
	}
	x := req.ExitEvent
	if req.MonitorEvent != nil && req.MonitorEvent.ExitEvent != nil {
		if x != nil {
			return nil, errors.New("exit event has conflicting payloads")
		}
		x = req.MonitorEvent.ExitEvent
	}
	if x == nil {
		return nil, errors.New("missing release command exit event")
	}

	return &releaseExitReceipt{
		ExitCode:      &x.ExitCode,
		GuestExitCode: &x.GuestExitCode,
		Signal:        x.Signal,
		GuestSignal:   x.GuestSignal,
		OOMKilled:     x.OOMKilled,
		RequestedStop: x.RequestedStop,
		Restarting:    x.Restarting,
	}, nil
}

// A Machine can stop abnormally even when the command returned zero.
// Do not include raw Machine errors in the deploy error.
func (x *releaseExitReceipt) abnormalReason() string {
	switch {
	case x.OOMKilled:
		return "Machine reported an out of memory event"
	case x.RequestedStop:
		return "a stop was requested"
	case x.Restarting:
		return "Machine is restarting"
	case x.Signal > 0:
		return fmt.Sprintf("command received signal %d", x.Signal)
	case x.GuestSignal > 0:
		return fmt.Sprintf("VM received signal %d", x.GuestSignal)
	case x.GuestExitCode != nil && *x.GuestExitCode != 0:
		return fmt.Sprintf("VM exited with status %d", *x.GuestExitCode)
	case x.Error != "" || x.GuestError != "":
		return "Machine reported an exit error"
	}

	return ""
}

type releaseHistoryReader interface {
	GetMachineVersion(context.Context, string, string, string, any) error
	GetMachineEvents(context.Context, string, string, int, any) error
}

var _ releaseHistoryReader = (*flaps.Client)(nil)

func (md *machineDeployment) verifyFastReleaseExit(ctx context.Context, expected *fly.Machine) (*releaseExitReceipt, error) {
	if expected == nil || expected.ID == "" || expected.InstanceID == "" {
		return nil, errors.New("missing Machine or version")
	}
	if len(expected.Events) == 0 || expected.Events[0] == nil || expected.Events[0].ID == "" {
		return nil, errors.New("missing pre-start event identity")
	}
	reader, ok := md.flapsClient.(releaseHistoryReader)
	if !ok {
		return nil, errors.New("client does not support release history reads")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var receipt struct {
		ID             string
		InstanceID     string `json:"instance_id"`
		Version, State string
		Events         []releaseHistoryEvent
	}
	if err := reader.GetMachineVersion(ctx, md.app.Name, expected.ID, expected.InstanceID, &receipt); err != nil {
		return nil, err
	}
	if receipt.ID != expected.ID || receipt.InstanceID != expected.InstanceID || (receipt.Version != "" && receipt.Version != expected.InstanceID) {
		return nil, errors.New("Machine identity or version changed")
	}
	switch receipt.State {
	case "stopped", "destroying", "destroyed":
	default:
		return nil, errors.New("Machine has no terminal result")
	}
	events := receipt.Events
	for len(events) > 0 && events[0].Type == "destroy" {
		events = events[1:]
	}
	if len(events) < 2 || events[0].ID == "" || events[0].Type != "exit" || events[0].Status != "stopped" {
		return nil, errors.New("no verified exit")
	}
	exit, err := events[0].exitReceipt()
	if err != nil {
		return nil, err
	}
	if *exit.ExitCode == 0 && (exit.ExitedAt.UnixMilli() <= 0 || exit.abnormalReason() != "") {
		return nil, errors.New("no verified successful exit")
	}
	start := events[1]
	if start.ID == "" || start.ID == events[0].ID || start.Type != "start" || (start.Status != "starting" && start.Status != "started") {
		return nil, errors.New("exit does not follow Start")
	}
	anchor := expected.Events[0]
	// Destroy can push the pre-start event out of the five events returned by
	// Get. Join the longer history to that versioned snapshot by immutable IDs.
	recent := receipt.Events
	matchesAnchor := func(e releaseHistoryEvent) bool {
		return e.ID == anchor.ID && e.Type == anchor.Type && e.Status == anchor.Status
	}
	if len(recent) == 5 && !slices.ContainsFunc(recent, matchesAnchor) {
		var full []releaseHistoryEvent
		if err := reader.GetMachineEvents(ctx, md.app.Name, expected.ID, 20, &full); err != nil {
			return nil, err
		}
		// Auto-destroy may have prepended these transitions since the versioned
		// read. Keep the entire original snapshot for the comparison below.
		for _, status := range []string{"destroyed", "destroying"} {
			if len(full) > 0 && full[0].ID != "" && full[0].ID != recent[0].ID &&
				full[0].Type == "destroy" && full[0].Status == status {
				full = full[1:]
			}
		}
		if len(full) < len(recent) {
			return nil, errors.New("incomplete Machine history")
		}
		for i, e := range recent {
			if e.ID == "" || full[i].ID != e.ID || full[i].Status != e.Status || full[i].Type != e.Type {
				return nil, errors.New("Machine history changed during verification")
			}
		}
		events = append(events[:len(events):len(events)], full[len(recent):]...)
	}
	// A normal create can return before update/stopped is published. The
	// recovered create already captured that event before sending Start.
	older := events[2:]
	if start.Status == "started" && len(older) > 0 && older[0].Type == "start" && older[0].Status == "starting" {
		older = older[1:]
	}
	for _, transition := range [][2]string{{"update", "stopped"}, {"launch", "created"}} {
		if len(older) == 0 || matchesAnchor(older[0]) {
			break
		}
		if older[0].Type == transition[0] && older[0].Status == transition[1] {
			older = older[1:]
		}
	}
	if len(older) > 0 && matchesAnchor(older[0]) {
		return exit, ctx.Err()
	}

	return nil, errors.New("Machine history does not match the pre-start observation")
}
