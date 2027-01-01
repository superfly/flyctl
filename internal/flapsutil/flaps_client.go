package flapsutil

import (
	"context"
	"net/http"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
)

var _ FlapsClient = (*flaps.Client)(nil)

type FlapsClient interface {
	AcquireLease(ctx context.Context, appName, machineID string, ttl *int) (*fly.MachineLease, error)
	AppNameAvailable(ctx context.Context, name string) (bool, error)
	AssignIP(ctx context.Context, appName string, req flaps.AssignIPRequest) (res *flaps.AssignIPResponse, err error)
	CheckCertificate(ctx context.Context, appName, hostname string) (*fly.CertificateDetailResponse, error)
	Cordon(ctx context.Context, appName, machineID string, nonce string) (err error)
	CreateApp(ctx context.Context, req flaps.CreateAppRequest) (*flaps.App, error)
	CreateACMECertificate(ctx context.Context, appName string, req fly.CreateCertificateRequest) (*fly.CertificateDetailResponse, error)
	CreateManagedPostgresCluster(ctx context.Context, req flaps.CreateManagedPostgresClusterRequest) (flaps.ManagedPostgresCluster, error)
	CreateManagedPostgresDatabase(ctx context.Context, id string, req flaps.CreateManagedPostgresDatabaseRequest) (flaps.ManagedPostgresDatabase, error)
	CreateManagedPostgresUser(ctx context.Context, id string, req flaps.CreateManagedPostgresUserRequest) (flaps.ManagedPostgresUser, error)
	CreateManagedPostgresBackup(ctx context.Context, id string, req flaps.CreateManagedPostgresBackupRequest) error
	CreateManagedPostgresAttachment(ctx context.Context, id string, req flaps.CreateManagedPostgresAttachmentRequest) (flaps.ManagedPostgresAttachment, error)
	EnableManagedPostgresExtension(ctx context.Context, id, database string, req flaps.EnableManagedPostgresExtensionRequest) error
	CreateVolume(ctx context.Context, appName string, req fly.CreateVolumeRequest) (*fly.Volume, error)
	CreateVolumeSnapshot(ctx context.Context, appName, volumeId string) error
	DeleteApp(ctx context.Context, name string) error
	DeleteACMECertificate(ctx context.Context, appName, hostname string) error
	DeleteCertificate(ctx context.Context, appName, hostname string) error
	DeleteCustomCertificate(ctx context.Context, appName, hostname string) error
	DeleteManagedPostgresAttachment(ctx context.Context, id, appName string) error
	DeleteManagedPostgresCluster(ctx context.Context, id string) error
	DeleteManagedPostgresUser(ctx context.Context, id, username string) error
	DisableManagedPostgresExtension(ctx context.Context, id, database, name string, force bool) error
	DeleteMetadata(ctx context.Context, appName, machineID, key string) error
	DeleteAppSecret(ctx context.Context, appName, name string) (*fly.DeleteAppSecretResp, error)
	DeleteIPAssignment(ctx context.Context, appName, ip string) (err error)
	DeleteSecretKey(ctx context.Context, appName, name string) error
	DeleteVolume(ctx context.Context, appName, volumeId string) (*fly.Volume, error)
	Destroy(ctx context.Context, appName string, input fly.RemoveMachineInput, nonce string) (err error)
	Exec(ctx context.Context, appName, machineID string, in *fly.MachineExecRequest) (*fly.MachineExecResponse, error)
	ExtendVolume(ctx context.Context, appName, volumeId string, size_gb int) (*fly.Volume, bool, error)
	FindLease(ctx context.Context, appName, machineID string) (*fly.MachineLease, error)
	ForkManagedPostgresCluster(ctx context.Context, id string, req flaps.ForkManagedPostgresClusterRequest) (flaps.ManagedPostgresCluster, error)
	GenerateSecretKey(ctx context.Context, appName, name string, typ string) (*fly.SetSecretKeyResp, error)
	Get(ctx context.Context, appName, machineID string) (*fly.Machine, error)
	GetApp(ctx context.Context, name string) (app *flaps.App, err error)
	GetAllVolumes(ctx context.Context, appName string) ([]fly.Volume, error)
	GetCertificate(ctx context.Context, appName, hostname string) (*fly.CertificateDetailResponse, error)
	GetIPAssignments(ctx context.Context, appName string) (res *flaps.ListIPAssignmentsResponse, err error)
	GetManagedPostgresCluster(ctx context.Context, id string) (flaps.ManagedPostgresCluster, error)
	GetManagedPostgresMaintenanceWindow(ctx context.Context, id string) (*flaps.ManagedPostgresMaintenanceWindow, error)
	GetManagedPostgresUserCredentials(ctx context.Context, id, username string) (flaps.ManagedPostgresUserCredentials, error)
	GetMachineVersion(ctx context.Context, appName, machineID, version string, out any) error
	GetMany(ctx context.Context, appName string, machineIDs []string) ([]*fly.Machine, error)
	GetMetadata(ctx context.Context, appName, machineID string) (map[string]string, error)
	GetPlacements(ctx context.Context, req *flaps.GetPlacementsRequest) ([]flaps.RegionPlacement, error)
	GetProcesses(ctx context.Context, appName, machineID string) (fly.MachinePsResponse, error)
	GetRegions(ctx context.Context) (*flaps.RegionData, error)
	GetVolume(ctx context.Context, appName, volumeId string) (*fly.Volume, error)
	GetVolumeSnapshots(ctx context.Context, appName, volumeId string) ([]fly.VolumeSnapshot, error)
	GetVolumes(ctx context.Context, appName string) ([]fly.Volume, error)
	CreateCustomCertificate(ctx context.Context, appName string, req fly.ImportCertificateRequest) (*fly.CertificateDetailResponse, error)
	Kill(ctx context.Context, appName, machineID string) (err error)
	Launch(ctx context.Context, appName string, builder fly.LaunchMachineInput) (out *fly.Machine, err error)
	List(ctx context.Context, appName, state string) ([]*fly.Machine, error)
	ListActive(ctx context.Context, appName string) ([]*fly.Machine, error)
	ListApps(ctx context.Context, req flaps.ListAppsRequest) ([]flaps.App, error)
	ListAppSecrets(ctx context.Context, appName string, version *uint64, showSecrets bool) ([]fly.AppSecret, error)
	ListCertificates(ctx context.Context, appName string, opts *flaps.ListCertificatesOpts) (*fly.ListCertificatesResponse, error)
	ListFlyAppsMachines(ctx context.Context, appName string) ([]*fly.Machine, *fly.Machine, error)
	ListManagedPostgresClusters(ctx context.Context, req flaps.ListManagedPostgresClustersRequest) ([]flaps.ManagedPostgresClusterSummary, error)
	ListManagedPostgresDatabases(ctx context.Context, id string) ([]flaps.ManagedPostgresDatabase, error)
	ListManagedPostgresUsers(ctx context.Context, id string) ([]flaps.ManagedPostgresUser, error)
	ListManagedPostgresUsersWithSupport(ctx context.Context, id string) (flaps.ManagedPostgresUserList, error)
	ListManagedPostgresBackups(ctx context.Context, id string) ([]flaps.ManagedPostgresBackup, error)
	ListManagedPostgresExtensions(ctx context.Context, id, database string) ([]flaps.ManagedPostgresExtension, error)
	ListManagedPostgresPlans(ctx context.Context, orgSlug string) ([]flaps.ManagedPostgresPlan, error)
	ListManagedPostgresRoles(ctx context.Context, id string) (flaps.ManagedPostgresRoleList, error)
	ListManagedPostgresRoleMembers(ctx context.Context, id, role string) ([]flaps.ManagedPostgresRoleMember, error)
	CreateManagedPostgresRole(ctx context.Context, id, name string) (flaps.ManagedPostgresRole, error)
	DeleteManagedPostgresRole(ctx context.Context, id, role string) error
	AddManagedPostgresRoleMember(ctx context.Context, id, role, member string) error
	RemoveManagedPostgresRoleMember(ctx context.Context, id, role, member string) error
	ListManagedPostgresAccess(ctx context.Context, id, grantee string) ([]flaps.ManagedPostgresAccess, error)
	SetManagedPostgresAccess(ctx context.Context, id string, req flaps.SetManagedPostgresAccessRequest) error
	RemoveManagedPostgresAccess(ctx context.Context, id, grantee, database string, schema *string) error
	ListSecretKeys(ctx context.Context, appName string, version *uint64) ([]fly.SecretKey, error)
	NewRequest(ctx context.Context, method, path string, in any, headers map[string][]string) (*http.Request, error)
	RefreshLease(ctx context.Context, appName, machineID string, ttl *int, nonce string) (*fly.MachineLease, error)
	ReleaseLease(ctx context.Context, appName, machineID, nonce string) error
	RestoreManagedPostgresCluster(ctx context.Context, id string, req flaps.RestoreManagedPostgresClusterRequest) (flaps.ManagedPostgresCluster, error)
	Restart(ctx context.Context, appName string, in fly.RestartMachineInput, nonce string) (err error)
	SetAppSecret(ctx context.Context, appName, name string, value string) (*fly.SetAppSecretResp, error)
	SetSecretKey(ctx context.Context, appName, name string, typ string, value []byte) (*fly.SetSecretKeyResp, error)
	SetMetadata(ctx context.Context, appName, machineID, key, value string) error
	Start(ctx context.Context, appName, machineID string, nonce string) (out *fly.MachineStartResponse, err error)
	Stop(ctx context.Context, appName string, in fly.StopMachineInput, nonce string) (err error)
	Suspend(ctx context.Context, appName, machineID, nonce string) error
	Uncordon(ctx context.Context, appName, machineID string, nonce string) (err error)
	Update(ctx context.Context, appName string, builder fly.LaunchMachineInput, nonce string) (out *fly.Machine, err error)
	UpdateAppSecrets(ctx context.Context, appName string, values map[string]*string) (*fly.UpdateAppSecretsResp, error)
	UpdateCertificate(ctx context.Context, appName, hostname string, req fly.UpdateCertificateRequest) (*fly.CertificateDetailResponse, error)
	UpdateManagedPostgresMaintenanceWindow(ctx context.Context, id string, req flaps.UpdateManagedPostgresMaintenanceWindowRequest) (*flaps.ManagedPostgresMaintenanceWindow, error)
	UpdateManagedPostgresUserRole(ctx context.Context, id, username string, req flaps.UpdateManagedPostgresUserRoleRequest) error
	RotateManagedPostgresUserPassword(ctx context.Context, id, username string, req flaps.RotateManagedPostgresUserPasswordRequest) (flaps.ManagedPostgresUserCredentials, error)
	SetManagedPostgresUserDatabases(ctx context.Context, id, username string, req flaps.SetManagedPostgresUserDatabasesRequest) error
	UpdateVolume(ctx context.Context, appName, volumeId string, req fly.UpdateVolumeRequest) (*fly.Volume, error)
	Wait(ctx context.Context, appName string, machineID string, waitOpts ...flaps.WaitOption) (err error)
	WaitForApp(ctx context.Context, name string) error
}

type contextKey struct{}

var clientContextKey = &contextKey{}

// NewContext derives a context that carries c from ctx.
func NewContextWithClient(ctx context.Context, c FlapsClient) context.Context {
	return context.WithValue(ctx, clientContextKey, c)
}

// ClientFromContext returns the client ctx carries.
func ClientFromContext(ctx context.Context) FlapsClient {
	c, _ := ctx.Value(clientContextKey).(FlapsClient)

	return c
}
