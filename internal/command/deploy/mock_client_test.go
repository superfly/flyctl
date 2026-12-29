package deploy

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"syscall"
	"time"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
)

type mockFlapsClient struct {
	checkRequest       func(context.Context)
	LaunchFunc         func(context.Context, string, fly.LaunchMachineInput) (*fly.Machine, error)
	breakLaunch        bool
	breakWait          bool
	breakUncordon      bool
	breakSetMetadata   bool
	breakList          bool
	omitListedMachines bool
	breakDestroy       bool
	// cordoned and stopped record the Machine IDs passed to Cordon and Stop.
	cordoned, stopped []string
	destroyFunc       func(string) error
	// enforceLeases makes Destroy refuse a leased Machine unless the call
	// carries that lease's nonce, as flaps does.
	enforceLeases bool
	breakLease    bool
	breakGet      bool
	// unhealthyGet, when true, makes Get return a Machine whose health check
	// status is Critical. Used to simulate an app that starts but whose
	// checks fail — e.g. because the new config changed the internal_port
	// or introduced a Phoenix force_ssl redirect that traps the probe.
	unhealthyGet bool
	launchInputs []fly.LaunchMachineInput

	// GetFunc, when set, overrides the default Get behaviour. Useful for tests
	// that need fine-grained control over per-machine responses (e.g. to simulate
	// an unreachable host returning an empty ImageRef).
	GetFunc func(ctx context.Context, appName, machineID string) (*fly.Machine, error)

	// GetProcessesFunc, when set, overrides the default GetProcesses behaviour.
	// Useful for tests that simulate an app slowly binding to its listening
	// sockets (see warnAboutIncorrectListenAddress).
	GetProcessesFunc func(ctx context.Context, appName, machineID string) (fly.MachinePsResponse, error)

	// uncordonTransientFailures causes Uncordon to fail this many times before
	// succeeding, simulating transient API errors for retry tests.
	uncordonTransientFailures int

	// setMetadataTransientFailures causes SetMetadata to fail this many times
	// before succeeding, simulating transient flaps 408/5xx errors for retry
	// tests of the checkpointing step.
	setMetadataTransientFailures int

	// launchPreRequestTransientFailures causes Launch to fail this many times
	// with a pre-request network error before succeeding, simulating a
	// refused TCP connection.
	launchPreRequestTransientFailures int

	// launchSilentSuccessFailures makes Launch return a 408 while still
	// registering the machine in the mock's internal state, simulating the
	// case where flaps' upstream call to flyd committed the create but the
	// response was lost. This lets tests exercise the client-side
	// idempotency lookup path in launchGreenMachineWithRetry.
	launchSilentSuccessFailures int

	// launchTransient408Failures makes Launch return a 408 without
	// committing a Machine. Subsequent lookups see an empty list.
	launchTransient408Failures int

	// cordonTransientFailures / stopTransientFailures / destroyTransientFailures
	// each make the corresponding endpoint fail this many times with a
	// retryable 408 before succeeding. They let tests exercise the retry
	// loops added to the blue-machine teardown stages of a bluegreen deploy.
	cordonTransientFailures  int
	stopTransientFailures    int
	destroyTransientFailures int

	// updateTransientFailures makes Update return a 408 this many times
	// before succeeding, exercising the in-place update retry loop used by
	// the rolling / immediate deploy strategies.
	updateTransientFailures int

	// updateCalls counts every Update invocation (including failed ones) so
	// tests can assert how many attempts were made.
	updateCalls int

	// mu to protect the members below.
	mu            sync.Mutex
	machines      []*fly.Machine
	leases        map[string]struct{}
	nextMachineID int
	destroyCalls  []destroyCall
	operationLog  []string
}

// destroyCall records one Destroy invocation so tests can assert how a
// machine was destroyed (force/kill and which lease nonce was sent).
type destroyCall struct {
	input fly.RemoveMachineInput
	nonce string
}

func (m *mockFlapsClient) AcquireLease(ctx context.Context, appName, machineID string, ttl *int) (*fly.MachineLease, error) {
	nonce := fmt.Sprintf("%x-lease", machineID)

	return m.RefreshLease(ctx, appName, machineID, ttl, nonce)
}

