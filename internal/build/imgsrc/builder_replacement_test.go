package imgsrc

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
)

func TestBuilderReplacement(t *testing.T) {
	for _, failure := range []string{"success", "delete", "create", "launch"} {
		t.Run(failure, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				owner := flaps.AppOrganizationInfo{Slug: "org", InternalNumericID: 7}
				replacement := NewBuilderReplacement(&flaps.App{Organization: owner})
				lost := errors.New("lost response")
				resume := make(chan struct{})
				stale := make(chan struct{})
				first := true
				app := flaps.App{Name: "old", ID: "old", Organization: owner}
				var machine *fly.Machine
				var deletes, volumeDeletes []string
				var creates, launches int
				ctx := flapsutil.NewContextWithClient(testingContext(t), &mock.FlapsClient{
					ListAppsFunc: func(context.Context, flaps.ListAppsRequest) ([]flaps.App, error) {
						if first {
							first = false
							old := app
							<-stale

							return []flaps.App{old}, nil
						}

						return []flaps.App{app}, nil
					},
					DeleteAppFunc: func(_ context.Context, name string) error {
						deletes = append(deletes, name)
						if name == "old" {
							<-resume
							if failure == "delete" {
								return lost
							}
						}

						return nil
					},
					CreateAppFunc: func(_ context.Context, req flaps.CreateAppRequest) (*flaps.App, error) {
						creates++
						app = flaps.App{Name: req.Name, ID: "new", Organization: owner}
						if failure == "create" {
							return nil, lost
						}

						return &app, nil
					},
					GetAppFunc: func(context.Context, string) (*flaps.App, error) { return &app, nil },
					AssignIPFunc: func(context.Context, string, flaps.AssignIPRequest) (*flaps.AssignIPResponse, error) {
						return &flaps.AssignIPResponse{}, nil
					},
					WaitForAppFunc: func(context.Context, string) error { return nil },
					CreateVolumeFunc: func(context.Context, string, fly.CreateVolumeRequest) (*fly.Volume, error) {
						return &fly.Volume{ID: "vol"}, nil
					},
					DeleteVolumeFunc: func(_ context.Context, name, id string) (*fly.Volume, error) {
						volumeDeletes = append(volumeDeletes, name+"/"+id)
						return nil, nil
					},
					LaunchFunc: func(_ context.Context, _ string, in fly.LaunchMachineInput) (*fly.Machine, error) {
						launches++
						if failure == "launch" {
							return nil, lost
						}
						machine = &fly.Machine{ID: "m", State: "started", Config: in.Config}

						return machine, nil
					},
					WaitFunc: func(context.Context, string, string, ...flaps.WaitOption) error { return nil },
					GetVolumesFunc: func(context.Context, string) ([]fly.Volume, error) {
						return []fly.Volume{{ID: "vol", AttachedMachine: new("m")}}, nil
					},
					ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
						return []*fly.Machine{machine}, nil
					},
				})

				ensure := func(ctx context.Context) error {
					p := NewProvisionerUiexOrg(&uiex.Organization{Slug: "org", InternalNumericID: 7})
					m, a, err := p.EnsureBuilder(ctx, "iad", replacement)
					if err == nil && (m.ID != "m" || a.ID != "new") {
						t.Error("used the wrong builder")
					}

					return err
				}
				results := make(chan error, 3)
				go func() { results <- ensure(ctx) }()
				synctest.Wait() // First lookup is still reading the old builder.
				go func() { results <- ensure(ctx) }()
				synctest.Wait() // First delete is in flight.
				go func() { results <- ensure(ctx) }()
				waitCtx, cancel := context.WithCancel(ctx)
				canceled := make(chan error, 1)
				go func() { canceled <- ensure(waitCtx) }()
				synctest.Wait()
				cancel()
				require.ErrorIs(t, <-canceled, context.Canceled)
				require.Empty(t, results)
				close(resume)

				ownerErr, waiterErr := <-results, <-results
				close(stale) // A late lookup must not claim another replacement.
				for _, err := range []error{ownerErr, waiterErr, <-results, ensure(ctx)} {
					if failure != "success" {
						require.ErrorIs(t, err, lost)
						require.ErrorIs(t, err, ErrBuilderReplacement)
					} else {
						require.NoError(t, err)
					}
				}
				if failure == "launch" {
					require.Equal(t, []string{"old", app.Name}, deletes)
					require.Equal(t, []string{app.Name + "/vol"}, volumeDeletes)
				} else {
					require.Equal(t, []string{"old"}, deletes)
					require.Empty(t, volumeDeletes)
				}
				switch failure {
				case "delete":
					require.Zero(t, creates)
				case "create":
					require.Equal(t, 1, creates)
					require.Zero(t, launches)
				default:
					require.Equal(t, 1, creates)
					require.Equal(t, 1, launches)
				}
			})
		})
	}
}

