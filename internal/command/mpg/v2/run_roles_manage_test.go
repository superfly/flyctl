package cmdv2

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/prompt"
	mpgv2 "github.com/superfly/flyctl/internal/uiex/mpg/v2"
	"github.com/superfly/flyctl/iostreams"
)

// manageTestContext has the flags of the role and access commands, and no
// terminal.
func manageTestContext(t *testing.T, jsonOutput bool) (context.Context, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()

	io, _, stdout, stderr := iostreams.Test()
	ctx := iostreams.NewContext(context.Background(), io)
	ctx = config.NewContext(ctx, &config.Config{JSONOutput: jsonOutput})
	flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
	for _, name := range []string{"role", "username", "member", "database", "schema", "level"} {
		flags.String(name, "", "")
	}
	flags.Bool("yes", false, "")

	return flagctx.NewContext(ctx, flags), stdout, stderr
}

func setFlags(t *testing.T, ctx context.Context, flags map[string]string) {
	t.Helper()
	for name, value := range flags {
		require.NoError(t, flag.SetString(ctx, name, value))
	}
}

func requireTypedError(t *testing.T, err error, message string) {
	t.Helper()
	require.EqualError(t, err, message)
	require.ErrorIs(t, err, prompt.ErrNonInteractive)
}

func TestCheckRequiredFlags(t *testing.T) {
	for _, tt := range []struct {
		name       string
		jsonOutput bool
		flags      map[string]string
		want       string
	}{
		{name: "all given", flags: map[string]string{"role": "analytics", "member": "alice"}},
		{name: "no terminal", want: "role must be specified with --role flag when not running interactively"},
		{name: "json", jsonOutput: true, want: "role must be specified with --role flag when using --json"},
		{name: "the second is missing", flags: map[string]string{"role": "analytics"}, want: "member must be specified with --member flag when not running interactively"},
		{name: "the second is missing with json", jsonOutput: true, flags: map[string]string{"role": "analytics"}, want: "member must be specified with --member flag when using --json"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, _, _ := manageTestContext(t, tt.jsonOutput)
			setFlags(t, ctx, tt.flags)

			err := CheckRequiredFlags(ctx, "role", "member")
			if tt.want == "" {
				require.NoError(t, err)

				return
			}
			requireTypedError(t, err, tt.want)
		})
	}
}

// quickWake makes a test that answers the waking 409 look again at once. The
// long timeout is so a slow machine doesn't end the wait early.
func quickWake(ctx context.Context) context.Context {
	return mpgv2.WithWakeWait(ctx, mpgv2.WakeWait{Timeout: time.Minute, Interval: time.Millisecond})
}

// answerNo returns the answer for the call with the given number, which
// starts at 1: nil once the listed ones are used up.
func answerNo(answers []error, call int) error {
	if call <= len(answers) {
		return answers[call-1]
	}

	return nil
}

func TestRunRolesCreate(t *testing.T) {
	const what = "failed to create role analytics in cluster mpg-123: "
	const created = `Group role analytics created in cluster mpg-123
Give it access: fly mpg roles grant mpg-123 --role analytics --database <database> --level read
Add a member:   fly mpg roles add-member mpg-123 --role analytics --member <user>
`
	const badName = `role name \"Team B\" contains invalid characters: must match [a-z0-9]([-_a-z0-9]*[a-z0-9])?`

	for _, tt := range []struct {
		name       string
		jsonOutput bool
		answers    []error
		wantCalls  int // 1 when left out
		wantOut    string
		wantJSON   string
		wantErr    string
		wantHint   string
	}{
		{name: "creates", wantOut: created},
		{name: "json", jsonOutput: true, wantJSON: `{"name":"analytics","member_count":0}`},
		{name: "name taken", answers: []error{apiAnswer(409, `{"error":"A user or role named \"analytics\" already exists"}`)}, wantErr: what + `A user or role named "analytics" already exists`},
		{name: "bad name", answers: []error{apiAnswer(400, `{"error":"`+badName+`"}`)}, wantErr: what + `role name "Team B" contains invalid characters: must match [a-z0-9]([-_a-z0-9]*[a-z0-9])?`},
		{name: "cluster not updated yet", answers: []error{rolesNotAvailable()}, wantErr: what + "Customer roles are not available on this cluster yet", wantHint: "Nothing was changed."},
		{name: "waking cluster", answers: []error{apiAnswer(409, wakingBody)}, wantCalls: 2, wantOut: created},
		{name: "token without write access", answers: []error{apiAnswer(404, `{"error":"Cluster not found"}`)}, wantErr: what + "the cluster was not found, or your token doesn't have access to do this"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, stdout, _ := manageTestContext(t, tt.jsonOutput)
			ctx = quickWake(ctx)
			setFlags(t, ctx, map[string]string{"role": "analytics"})
			calls := 0
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{CreateManagedPostgresRoleFunc: func(_ context.Context, id, name string) (flaps.ManagedPostgresRole, error) {
				calls++
				require.Equal(t, "mpg-123", id)
				require.Equal(t, "analytics", name)
				if err := answerNo(tt.answers, calls); err != nil {
					return flaps.ManagedPostgresRole{}, err
				}

				return flaps.ManagedPostgresRole{Name: name}, nil
			}})

			err := RunRolesCreate(ctx, "mpg-123")
			require.Equal(t, max(tt.wantCalls, 1), calls)
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				require.Equal(t, tt.wantHint, flyerr.GetErrorSuggestion(err))
				require.Empty(t, stdout.String())

				return
			}
			require.NoError(t, err)
			if tt.wantJSON != "" {
				require.JSONEq(t, tt.wantJSON, stdout.String())
			} else {
				require.Equal(t, tt.wantOut, stdout.String())
			}
		})
	}
}