func (m *mockFlapsClient) AppNameAvailable(ctx context.Context, name string) (bool, error) {
	return false, fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) AssignIP(ctx context.Context, appName string, req flaps.AssignIPRequest) (res *flaps.AssignIPResponse, err error) {
	return nil, fmt.Errorf("failed to assign IP to %s", appName)
}

func (m *mockFlapsClient) CheckCertificate(ctx context.Context, appName, hostname string) (*fly.CertificateDetailResponse, error) {
	return nil, fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) Cordon(ctx context.Context, appName, machineID string, nonce string) (err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cordoned = append(m.cordoned, machineID)

	if m.cordonTransientFailures > 0 {
		m.cordonTransientFailures--

		return &flaps.FlapsError{
			OriginalError:      fmt.Errorf("transient error cordoning %s", machineID),
			ResponseStatusCode: http.StatusRequestTimeout,
			ResponseBody:       []byte("upstream timeout"),
		}
	}

	return nil
}

func (m *mockFlapsClient) CreateACMECertificate(ctx context.Context, appName string, req fly.CreateCertificateRequest) (*fly.CertificateDetailResponse, error) {
	return nil, fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) CreateApp(ctx context.Context, req flaps.CreateAppRequest) (*flaps.App, error) {
	return nil, fmt.Errorf("failed to create app")
}

func (m *mockFlapsClient) CreateCustomCertificate(ctx context.Context, appName string, req fly.ImportCertificateRequest) (*fly.CertificateDetailResponse, error) {
	return nil, fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) CreateManagedPostgresCluster(ctx context.Context, req flaps.CreateManagedPostgresClusterRequest) (flaps.ManagedPostgresCluster, error) {
	return flaps.ManagedPostgresCluster{}, fmt.Errorf("failed to create managed postgres cluster")
}

func (m *mockFlapsClient) CreateManagedPostgresDatabase(ctx context.Context, id string, req flaps.CreateManagedPostgresDatabaseRequest) (flaps.ManagedPostgresDatabase, error) {
	return flaps.ManagedPostgresDatabase{}, fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) CreateManagedPostgresUser(ctx context.Context, id string, req flaps.CreateManagedPostgresUserRequest) (flaps.ManagedPostgresUser, error) {
	return flaps.ManagedPostgresUser{}, fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) CreateManagedPostgresBackup(ctx context.Context, id string, req flaps.CreateManagedPostgresBackupRequest) error {
	return fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) CreateManagedPostgresAttachment(ctx context.Context, id string, req flaps.CreateManagedPostgresAttachmentRequest) (flaps.ManagedPostgresAttachment, error) {
	return flaps.ManagedPostgresAttachment{}, fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) EnableManagedPostgresExtension(ctx context.Context, id, database string, req flaps.EnableManagedPostgresExtensionRequest) error {
	return fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) CreateVolume(ctx context.Context, appName string, req fly.CreateVolumeRequest) (*fly.Volume, error) {
	return nil, fmt.Errorf("failed to create volume %s", req.Name)
}

func (m *mockFlapsClient) CreateVolumeSnapshot(ctx context.Context, appName, volumeId string) error {
	return fmt.Errorf("failed to create volume snapshot %s", volumeId)
}

func (m *mockFlapsClient) DeleteACMECertificate(ctx context.Context, appName, hostname string) error {
	return fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) DeleteApp(ctx context.Context, name string) error {
	return fmt.Errorf("failed to delete app %s", name)
}

func (m *mockFlapsClient) DeleteCertificate(ctx context.Context, appName, hostname string) error {
	return fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) DeleteCustomCertificate(ctx context.Context, appName, hostname string) error {
	return fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) DeleteManagedPostgresAttachment(ctx context.Context, id, appName string) error {
	return fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) DeleteManagedPostgresCluster(ctx context.Context, id string) error {
	return fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) DeleteManagedPostgresUser(ctx context.Context, id, username string) error {
	return fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) DisableManagedPostgresExtension(ctx context.Context, id, database, name string, force bool) error {
	return fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) DeleteMetadata(ctx context.Context, appName, machineID, key string) error {
	return fmt.Errorf("failed to delete metadata %s", key)
}

func (m *mockFlapsClient) DeleteAppSecret(ctx context.Context, appName, name string) (*fly.DeleteAppSecretResp, error) {
	return nil, fmt.Errorf("failed to delete app secret %s", name)
}