func TestDuplicateBuilders(t *testing.T) {
	owner := flaps.AppOrganizationInfo{Slug: "org", InternalNumericID: 7}
	first := flaps.App{Name: "builder-one", ID: "one", Organization: owner}
	second := flaps.App{Name: "builder-two", ID: "two", Organization: owner}
	previous := flaps.App{Name: "deleted-builder", ID: "old", Organization: owner}
	listing := []flaps.App{second, first}
	// Only listing is allowed. Never choose a builder to delete by list order.
	ctx := flapsutil.NewContextWithClient(testingContext(t), &mock.FlapsClient{
		ListAppsFunc: func(context.Context, flaps.ListAppsRequest) ([]flaps.App, error) {
			return listing, nil
		},
	})
	p := NewProvisionerUiexOrg(&uiex.Organization{Slug: owner.Slug, InternalNumericID: 7})
	r := NewBuilderReplacement(&flaps.App{Organization: owner})
	_, _, err := p.EnsureBuilder(ctx, "iad", r)
	require.ErrorIs(t, err, ErrBuilderReplacement)
	require.ErrorContains(t, err, "multiple shared builders found in org: builder-one, builder-two")
	require.NotContains(t, err.Error(), "retry the deploy")
	require.Contains(t, flyerr.GetErrorSuggestion(err), "fly apps destroy <builder-name>")

	listing = []flaps.App{first, previous, second}
	_, err = p.singleBuilder(ctx, previous.ID)
	require.ErrorIs(t, err, ErrBuilderReplacement)
	require.ErrorContains(t, err, "builder-one")
	require.ErrorContains(t, err, "builder-two")
	require.NotContains(t, err.Error(), previous.Name)

	for _, ambiguous := range []flaps.App{
		{Name: second.Name, ID: second.ID},
		{Name: second.Name, ID: second.ID, Organization: flaps.AppOrganizationInfo{InternalNumericID: 8}},
		{Name: first.Name, ID: second.ID, Organization: owner},
		{Name: second.Name, ID: first.ID, Organization: owner},
	} {
		listing = []flaps.App{first, ambiguous}
		_, err = p.singleBuilder(ctx, "")
		require.ErrorIs(t, err, ErrBuilderReplacement)
		require.Empty(t, flyerr.GetErrorSuggestion(err))
	}
}

func TestBuilderReplacementConfirmsDelete(t *testing.T) {
	t.Run("explicit", func(t *testing.T) { testBuilderReplacementConfirmsDelete(t, true) })
	t.Run("automatic", func(t *testing.T) { testBuilderReplacementConfirmsDelete(t, false) })
}