// Without a terminal the command stops before any call: its check refuses.
func TestRunRolesCreateNeedsRole(t *testing.T) {
	ctx, _, _ := manageTestContext(t, false)

	requireTypedError(t, CheckRequiredFlags(ctx, "role"), "role must be specified with --role flag when not running interactively")
}

func TestRunRolesDelete(t *testing.T) {
	const what = "failed to delete role analytics from cluster mpg-123: "
	const deleted = "Group role analytics deleted from cluster mpg-123\n"

	for _, tt := range []struct {
		name       string
		jsonOutput bool
		noYes      bool
		answers    []error
		wantCalls  int
		wantOut    string
		wantJSON   string
		wantErr    string
		wantTyped  string
	}{
		{name: "deletes with --yes", wantCalls: 1, wantOut: deleted},
		{name: "json", jsonOutput: true, wantCalls: 1, wantJSON: `{"name":"analytics"}`},
		{name: "refuses without --yes", noYes: true, wantTyped: "--yes flag must be specified when not running interactively"},
		{name: "json refuses without --yes", jsonOutput: true, noYes: true, wantTyped: "--yes flag must be specified when using --json"},
		{name: "no such role", answers: []error{apiAnswer(404, `{"error":"role \"analytics\" does not exist"}`)}, wantCalls: 1, wantErr: what + `role "analytics" does not exist`},
		{name: "owns objects", answers: []error{apiAnswer(400, `{"error":"role \"analytics\" owns objects in database \"app\"; reassign or drop them before dropping the role"}`)}, wantCalls: 1, wantErr: what + `role "analytics" owns objects in database "app"; reassign or drop them before dropping the role`},
		{name: "waking cluster", answers: []error{apiAnswer(409, wakingBody)}, wantCalls: 2, wantOut: deleted},
		{name: "lock busy", answers: []error{apiAnswer(503, `{"error":"the backend's text"}`)}, wantCalls: 1, wantErr: what + "the backend's text"},
		{name: "not managed by the admins", answers: []error{apiAnswer(400, `{"error":"role \"analytics\" is not managed by this cluster's admins"}`)}, wantCalls: 1, wantErr: what + `role "analytics" is not managed by this cluster's admins`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, stdout, _ := manageTestContext(t, tt.jsonOutput)
			ctx = quickWake(ctx)
			setFlags(t, ctx, map[string]string{"role": "analytics"})
			if !tt.noYes {
				setFlags(t, ctx, map[string]string{"yes": "true"})
			}
			calls := 0
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{DeleteManagedPostgresRoleFunc: func(_ context.Context, id, role string) error {
				calls++
				require.Equal(t, "mpg-123", id)
				require.Equal(t, "analytics", role)

				return answerNo(tt.answers, calls)
			}})

			err := RunRolesDelete(ctx, "mpg-123")
			require.Equal(t, tt.wantCalls, calls)
			switch {
			case tt.wantTyped != "":
				requireTypedError(t, err, tt.wantTyped)
				require.Empty(t, stdout.String())
			case tt.wantErr != "":
				require.EqualError(t, err, tt.wantErr)
				require.Empty(t, flyerr.GetErrorSuggestion(err))
				require.Empty(t, stdout.String())
			case tt.wantJSON != "":
				require.NoError(t, err)
				require.JSONEq(t, tt.wantJSON, stdout.String())
			default:
				require.NoError(t, err)
				require.Equal(t, tt.wantOut, stdout.String())
			}
		})
	}
}

// memberMock answers both member writes, and records the pairs it got.
func memberMock(t *testing.T, answers []error, calls *[]string) *mock.FlapsClient {
	t.Helper()
	write := func(_ context.Context, id, role, member string) error {
		require.Equal(t, "mpg-123", id)
		*calls = append(*calls, role+"/"+member)

		return answerNo(answers, len(*calls))
	}

	return &mock.FlapsClient{AddManagedPostgresRoleMemberFunc: write, RemoveManagedPostgresRoleMemberFunc: write}
}