func (m *mockFlapsClient) DeleteIPAssignment(ctx context.Context, appName, ip string) (err error) {
	return fmt.Errorf("failed to delete IP assignment %s from %s", ip, appName)
}

func (m *mockFlapsClient) DeleteSecretKey(ctx context.Context, appName, name string) error {
	return fmt.Errorf("failed to delete secret key %s", name)
}

func (m *mockFlapsClient) DeleteVolume(ctx context.Context, appName, volumeId string) (*fly.Volume, error) {
	return nil, fmt.Errorf("failed to delete volume %s", volumeId)
}

func (m *mockFlapsClient) Destroy(ctx context.Context, appName string, input fly.RemoveMachineInput, nonce string) (err error) {
	m.mu.Lock()
	m.destroyCalls = append(m.destroyCalls, destroyCall{input: input, nonce: nonce})
	m.operationLog = append(m.operationLog, "destroy:"+input.ID)
	if m.destroyTransientFailures > 0 {
		m.destroyTransientFailures--
		m.mu.Unlock()

		return &flaps.FlapsError{
			OriginalError:      fmt.Errorf("transient error destroying %s", input.ID),
			ResponseStatusCode: http.StatusRequestTimeout,
			ResponseBody:       []byte("upstream timeout"),
		}
	}
	_, leased := m.leases[input.ID]
	m.mu.Unlock()

	if m.enforceLeases && leased && nonce != fmt.Sprintf("%x-lease", input.ID) {
		return &flaps.FlapsError{
			OriginalError:      fmt.Errorf("aborted: machine ID %s lease currently held", input.ID),
			ResponseStatusCode: http.StatusConflict,
		}
	}
	if m.destroyFunc != nil {
		return m.destroyFunc(input.ID)
	}
	if m.breakDestroy {
		return fmt.Errorf("failed to destroy %s", input.ID)
	}

	return nil
}

func (m *mockFlapsClient) Exec(ctx context.Context, appName, machineID string, in *fly.MachineExecRequest) (*fly.MachineExecResponse, error) {
	return nil, fmt.Errorf("failed to exec %s", machineID)
}

func (m *mockFlapsClient) ExtendVolume(ctx context.Context, appName, volumeId string, size_gb int) (*fly.Volume, bool, error) {
	return nil, false, fmt.Errorf("failed to extend volume %s", volumeId)
}

func (m *mockFlapsClient) FindLease(ctx context.Context, appName, machineID string) (*fly.MachineLease, error) {
	return nil, fmt.Errorf("failed to find lease for %s", machineID)
}

func (m *mockFlapsClient) ForkManagedPostgresCluster(ctx context.Context, id string, req flaps.ForkManagedPostgresClusterRequest) (flaps.ManagedPostgresCluster, error) {
	panic("not implemented")
}

func (m *mockFlapsClient) GenerateSecretKey(ctx context.Context, appName, name, typ string) (*fly.SetSecretKeyResp, error) {

	return nil, fmt.Errorf("failed to generate app secret %s", name)
}

func (m *mockFlapsClient) Get(ctx context.Context, appName, machineID string) (*fly.Machine, error) {
	m.mu.Lock()
	getFn := m.GetFunc
	breakGet := m.breakGet
	var version string
	for _, created := range m.machines {
		if created != nil && created.ID == machineID && created.GetMetadataByKey("fly_canary") == "true" {
			version = created.Version
			break
		}
	}
	m.mu.Unlock()

	if getFn != nil {
		return getFn(ctx, appName, machineID)
	}
	if breakGet {
		return nil, fmt.Errorf("failed to get %s", machineID)
	}
	status := fly.Passing
	if m.unhealthyGet {
		status = fly.Critical
	}
	// Return a machine with a single check whose status is controlled by
	// unhealthyGet. Health-check loops exit on all-passing; setting Critical
	// keeps them polling until the strategy's timeout fires.
	return &fly.Machine{
		ID: machineID, Version: version, InstanceID: version, State: fly.MachineStateStarted,
		Checks: []*fly.MachineCheckStatus{
			{Name: "check1", Status: status},
		},
		Config: &fly.MachineConfig{
			Checks: map[string]fly.MachineCheck{
				"check1": {},
			},
		},
	}, nil
}