func testBuilderReplacementConfirmsDelete(t *testing.T, explicit bool) {
	t.Setenv("FLY_FLAPS_BASE_URL", "http://builder.invalid")
	const (
		old    = `{"name":"builder","id":"old","organization":{"internal_numeric_id":7}}`
		reused = `{"name":"builder","id":"new","organization":{"internal_numeric_id":7}}`
		other  = `{"name":"other","id":"other","organization":{"internal_numeric_id":7}}`
	)
	for _, tc := range []struct {
		name         string
		deleteStatus int
		listing      string
	}{
		{"same name with a new ID", 0, reused},
		{"different organization", 0, strings.Replace(old, ":7", ":8", 1)},
		{"missing ID", 0, strings.Replace(old, "old", "", 1)},
		{"builder disappeared", 0, ""},
		{"another builder before delete", 0, old + "," + other},
		{"changed during delete", http.StatusNotFound, reused},
		{"another builder after 404", http.StatusNotFound, old + "," + other},
		{"another builder after 202", http.StatusAccepted, old + "," + other},
		{"lost delete response", http.StatusServiceUnavailable, old},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := testingContext(t)
			var lists, deletes int
			client, err := flaps.NewWithOptions(ctx, flaps.NewClientOpts{Transport: builderTransport(func(req *http.Request) (*http.Response, error) {
				status := http.StatusOK
				var body string
				switch req.Method + " " + req.URL.Path {
				case "GET /v1/apps/builder/volumes":
					body = `[{"id":"volume"}]`
				case "GET /v1/apps/builder/machines":
					// An invalid Machine count triggers automatic replacement.
					body = `[{"id":"one"},{"id":"two"}]`
				case "GET /v1/apps":
					lists++
					listing := old
					if lists > 1 && (tc.deleteStatus == 0 || deletes > 0) {
						listing = tc.listing
					}
					body = `{"apps":[` + listing + `]}`
				case "DELETE /v1/apps/builder":
					require.NotZero(t, tc.deleteStatus, "deleted a changed builder")
					deletes++
					status, body = tc.deleteStatus, `{"error":"delete failed"}`
					if status == http.StatusAccepted {
						body = ""
					}
				default:
					t.Fatalf("unexpected %s %s", req.Method, req.URL.Path)
				}

				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			})})
			require.NoError(t, err)
			ctx = flapsutil.NewContextWithClient(ctx, client)
			p := NewProvisionerUiexOrg(&uiex.Organization{Slug: "org", InternalNumericID: 7})
			var r *BuilderReplacement
			if explicit {
				r = NewBuilderReplacement(&flaps.App{Organization: flaps.AppOrganizationInfo{InternalNumericID: 7}})
			}
			_, _, err = p.EnsureBuilder(ctx, "iad", r)
			require.ErrorIs(t, err, ErrBuilderReplacement)
			if explicit {
				_, _, err := p.EnsureBuilder(ctx, "iad", r)
				require.ErrorIs(t, err, ErrBuilderReplacement)
			}
			if tc.deleteStatus != 0 {
				require.Equal(t, 1, deletes)
			}
		})
	}
}