func TestRunRolesAddMember(t *testing.T) {
	const what = "failed to add alice to role analytics in cluster mpg-123: "
	const added = "alice added to group role analytics in cluster mpg-123\n"

	for _, tt := range []struct {
		name       string
		jsonOutput bool
		answers    []error
		wantCalls  int // 1 when left out
		wantOut    string
		wantJSON   string
		wantErr    string
		wantHint   string
	}{
		{name: "adds", wantOut: added},
		{name: "json", jsonOutput: true, wantJSON: `{"role":"analytics","member":"alice"}`},
		{name: "no such member", answers: []error{apiAnswer(404, `{"error":"member \"alice\" does not exist"}`)}, wantErr: what + `member "alice" does not exist`},
		{name: "loop", answers: []error{apiAnswer(400, `{"error":"adding \"a\" to \"b\" would make a loop of roles"}`)}, wantErr: what + `adding "a" to "b" would make a loop of roles`},
		{name: "not managed by the admins", answers: []error{apiAnswer(400, `{"error":"role \"analytics\" is not managed by this cluster's admins"}`)}, wantErr: what + `role "analytics" is not managed by this cluster's admins`},
		{name: "cluster not updated yet", answers: []error{rolesNotAvailable()}, wantErr: what + "Customer roles are not available on this cluster yet", wantHint: "Nothing was changed."},
		{name: "waking cluster", answers: []error{apiAnswer(409, wakingBody)}, wantCalls: 2, wantOut: added},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, stdout, _ := manageTestContext(t, tt.jsonOutput)
			ctx = quickWake(ctx)
			setFlags(t, ctx, map[string]string{"role": "analytics", "member": "alice"})
			var calls []string
			ctx = flapsutil.NewContextWithClient(ctx, memberMock(t, tt.answers, &calls))

			err := RunRolesAddMember(ctx, "mpg-123")
			require.Len(t, calls, max(tt.wantCalls, 1))
			require.Equal(t, "analytics/alice", calls[0])
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				require.Equal(t, tt.wantHint, flyerr.GetErrorSuggestion(err))
				require.Empty(t, stdout.String())

				return
			}
			require.NoError(t, err)
			if tt.wantJSON != "" {
				require.JSONEq(t, tt.wantJSON, stdout.String())
			} else {
				require.Equal(t, tt.wantOut, stdout.String())
			}
		})
	}
}

// Without a terminal, or with --json, the command stops before any call: its
// check refuses.
func TestRunRolesAddMemberNeedsMember(t *testing.T) {
	for jsonOutput, want := range map[bool]string{
		false: "member must be specified with --member flag when not running interactively",
		true:  "member must be specified with --member flag when using --json",
	} {
		ctx, _, _ := manageTestContext(t, jsonOutput)
		setFlags(t, ctx, map[string]string{"role": "analytics"})

		requireTypedError(t, CheckRequiredFlags(ctx, "role", "member"), want)
	}
}

func TestRunRolesRemoveMember(t *testing.T) {
	const what = "failed to remove alice from role analytics in cluster mpg-123: "
	const removed = "alice removed from group role analytics in cluster mpg-123\n"

	for _, tt := range []struct {
		name       string
		jsonOutput bool
		noYes      bool
		answers    []error
		wantCalls  int
		wantOut    string
		wantJSON   string
		wantErr    string
		wantTyped  string
	}{
		{name: "removes with --yes", wantCalls: 1, wantOut: removed},
		{name: "json", jsonOutput: true, wantCalls: 1, wantJSON: `{"role":"analytics","member":"alice"}`},
		{name: "refuses without --yes", noYes: true, wantTyped: "--yes flag must be specified when not running interactively"},
		{name: "json refuses without --yes", jsonOutput: true, noYes: true, wantTyped: "--yes flag must be specified when using --json"},
		{name: "member granted the role to others", answers: []error{apiAnswer(400, `{"error":"member \"a\" granted role \"b\" to others; remove those members first"}`)}, wantCalls: 1, wantErr: what + `member "a" granted role "b" to others; remove those members first`},
		{name: "waking cluster", answers: []error{apiAnswer(409, wakingBody)}, wantCalls: 2, wantOut: removed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, stdout, _ := manageTestContext(t, tt.jsonOutput)
			ctx = quickWake(ctx)
			setFlags(t, ctx, map[string]string{"role": "analytics", "member": "alice"})
			if !tt.noYes {
				setFlags(t, ctx, map[string]string{"yes": "true"})
			}
			var calls []string
			ctx = flapsutil.NewContextWithClient(ctx, memberMock(t, tt.answers, &calls))

			err := RunRolesRemoveMember(ctx, "mpg-123")
			require.Len(t, calls, tt.wantCalls)
			if tt.wantCalls > 0 {
				require.Equal(t, "analytics/alice", calls[0])
			}
			switch {
			case tt.wantTyped != "":
				requireTypedError(t, err, tt.wantTyped)
				require.Empty(t, stdout.String())
			case tt.wantErr != "":
				require.EqualError(t, err, tt.wantErr)
				require.Empty(t, stdout.String())
			case tt.wantJSON != "":
				require.NoError(t, err)
				require.JSONEq(t, tt.wantJSON, stdout.String())
			default:
				require.NoError(t, err)
				require.Equal(t, tt.wantOut, stdout.String())
			}
		})
	}
}