func (m *mockFlapsClient) GetApp(ctx context.Context, name string) (*flaps.App, error) {
	return nil, fmt.Errorf("failed to get app %s", name)
}

func (m *mockFlapsClient) GetAllVolumes(ctx context.Context, appName string) ([]fly.Volume, error) {
	return nil, fmt.Errorf("failed to get all volumes")
}

func (m *mockFlapsClient) GetCertificate(ctx context.Context, appName, hostname string) (*fly.CertificateDetailResponse, error) {
	return nil, fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) GetIPAssignments(ctx context.Context, appName string) (res *flaps.ListIPAssignmentsResponse, err error) {
	return nil, fmt.Errorf("failed to get IP assignments for %s", appName)
}

func (m *mockFlapsClient) GetManagedPostgresCluster(ctx context.Context, id string) (flaps.ManagedPostgresCluster, error) {
	return flaps.ManagedPostgresCluster{}, fmt.Errorf("failed to get managed postgres cluster")
}

func (m *mockFlapsClient) GetManagedPostgresMaintenanceWindow(ctx context.Context, id string) (*flaps.ManagedPostgresMaintenanceWindow, error) {
	return nil, fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) GetManagedPostgresUserCredentials(ctx context.Context, id, username string) (flaps.ManagedPostgresUserCredentials, error) {
	return flaps.ManagedPostgresUserCredentials{}, fmt.Errorf("failed to get managed postgres user credentials")
}

func (m *mockFlapsClient) GetMany(ctx context.Context, appName string, machineIDs []string) ([]*fly.Machine, error) {
	return nil, fmt.Errorf("failed to get machines")
}

func (m *mockFlapsClient) GetMetadata(ctx context.Context, appName, machineID string) (map[string]string, error) {
	return nil, fmt.Errorf("failed to get metadata for %s", machineID)
}

func (m *mockFlapsClient) GetPlacements(ctx context.Context, req *flaps.GetPlacementsRequest) ([]flaps.RegionPlacement, error) {
	return nil, fmt.Errorf("failed to get placements")
}

func (m *mockFlapsClient) GetMachineVersion(ctx context.Context, appName, machineID, version string, out any) error {
	return fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) GetProcesses(ctx context.Context, appName, machineID string) (fly.MachinePsResponse, error) {
	m.mu.Lock()
	fn := m.GetProcessesFunc
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, appName, machineID)
	}

	return nil, fmt.Errorf("failed to get processes for %s", machineID)
}

func (m *mockFlapsClient) GetRegions(ctx context.Context) (*flaps.RegionData, error) {
	return nil, fmt.Errorf("failed to get regions")
}

func (m *mockFlapsClient) GetVolume(ctx context.Context, appName, volumeId string) (*fly.Volume, error) {
	return nil, fmt.Errorf("failed to get volume %s", volumeId)
}

func (m *mockFlapsClient) GetVolumeSnapshots(ctx context.Context, appName, volumeId string) ([]fly.VolumeSnapshot, error) {
	return nil, fmt.Errorf("failed to get volume snapshots for %s", volumeId)
}

func (m *mockFlapsClient) GetVolumes(ctx context.Context, appName string) ([]fly.Volume, error) {
	return nil, fmt.Errorf("failed to get volumes")
}

func (m *mockFlapsClient) Kill(ctx context.Context, appName, machineID string) (err error) {
	return fmt.Errorf("failed to kill %s", machineID)
}