func TestReplacementBuilderValidation(t *testing.T) {
	for _, scenario := range []string{"delayed", "app 404", "absent", "app ID", "org", "volume", "attachment", "detached", "mount", "machine", "stopped", "starting", "kind", "old first", "old last", "another builder"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := NewProvisionerUiexOrg(&uiex.Organization{Slug: "org", InternalNumericID: 7})
				app := flaps.App{ID: "id", Name: "replacement", Organization: flaps.AppOrganizationInfo{InternalNumericID: 7}}
				volume := fly.Volume{ID: "vol", AttachedMachine: new("m")}
				machine := &fly.Machine{ID: "m", State: "started", Config: &fly.MachineConfig{Mounts: []fly.MachineMount{{Volume: "vol"}}}}
				r := NewBuilderReplacement(&app)
				r.started.Store(true)
				r.previousAppID = "old"
				r.appName, r.appID = app.Name, app.ID
				r.machineID, r.volumeID = machine.ID, volume.ID
				close(r.done)

				switch scenario {
				case "app ID":
					app.ID = "other"
				case "org":
					app.Organization.InternalNumericID++
				case "volume":
					volume.ID = "other"
				case "attachment":
					volume.AttachedMachine = new("other")
				case "detached":
					volume.AttachedMachine = nil
				case "mount":
					machine.Config.Mounts[0].Volume = "other"
				case "machine":
					machine.ID = "other"
				case "stopped":
					machine.State = "stopped"
				case "kind":
					machine.Config.Services = []fly.MachineService{{InternalPort: buildkitGRPCPort}}
				}
				var apps, volumes, machines int
				ctx := flapsutil.NewContextWithClient(testingContext(t), &mock.FlapsClient{
					ListAppsFunc: func(context.Context, flaps.ListAppsRequest) ([]flaps.App, error) {
						apps++
						if scenario == "absent" || (scenario == "delayed" && apps == 1) {
							return nil, nil
						}
						if scenario == "delayed" && apps == 2 {
							return []flaps.App{{Name: "old-builder", ID: "old"}}, nil
						}
						old := flaps.App{Name: "old-builder", ID: "old", Organization: app.Organization}
						switch scenario {
						case "old first":
							return []flaps.App{old, app}, nil
						case "old last":
							return []flaps.App{app, old}, nil
						case "another builder":
							return []flaps.App{app, {Name: "other", ID: "other", Organization: app.Organization}}, nil
						}

						return []flaps.App{app}, nil
					},
					GetVolumesFunc: func(context.Context, string) ([]fly.Volume, error) {
						volumes++
						if scenario == "app 404" {
							switch volumes {
							case 1:
								return nil, &flaps.FlapsError{ResponseStatusCode: 404}
							case 2:
								return []fly.Volume{{ID: volume.ID}}, nil
							}
						}
						if scenario == "delayed" && volumes == 1 {
							return nil, nil
						}

						return []fly.Volume{volume}, nil
					},
					ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
						machines++
						if scenario == "delayed" && machines == 1 {
							return nil, nil
						}
						if scenario == "starting" && machines == 1 {
							return []*fly.Machine{{ID: machine.ID, State: "starting", Config: machine.Config}}, nil
						}

						return []*fly.Machine{machine}, nil
					},
					DeleteAppFunc: func(context.Context, string) error { t.Fatal("deleted the replacement"); return nil },
				})
				m, a, err := p.EnsureBuilder(ctx, "iad", r)
				if scenario == "app 404" {
					require.Equal(t, 3, volumes, "wait for the volume attachment to become visible")
				}
				if scenario == "detached" {
					require.Zero(t, machines)
				}
				if scenario == "delayed" || scenario == "app 404" || scenario == "starting" || scenario == "old first" || scenario == "old last" {
					require.NoError(t, err)
					require.Equal(t, "m", m.ID)
					require.Equal(t, "id", a.ID)
				} else {
					require.ErrorIs(t, err, ErrBuilderReplacement)
					require.Nil(t, m)
					require.Nil(t, a)
				}
			})
		})
	}
}