func (m *mockFlapsClient) Launch(ctx context.Context, appName string, builder fly.LaunchMachineInput) (*fly.Machine, error) {
	if m.checkRequest != nil {
		m.checkRequest(ctx)
	}
	if m.LaunchFunc != nil {
		return m.LaunchFunc(ctx, appName, builder)
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.launchPreRequestTransientFailures > 0 {
		m.launchPreRequestTransientFailures--

		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	}

	if m.launchTransient408Failures > 0 {
		m.launchTransient408Failures--

		return nil, &flaps.FlapsError{
			OriginalError:      fmt.Errorf("upstream timeout launching %s", builder.ID),
			ResponseStatusCode: http.StatusRequestTimeout,
			ResponseBody:       []byte("upstream timeout"),
		}
	}

	if m.breakLaunch {
		return nil, &flaps.FlapsError{ResponseStatusCode: 400, OriginalError: fmt.Errorf("failed to launch %s", builder.ID)}
	}
	m.nextMachineID += 1
	m.launchInputs = append(m.launchInputs, builder)
	m.operationLog = append(m.operationLog, "launch:"+builder.ID)

	shortDuration := fly.Duration{Duration: 10 * time.Millisecond}

	// Copy the builder's metadata onto the created machine so that
	// List-based idempotency lookups can find it (matching real flaps
	// behaviour: the metadata we sent in the launch input is persisted
	// and returned by subsequent List/Get calls).
	metadata := map[string]string{}
	if builder.Config != nil && builder.Config.Metadata != nil {
		for k, v := range builder.Config.Metadata {
			metadata[k] = v
		}
	}

	created := &fly.Machine{
		ID:         fmt.Sprintf("%x", m.nextMachineID),
		LeaseNonce: fmt.Sprintf("%x-launch-lease", m.nextMachineID),
		Config: &fly.MachineConfig{
			Metadata: metadata,
			// Use a near-zero grace period and interval so that health-check
			// goroutines poll almost immediately in tests without real timing.
			Checks: map[string]fly.MachineCheck{
				"check1": {
					GracePeriod: &shortDuration,
					Interval:    &shortDuration,
				},
			},
		},
	}
	if metadata["fly_canary"] == "true" {
		created.Version = fmt.Sprintf("v%d", m.nextMachineID)
		created.InstanceID = created.Version
	}
	m.machines = append(m.machines, created)

	if m.launchSilentSuccessFailures > 0 {
		m.launchSilentSuccessFailures--
		created.Version = fmt.Sprintf("v%d", m.nextMachineID)
		created.Cordoned = builder.SkipServiceRegistration

		// Simulate a 408: the machine was committed on the mock side but the
		// caller sees a transient error. The idempotency lookup should find
		// this machine by its launch-id metadata on the next attempt.
		return nil, &flaps.FlapsError{
			OriginalError:      fmt.Errorf("upstream timeout after commit"),
			ResponseStatusCode: http.StatusRequestTimeout,
			ResponseBody:       []byte("upstream timeout after commit"),
		}
	}

	return created, nil
}

func (m *mockFlapsClient) List(ctx context.Context, appName, state string) ([]*fly.Machine, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.breakList {
		return nil, fmt.Errorf("failed to list machines")
	}

	if m.omitListedMachines {
		return nil, nil
	}

	// Defensive copy so callers holding the slice can't race with future
	// mutations under m.mu.
	out := make([]*fly.Machine, len(m.machines))
	copy(out, m.machines)

	return out, nil
}

func (m *mockFlapsClient) ListActive(ctx context.Context, appName string) ([]*fly.Machine, error) {
	return nil, fmt.Errorf("failed to list active machines")
}

func (m *mockFlapsClient) ListApps(ctx context.Context, req flaps.ListAppsRequest) ([]flaps.App, error) {
	return nil, fmt.Errorf("failed to list apps")
}

func (m *mockFlapsClient) ListCertificates(ctx context.Context, appName string, opts *flaps.ListCertificatesOpts) (*fly.ListCertificatesResponse, error) {
	return nil, fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) ListFlyAppsMachines(ctx context.Context, appName string) ([]*fly.Machine, *fly.Machine, error) {
	return nil, nil, fmt.Errorf("failed to list fly apps machines")
}

func (m *mockFlapsClient) ListManagedPostgresClusters(ctx context.Context, req flaps.ListManagedPostgresClustersRequest) ([]flaps.ManagedPostgresClusterSummary, error) {
	return nil, fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) ListManagedPostgresDatabases(ctx context.Context, id string) ([]flaps.ManagedPostgresDatabase, error) {
	return nil, fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) ListManagedPostgresUsers(ctx context.Context, id string) ([]flaps.ManagedPostgresUser, error) {
	return nil, fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) ListManagedPostgresUsersWithSupport(ctx context.Context, id string) (flaps.ManagedPostgresUserList, error) {
	return flaps.ManagedPostgresUserList{}, fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) ListManagedPostgresBackups(ctx context.Context, id string) ([]flaps.ManagedPostgresBackup, error) {
	return nil, fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) ListManagedPostgresExtensions(ctx context.Context, id, database string) ([]flaps.ManagedPostgresExtension, error) {
	return nil, fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) ListManagedPostgresPlans(ctx context.Context, orgSlug string) ([]flaps.ManagedPostgresPlan, error) {
	return nil, fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) ListManagedPostgresRoles(ctx context.Context, id string) (flaps.ManagedPostgresRoleList, error) {
	return flaps.ManagedPostgresRoleList{}, fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) ListManagedPostgresRoleMembers(ctx context.Context, id, role string) ([]flaps.ManagedPostgresRoleMember, error) {
	return nil, fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) CreateManagedPostgresRole(ctx context.Context, id, name string) (flaps.ManagedPostgresRole, error) {
	return flaps.ManagedPostgresRole{}, fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) DeleteManagedPostgresRole(ctx context.Context, id, role string) error {
	return fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) AddManagedPostgresRoleMember(ctx context.Context, id, role, member string) error {
	return fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) RemoveManagedPostgresRoleMember(ctx context.Context, id, role, member string) error {
	return fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) ListManagedPostgresAccess(ctx context.Context, id, grantee string) ([]flaps.ManagedPostgresAccess, error) {
	return nil, fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) SetManagedPostgresAccess(ctx context.Context, id string, req flaps.SetManagedPostgresAccessRequest) error {
	return fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) RemoveManagedPostgresAccess(ctx context.Context, id, grantee, database string, schema *string) error {
	return fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) ListAppSecrets(ctx context.Context, appName string, version *uint64, showSecrets bool) ([]fly.AppSecret, error) {
	return nil, fmt.Errorf("failed to list app secrets")
}

func (m *mockFlapsClient) ListSecretKeys(ctx context.Context, appName string, version *uint64) ([]fly.SecretKey, error) {
	return nil, fmt.Errorf("failed to list secret keys")
}

func (m *mockFlapsClient) NewRequest(ctx context.Context, method, path string, in any, headers map[string][]string) (*http.Request, error) {
	return nil, fmt.Errorf("failed to create request")
}

func (m *mockFlapsClient) RefreshLease(ctx context.Context, appName, machineID string, ttl *int, nonce string) (*fly.MachineLease, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.breakLease {
		return nil, fmt.Errorf("failed to acquire lease for %s", machineID)
	}

	if m.leases == nil {
		m.leases = make(map[string]struct{})
	}
	m.leases[machineID] = struct{}{}
	data := &fly.MachineLeaseData{Nonce: nonce}
	if ttl != nil {
		data.ExpiresAt = time.Now().Add(time.Duration(*ttl) * time.Second).Unix()
	}
	for _, created := range m.machines {
		if created != nil && created.ID == machineID {
			data.Version = created.Version
			break
		}
	}

	return &fly.MachineLease{Status: "success", Data: data}, nil
}

func (m *mockFlapsClient) ReleaseLease(ctx context.Context, appName, machineID, nonce string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	_, exists := m.leases[machineID]
	if !exists {
		return fmt.Errorf("failed to release lease for %s", machineID)
	}
	delete(m.leases, machineID)

	return nil
}

func (m *mockFlapsClient) RestoreManagedPostgresCluster(ctx context.Context, id string, req flaps.RestoreManagedPostgresClusterRequest) (flaps.ManagedPostgresCluster, error) {
	panic("not implemented")
}

func (m *mockFlapsClient) Restart(ctx context.Context, appName string, in fly.RestartMachineInput, nonce string) (err error) {
	return fmt.Errorf("failed to restart %s", in.ID)
}

func (m *mockFlapsClient) SetMetadata(ctx context.Context, appName, machineID, key, value string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.setMetadataTransientFailures > 0 {
		m.setMetadataTransientFailures--

		return &flaps.FlapsError{
			OriginalError:      fmt.Errorf("transient error setting metadata for %s", machineID),
			ResponseStatusCode: http.StatusRequestTimeout,
			ResponseBody:       []byte("transient upstream timeout"),
		}
	}

	if m.breakSetMetadata {
		return fmt.Errorf("failed to set metadata for %s", machineID)
	}

	return nil
}

func (m *mockFlapsClient) SetAppSecret(ctx context.Context, appName, name, value string) (*fly.SetAppSecretResp, error) {
	return nil, fmt.Errorf("failed to set app secret %s", name)
}

func (m *mockFlapsClient) SetSecretKey(ctx context.Context, appName, name, typ string, value []byte) (*fly.SetSecretKeyResp, error) {
	return nil, fmt.Errorf("failed to set secret key %s", name)
}

func (m *mockFlapsClient) Start(ctx context.Context, appName, machineID string, nonce string) (out *fly.MachineStartResponse, err error) {
	return nil, fmt.Errorf("failed to start %s", machineID)
}

func (m *mockFlapsClient) Stop(ctx context.Context, appName string, in fly.StopMachineInput, nonce string) (err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopped = append(m.stopped, in.ID)

	if m.stopTransientFailures > 0 {
		m.stopTransientFailures--

		return &flaps.FlapsError{
			OriginalError:      fmt.Errorf("transient error stopping %s", in.ID),
			ResponseStatusCode: http.StatusRequestTimeout,
			ResponseBody:       []byte("upstream timeout"),
		}
	}

	return nil
}

func (m *mockFlapsClient) Suspend(ctx context.Context, appName, machineID, nonce string) (err error) {
	return fmt.Errorf("failed to suspend %s", machineID)
}

func (m *mockFlapsClient) Uncordon(ctx context.Context, appName, machineID string, nonce string) (err error) {
	if m.breakUncordon {
		return fmt.Errorf("failed to uncordon %s", machineID)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.uncordonTransientFailures > 0 {
		m.uncordonTransientFailures--

		return fmt.Errorf("transient error uncordoning %s", machineID)
	}

	return nil
}

func (m *mockFlapsClient) Update(ctx context.Context, appName string, builder fly.LaunchMachineInput, nonce string) (out *fly.Machine, err error) {
	if m.checkRequest != nil {
		m.checkRequest(ctx)
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	m.updateCalls++

	if m.updateTransientFailures > 0 {
		m.updateTransientFailures--

		return nil, &flaps.FlapsError{
			OriginalError:      fmt.Errorf("transient error updating %s", builder.ID),
			ResponseStatusCode: http.StatusRequestTimeout,
			ResponseBody:       []byte("upstream timeout"),
		}
	}

	return &fly.Machine{ID: builder.ID, Config: builder.Config}, nil
}

func (m *mockFlapsClient) UpdateAppSecrets(ctx context.Context, appName string, values map[string]*string) (*fly.UpdateAppSecretsResp, error) {
	return nil, fmt.Errorf("failed to update app secret %v", values)
}

func (m *mockFlapsClient) UpdateManagedPostgresMaintenanceWindow(ctx context.Context, id string, req flaps.UpdateManagedPostgresMaintenanceWindowRequest) (*flaps.ManagedPostgresMaintenanceWindow, error) {
	return nil, fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) UpdateManagedPostgresUserRole(ctx context.Context, id, username string, req flaps.UpdateManagedPostgresUserRoleRequest) error {
	return fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) RotateManagedPostgresUserPassword(ctx context.Context, id, username string, req flaps.RotateManagedPostgresUserPasswordRequest) (flaps.ManagedPostgresUserCredentials, error) {
	return flaps.ManagedPostgresUserCredentials{}, fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) SetManagedPostgresUserDatabases(ctx context.Context, id, username string, req flaps.SetManagedPostgresUserDatabasesRequest) error {
	return fmt.Errorf("not implemented")
}

func (m *mockFlapsClient) UpdateVolume(ctx context.Context, appName, volumeId string, req fly.UpdateVolumeRequest) (*fly.Volume, error) {
	return nil, fmt.Errorf("failed to update volume %s", volumeId)
}

func (m *mockFlapsClient) Wait(ctx context.Context, appName string, machineID string, waitOpts ...flaps.WaitOption) (err error) {
	if m.breakWait {
		return fmt.Errorf("failed to wait for %s", machineID)
	}

	return nil
}

func (m *mockFlapsClient) WaitForApp(ctx context.Context, name string) error {
	return fmt.Errorf("failed to wait for app %s", name)
}

func (m *mockFlapsClient) UpdateCertificate(ctx context.Context, appName, hostname string, req fly.UpdateCertificateRequest) (*fly.CertificateDetailResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