func TestReplacementProvisioningIdentity(t *testing.T) {
	for _, tc := range []struct {
		name string
		want []string
	}{
		{"missing app", nil},
		{"wrong app", nil},
		{"wrong org", nil},
		{"missing app ID", nil},
		{"missing volume ID", []string{"ip", "volume", "delete app"}},
		{"missing Machine ID", []string{"ip", "volume", "launch", "delete vol", "delete app"}},
		{"missing mount", []string{"ip", "volume", "launch", "delete vol", "delete app"}},
		{"wrong mount", []string{"ip", "volume", "launch", "delete vol", "delete app"}},
		{"changed app", []string{"ip", "volume", "launch"}},
		{"changed org", []string{"ip", "volume", "launch"}},
		{"missing app during cleanup", []string{"ip", "volume", "launch"}},
		{"lookup failed", []string{"ip", "volume", "launch"}},
		{"changed before volume", []string{"ip"}},
		{"changed during wait", []string{"ip", "volume", "launch", "wait"}},
		{"changed during volume cleanup", []string{"ip", "volume", "launch", "wait", "delete vol"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner := flaps.AppOrganizationInfo{InternalNumericID: 7}
			replacement := NewBuilderReplacement(&flaps.App{Organization: owner})
			p := NewProvisionerUiexOrg(&uiex.Organization{Slug: "org", InternalNumericID: 7})
			var calls []string
			var name string
			currentID := "new"
			creates := 0
			ctx := flapsutil.NewContextWithClient(testingContext(t), &mock.FlapsClient{
				ListAppsFunc: func(context.Context, flaps.ListAppsRequest) ([]flaps.App, error) { return nil, nil },
				CreateAppFunc: func(_ context.Context, req flaps.CreateAppRequest) (*flaps.App, error) {
					creates++
					name = req.Name
					app := &flaps.App{Name: name, ID: "new", Organization: owner}
					switch tc.name {
					case "missing app":
						return nil, nil
					case "wrong app":
						app.Name = "other"
					case "wrong org":
						app.Organization.InternalNumericID++
					case "missing app ID":
						app.ID = ""
					}

					return app, nil
				},
				AssignIPFunc: func(context.Context, string, flaps.AssignIPRequest) (*flaps.AssignIPResponse, error) {
					calls = append(calls, "ip")

					return &flaps.AssignIPResponse{}, nil
				},
				WaitForAppFunc: func(context.Context, string) error {
					if tc.name == "changed before volume" {
						currentID = "other"
						return errors.New("app wait failed")
					}

					return nil
				},
				CreateVolumeFunc: func(context.Context, string, fly.CreateVolumeRequest) (*fly.Volume, error) {
					calls = append(calls, "volume")
					if tc.name == "missing volume ID" {
						return &fly.Volume{}, nil
					}

					return &fly.Volume{ID: "vol"}, nil
				},
				LaunchFunc: func(_ context.Context, _ string, in fly.LaunchMachineInput) (*fly.Machine, error) {
					calls = append(calls, "launch")
					m := &fly.Machine{ID: "m", Config: in.Config}
					switch tc.name {
					case "missing Machine ID":
						m.ID = ""
					case "wrong mount":
						m.Config.Mounts[0].Volume = "other"
					case "changed during wait", "changed during volume cleanup":
						return m, nil
					default:
						m.Config = nil
					}

					return m, nil
				},
				WaitFunc: func(context.Context, string, string, ...flaps.WaitOption) error {
					calls = append(calls, "wait")
					if tc.name == "changed during wait" {
						currentID = "other"
					}

					return errors.New("machine wait failed")
				},
				GetAppFunc: func(_ context.Context, n string) (*flaps.App, error) {
					require.Equal(t, name, n)
					if tc.name == "missing app during cleanup" {
						return nil, nil
					}
					if tc.name == "lookup failed" {
						return nil, errors.New("lookup failed")
					}
					a := &flaps.App{Name: name, ID: currentID, Organization: owner}
					if tc.name == "changed org" {
						a.Organization.InternalNumericID++
					}
					if tc.name == "changed app" {
						a.ID = "other"
					}

					return a, nil
				},
				DeleteVolumeFunc: func(_ context.Context, n, id string) (*fly.Volume, error) {
					require.Equal(t, name, n)
					calls = append(calls, "delete "+id)
					if tc.name == "changed during volume cleanup" {
						currentID = "other"
					}

					return nil, nil
				},
				DeleteAppFunc: func(_ context.Context, n string) error {
					require.Equal(t, name, n)
					calls = append(calls, "delete app")

					return nil
				},
			})
			for range 2 {
				_, _, err := p.EnsureBuilder(ctx, "iad", replacement)
				require.ErrorIs(t, err, ErrBuilderReplacement)
			}
			require.Equal(t, 1, creates)
			require.Equal(t, tc.want, calls)
		})
	}
}
