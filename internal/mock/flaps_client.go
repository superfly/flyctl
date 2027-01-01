package mock

import (
	"context"
	"net/http"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flapsutil"
)

var _ flapsutil.FlapsClient = (*FlapsClient)(nil)

type FlapsClient struct {
	AcquireLeaseFunc                           func(ctx context.Context, appName, machineID string, ttl *int) (*fly.MachineLease, error)
	AppNameAvailableFunc                       func(ctx context.Context, name string) (bool, error)
	AssignIPFunc                               func(ctx context.Context, appName string, req flaps.AssignIPRequest) (res *flaps.AssignIPResponse, err error)
	CheckCertificateFunc                       func(ctx context.Context, appName, hostname string) (*fly.CertificateDetailResponse, error)
	CordonFunc                                 func(ctx context.Context, appName, machineID string, nonce string) (err error)
	CreateAppFunc                              func(ctx context.Context, req flaps.CreateAppRequest) (*flaps.App, error)
	CreateACMECertificateFunc                  func(ctx context.Context, appName string, req fly.CreateCertificateRequest) (*fly.CertificateDetailResponse, error)
	CreateManagedPostgresClusterFunc           func(ctx context.Context, req flaps.CreateManagedPostgresClusterRequest) (flaps.ManagedPostgresCluster, error)
	CreateManagedPostgresDatabaseFunc          func(ctx context.Context, id string, req flaps.CreateManagedPostgresDatabaseRequest) (flaps.ManagedPostgresDatabase, error)
	CreateManagedPostgresUserFunc              func(ctx context.Context, id string, req flaps.CreateManagedPostgresUserRequest) (flaps.ManagedPostgresUser, error)
	CreateManagedPostgresBackupFunc            func(ctx context.Context, id string, req flaps.CreateManagedPostgresBackupRequest) error
	CreateManagedPostgresAttachmentFunc        func(ctx context.Context, id string, req flaps.CreateManagedPostgresAttachmentRequest) (flaps.ManagedPostgresAttachment, error)
	EnableManagedPostgresExtensionFunc         func(ctx context.Context, id, database string, req flaps.EnableManagedPostgresExtensionRequest) error
	CreateVolumeFunc                           func(ctx context.Context, appName string, req fly.CreateVolumeRequest) (*fly.Volume, error)
	CreateVolumeSnapshotFunc                   func(ctx context.Context, appName, volumeId string) error
	DeleteAppFunc                              func(ctx context.Context, name string) error
	DeleteACMECertificateFunc                  func(ctx context.Context, appName, hostname string) error
	DeleteCertificateFunc                      func(ctx context.Context, appName, hostname string) error
	DeleteCustomCertificateFunc                func(ctx context.Context, appName, hostname string) error
	DeleteManagedPostgresAttachmentFunc        func(ctx context.Context, id, appName string) error
	DeleteManagedPostgresClusterFunc           func(ctx context.Context, id string) error
	DeleteManagedPostgresUserFunc              func(ctx context.Context, id, username string) error
	DisableManagedPostgresExtensionFunc        func(ctx context.Context, id, database, name string, force bool) error
	DeleteMetadataFunc                         func(ctx context.Context, appName, machineID, key string) error
	DeleteAppSecretFunc                        func(ctx context.Context, appName, name string) (*fly.DeleteAppSecretResp, error)
	DeleteIPAssignmentFunc                     func(ctx context.Context, appName, ip string) (err error)
	DeleteSecretKeyFunc                        func(ctx context.Context, appName, name string) error
	DeleteVolumeFunc                           func(ctx context.Context, appName, volumeId string) (*fly.Volume, error)
	DestroyFunc                                func(ctx context.Context, appName string, input fly.RemoveMachineInput, nonce string) (err error)
	ExecFunc                                   func(ctx context.Context, appName, machineID string, in *fly.MachineExecRequest) (*fly.MachineExecResponse, error)
	ExtendVolumeFunc                           func(ctx context.Context, appName, volumeId string, size_gb int) (*fly.Volume, bool, error)
	FindLeaseFunc                              func(ctx context.Context, appName, machineID string) (*fly.MachineLease, error)
	ForkManagedPostgresClusterFunc             func(ctx context.Context, id string, req flaps.ForkManagedPostgresClusterRequest) (flaps.ManagedPostgresCluster, error)
	GenerateSecretKeyFunc                      func(ctx context.Context, appName, name string, typ string) (*fly.SetSecretKeyResp, error)
	GetFunc                                    func(ctx context.Context, appName, machineID string) (*fly.Machine, error)
	GetAppFunc                                 func(ctx context.Context, name string) (app *flaps.App, err error)
	GetAllVolumesFunc                          func(ctx context.Context, appName string) ([]fly.Volume, error)
	GetCertificateFunc                         func(ctx context.Context, appName, hostname string) (*fly.CertificateDetailResponse, error)
	GetIPAssignmentsFunc                       func(ctx context.Context, appName string) (res *flaps.ListIPAssignmentsResponse, err error)
	GetManagedPostgresClusterFunc              func(ctx context.Context, id string) (flaps.ManagedPostgresCluster, error)
	GetManagedPostgresMaintenanceWindowFunc    func(ctx context.Context, id string) (*flaps.ManagedPostgresMaintenanceWindow, error)
	GetManagedPostgresUserCredentialsFunc      func(ctx context.Context, id, username string) (flaps.ManagedPostgresUserCredentials, error)
	GetMachineVersionFunc                      func(ctx context.Context, appName, machineID, version string, out any) error
	GetManyFunc                                func(ctx context.Context, appName string, machineIDs []string) ([]*fly.Machine, error)
	GetMetadataFunc                            func(ctx context.Context, appName, machineID string) (map[string]string, error)
	GetPlacementsFunc                          func(ctx context.Context, req *flaps.GetPlacementsRequest) ([]flaps.RegionPlacement, error)
	GetProcessesFunc                           func(ctx context.Context, appName, machineID string) (fly.MachinePsResponse, error)
	GetRegionsFunc                             func(ctx context.Context) (*flaps.RegionData, error)
	GetVolumeFunc                              func(ctx context.Context, appName, volumeId string) (*fly.Volume, error)
	GetVolumeSnapshotsFunc                     func(ctx context.Context, appName, volumeId string) ([]fly.VolumeSnapshot, error)
	GetVolumesFunc                             func(ctx context.Context, appName string) ([]fly.Volume, error)
	CreateCustomCertificateFunc                func(ctx context.Context, appName string, req fly.ImportCertificateRequest) (*fly.CertificateDetailResponse, error)
	KillFunc                                   func(ctx context.Context, appName, machineID string) (err error)
	LaunchFunc                                 func(ctx context.Context, appName string, builder fly.LaunchMachineInput) (out *fly.Machine, err error)
	ListFunc                                   func(ctx context.Context, appName, state string) ([]*fly.Machine, error)
	ListActiveFunc                             func(ctx context.Context, appName string) ([]*fly.Machine, error)
	ListAppsFunc                               func(ctx context.Context, req flaps.ListAppsRequest) ([]flaps.App, error)
	ListAppSecretsFunc                         func(ctx context.Context, appName string, version *uint64, showSecrets bool) ([]fly.AppSecret, error)
	ListCertificatesFunc                       func(ctx context.Context, appName string, opts *flaps.ListCertificatesOpts) (*fly.ListCertificatesResponse, error)
	ListFlyAppsMachinesFunc                    func(ctx context.Context, appName string) ([]*fly.Machine, *fly.Machine, error)
	ListManagedPostgresClustersFunc            func(ctx context.Context, req flaps.ListManagedPostgresClustersRequest) ([]flaps.ManagedPostgresClusterSummary, error)
	ListManagedPostgresDatabasesFunc           func(ctx context.Context, id string) ([]flaps.ManagedPostgresDatabase, error)
	ListManagedPostgresUsersFunc               func(ctx context.Context, id string) ([]flaps.ManagedPostgresUser, error)
	ListManagedPostgresUsersWithSupportFunc    func(ctx context.Context, id string) (flaps.ManagedPostgresUserList, error)
	ListManagedPostgresBackupsFunc             func(ctx context.Context, id string) ([]flaps.ManagedPostgresBackup, error)
	ListManagedPostgresExtensionsFunc          func(ctx context.Context, id, database string) ([]flaps.ManagedPostgresExtension, error)
	ListManagedPostgresPlansFunc               func(ctx context.Context, orgSlug string) ([]flaps.ManagedPostgresPlan, error)
	ListManagedPostgresRolesFunc               func(ctx context.Context, id string) (flaps.ManagedPostgresRoleList, error)
	ListManagedPostgresRoleMembersFunc         func(ctx context.Context, id, role string) ([]flaps.ManagedPostgresRoleMember, error)
	CreateManagedPostgresRoleFunc              func(ctx context.Context, id, name string) (flaps.ManagedPostgresRole, error)
	DeleteManagedPostgresRoleFunc              func(ctx context.Context, id, role string) error
	AddManagedPostgresRoleMemberFunc           func(ctx context.Context, id, role, member string) error
	RemoveManagedPostgresRoleMemberFunc        func(ctx context.Context, id, role, member string) error
	ListManagedPostgresAccessFunc              func(ctx context.Context, id, grantee string) ([]flaps.ManagedPostgresAccess, error)
	SetManagedPostgresAccessFunc               func(ctx context.Context, id string, req flaps.SetManagedPostgresAccessRequest) error
	RemoveManagedPostgresAccessFunc            func(ctx context.Context, id, grantee, database string, schema *string) error
	ListSecretKeysFunc                         func(ctx context.Context, appName string, version *uint64) ([]fly.SecretKey, error)
	NewRequestFunc                             func(ctx context.Context, method, path string, in any, headers map[string][]string) (*http.Request, error)
	RefreshLeaseFunc                           func(ctx context.Context, appName, machineID string, ttl *int, nonce string) (*fly.MachineLease, error)
	ReleaseLeaseFunc                           func(ctx context.Context, appName, machineID, nonce string) error
	RestoreManagedPostgresClusterFunc          func(ctx context.Context, id string, req flaps.RestoreManagedPostgresClusterRequest) (flaps.ManagedPostgresCluster, error)
	RestartFunc                                func(ctx context.Context, appName string, in fly.RestartMachineInput, nonce string) (err error)
	SetMetadataFunc                            func(ctx context.Context, appName, machineID, key, value string) error
	SetAppSecretFunc                           func(ctx context.Context, appName, name string, value string) (*fly.SetAppSecretResp, error)
	SetSecretKeyFunc                           func(ctx context.Context, appName, name string, typ string, value []byte) (*fly.SetSecretKeyResp, error)
	StartFunc                                  func(ctx context.Context, appName, machineID string, nonce string) (out *fly.MachineStartResponse, err error)
	StopFunc                                   func(ctx context.Context, appName string, in fly.StopMachineInput, nonce string) (err error)
	SuspendFunc                                func(ctx context.Context, appName, machineID, nonce string) error
	UncordonFunc                               func(ctx context.Context, appName, machineID string, nonce string) (err error)
	UpdateCertificateFunc                      func(ctx context.Context, appName, hostname string, req fly.UpdateCertificateRequest) (*fly.CertificateDetailResponse, error)
	UpdateFunc                                 func(ctx context.Context, appName string, builder fly.LaunchMachineInput, nonce string) (out *fly.Machine, err error)
	UpdateAppSecretsFunc                       func(ctx context.Context, appName string, values map[string]*string) (*fly.UpdateAppSecretsResp, error)
	UpdateManagedPostgresMaintenanceWindowFunc func(ctx context.Context, id string, req flaps.UpdateManagedPostgresMaintenanceWindowRequest) (*flaps.ManagedPostgresMaintenanceWindow, error)
	UpdateManagedPostgresUserRoleFunc          func(ctx context.Context, id, username string, req flaps.UpdateManagedPostgresUserRoleRequest) error
	RotateManagedPostgresUserPasswordFunc      func(ctx context.Context, id, username string, req flaps.RotateManagedPostgresUserPasswordRequest) (flaps.ManagedPostgresUserCredentials, error)
	SetManagedPostgresUserDatabasesFunc        func(ctx context.Context, id, username string, req flaps.SetManagedPostgresUserDatabasesRequest) error
	UpdateVolumeFunc                           func(ctx context.Context, appName, volumeId string, req fly.UpdateVolumeRequest) (*fly.Volume, error)
	WaitFunc                                   func(ctx context.Context, appName string, machineID string, waitOpts ...flaps.WaitOption) (err error)
	WaitForAppFunc                             func(ctx context.Context, name string) error
}

func (m *FlapsClient) AcquireLease(ctx context.Context, appName, machineID string, ttl *int) (*fly.MachineLease, error) {
	return m.AcquireLeaseFunc(ctx, appName, machineID, ttl)
}

func (m *FlapsClient) AppNameAvailable(ctx context.Context, name string) (bool, error) {
	return m.AppNameAvailableFunc(ctx, name)
}

func (m *FlapsClient) AssignIP(ctx context.Context, appName string, req flaps.AssignIPRequest) (res *flaps.AssignIPResponse, err error) {
	return m.AssignIPFunc(ctx, appName, req)
}

func (m *FlapsClient) CheckCertificate(ctx context.Context, appName, hostname string) (*fly.CertificateDetailResponse, error) {
	return m.CheckCertificateFunc(ctx, appName, hostname)
}

func (m *FlapsClient) Cordon(ctx context.Context, appName, machineID string, nonce string) (err error) {
	return m.CordonFunc(ctx, appName, machineID, nonce)
}

func (m *FlapsClient) CreateApp(ctx context.Context, req flaps.CreateAppRequest) (*flaps.App, error) {
	return m.CreateAppFunc(ctx, req)
}

func (m *FlapsClient) CreateACMECertificate(ctx context.Context, appName string, req fly.CreateCertificateRequest) (*fly.CertificateDetailResponse, error) {
	return m.CreateACMECertificateFunc(ctx, appName, req)
}

func (m *FlapsClient) CreateManagedPostgresCluster(ctx context.Context, req flaps.CreateManagedPostgresClusterRequest) (flaps.ManagedPostgresCluster, error) {
	return m.CreateManagedPostgresClusterFunc(ctx, req)
}

func (m *FlapsClient) CreateManagedPostgresDatabase(ctx context.Context, id string, req flaps.CreateManagedPostgresDatabaseRequest) (flaps.ManagedPostgresDatabase, error) {
	return m.CreateManagedPostgresDatabaseFunc(ctx, id, req)
}

func (m *FlapsClient) CreateManagedPostgresUser(ctx context.Context, id string, req flaps.CreateManagedPostgresUserRequest) (flaps.ManagedPostgresUser, error) {
	return m.CreateManagedPostgresUserFunc(ctx, id, req)
}

func (m *FlapsClient) CreateManagedPostgresBackup(ctx context.Context, id string, req flaps.CreateManagedPostgresBackupRequest) error {
	return m.CreateManagedPostgresBackupFunc(ctx, id, req)
}

func (m *FlapsClient) CreateManagedPostgresAttachment(ctx context.Context, id string, req flaps.CreateManagedPostgresAttachmentRequest) (flaps.ManagedPostgresAttachment, error) {
	return m.CreateManagedPostgresAttachmentFunc(ctx, id, req)
}

func (m *FlapsClient) EnableManagedPostgresExtension(ctx context.Context, id, database string, req flaps.EnableManagedPostgresExtensionRequest) error {
	return m.EnableManagedPostgresExtensionFunc(ctx, id, database, req)
}

func (m *FlapsClient) CreateVolume(ctx context.Context, appName string, req fly.CreateVolumeRequest) (*fly.Volume, error) {
	return m.CreateVolumeFunc(ctx, appName, req)
}

func (m *FlapsClient) CreateVolumeSnapshot(ctx context.Context, appName, volumeId string) error {
	return m.CreateVolumeSnapshotFunc(ctx, appName, volumeId)
}

func (m *FlapsClient) DeleteApp(ctx context.Context, name string) error {
	if m.DeleteAppFunc == nil {
		return nil
	}

	return m.DeleteAppFunc(ctx, name)
}

func (m *FlapsClient) DeleteACMECertificate(ctx context.Context, appName, hostname string) error {
	return m.DeleteACMECertificateFunc(ctx, appName, hostname)
}

func (m *FlapsClient) DeleteCertificate(ctx context.Context, appName, hostname string) error {
	return m.DeleteCertificateFunc(ctx, appName, hostname)
}

func (m *FlapsClient) DeleteCustomCertificate(ctx context.Context, appName, hostname string) error {
	return m.DeleteCustomCertificateFunc(ctx, appName, hostname)
}

func (m *FlapsClient) DeleteManagedPostgresAttachment(ctx context.Context, id, appName string) error {
	return m.DeleteManagedPostgresAttachmentFunc(ctx, id, appName)
}

func (m *FlapsClient) DeleteManagedPostgresCluster(ctx context.Context, id string) error {
	return m.DeleteManagedPostgresClusterFunc(ctx, id)
}

func (m *FlapsClient) DeleteManagedPostgresUser(ctx context.Context, id, username string) error {
	return m.DeleteManagedPostgresUserFunc(ctx, id, username)
}

func (m *FlapsClient) DisableManagedPostgresExtension(ctx context.Context, id, database, name string, force bool) error {
	return m.DisableManagedPostgresExtensionFunc(ctx, id, database, name, force)
}

func (m *FlapsClient) DeleteMetadata(ctx context.Context, appName, machineID, key string) error {
	return m.DeleteMetadataFunc(ctx, appName, machineID, key)
}

func (m *FlapsClient) DeleteAppSecret(ctx context.Context, appName, name string) (*fly.DeleteAppSecretResp, error) {
	return m.DeleteAppSecretFunc(ctx, appName, name)
}

func (m *FlapsClient) DeleteIPAssignment(ctx context.Context, appName, ip string) (err error) {
	return m.DeleteIPAssignmentFunc(ctx, appName, ip)
}

func (m *FlapsClient) DeleteSecretKey(ctx context.Context, appName, name string) error {
	return m.DeleteSecretKeyFunc(ctx, appName, name)
}

func (m *FlapsClient) DeleteVolume(ctx context.Context, appName, volumeId string) (*fly.Volume, error) {
	return m.DeleteVolumeFunc(ctx, appName, volumeId)
}

func (m *FlapsClient) Destroy(ctx context.Context, appName string, input fly.RemoveMachineInput, nonce string) (err error) {
	return m.DestroyFunc(ctx, appName, input, nonce)
}

func (m *FlapsClient) Exec(ctx context.Context, appName, machineID string, in *fly.MachineExecRequest) (*fly.MachineExecResponse, error) {
	return m.ExecFunc(ctx, appName, machineID, in)
}

func (m *FlapsClient) ExtendVolume(ctx context.Context, appName, volumeId string, size_gb int) (*fly.Volume, bool, error) {
	return m.ExtendVolumeFunc(ctx, appName, volumeId, size_gb)
}

func (m *FlapsClient) FindLease(ctx context.Context, appName, machineID string) (*fly.MachineLease, error) {
	return m.FindLeaseFunc(ctx, appName, machineID)
}

func (m *FlapsClient) ForkManagedPostgresCluster(ctx context.Context, id string, req flaps.ForkManagedPostgresClusterRequest) (flaps.ManagedPostgresCluster, error) {
	return m.ForkManagedPostgresClusterFunc(ctx, id, req)
}

func (m *FlapsClient) GenerateSecretKey(ctx context.Context, appName, name string, typ string) (*fly.SetSecretKeyResp, error) {
	return m.GenerateSecretKeyFunc(ctx, appName, name, typ)
}

func (m *FlapsClient) Get(ctx context.Context, appName, machineID string) (*fly.Machine, error) {
	return m.GetFunc(ctx, appName, machineID)
}

func (m *FlapsClient) GetApp(ctx context.Context, name string) (app *flaps.App, err error) {
	return m.GetAppFunc(ctx, name)
}

func (m *FlapsClient) GetAllVolumes(ctx context.Context, appName string) ([]fly.Volume, error) {
	return m.GetAllVolumesFunc(ctx, appName)
}

func (m *FlapsClient) GetCertificate(ctx context.Context, appName, hostname string) (*fly.CertificateDetailResponse, error) {
	return m.GetCertificateFunc(ctx, appName, hostname)
}

func (m *FlapsClient) GetIPAssignments(ctx context.Context, appName string) (res *flaps.ListIPAssignmentsResponse, err error) {
	return m.GetIPAssignmentsFunc(ctx, appName)
}

func (m *FlapsClient) GetManagedPostgresCluster(ctx context.Context, id string) (flaps.ManagedPostgresCluster, error) {
	return m.GetManagedPostgresClusterFunc(ctx, id)
}

func (m *FlapsClient) GetManagedPostgresMaintenanceWindow(ctx context.Context, id string) (*flaps.ManagedPostgresMaintenanceWindow, error) {
	return m.GetManagedPostgresMaintenanceWindowFunc(ctx, id)
}

func (m *FlapsClient) GetManagedPostgresUserCredentials(ctx context.Context, id, username string) (flaps.ManagedPostgresUserCredentials, error) {
	return m.GetManagedPostgresUserCredentialsFunc(ctx, id, username)
}

func (m *FlapsClient) GetMachineVersion(ctx context.Context, appName, machineID, version string, out any) error {
	return m.GetMachineVersionFunc(ctx, appName, machineID, version, out)
}

func (m *FlapsClient) GetMany(ctx context.Context, appName string, machineIDs []string) ([]*fly.Machine, error) {
	return m.GetManyFunc(ctx, appName, machineIDs)
}

func (m *FlapsClient) GetMetadata(ctx context.Context, appName, machineID string) (map[string]string, error) {
	return m.GetMetadataFunc(ctx, appName, machineID)
}

func (m *FlapsClient) GetPlacements(ctx context.Context, req *flaps.GetPlacementsRequest) ([]flaps.RegionPlacement, error) {
	return m.GetPlacementsFunc(ctx, req)
}

func (m *FlapsClient) GetProcesses(ctx context.Context, appName, machineID string) (fly.MachinePsResponse, error) {
	return m.GetProcessesFunc(ctx, appName, machineID)
}

func (m *FlapsClient) GetRegions(ctx context.Context) (*flaps.RegionData, error) {
	return m.GetRegionsFunc(ctx)
}

func (m *FlapsClient) GetVolume(ctx context.Context, appName, volumeId string) (*fly.Volume, error) {
	return m.GetVolumeFunc(ctx, appName, volumeId)
}

func (m *FlapsClient) GetVolumeSnapshots(ctx context.Context, appName, volumeId string) ([]fly.VolumeSnapshot, error) {
	return m.GetVolumeSnapshotsFunc(ctx, appName, volumeId)
}

func (m *FlapsClient) GetVolumes(ctx context.Context, appName string) ([]fly.Volume, error) {
	return m.GetVolumesFunc(ctx, appName)
}

func (m *FlapsClient) CreateCustomCertificate(ctx context.Context, appName string, req fly.ImportCertificateRequest) (*fly.CertificateDetailResponse, error) {
	return m.CreateCustomCertificateFunc(ctx, appName, req)
}

func (m *FlapsClient) Kill(ctx context.Context, appName, machineID string) (err error) {
	return m.KillFunc(ctx, appName, machineID)
}

func (m *FlapsClient) Launch(ctx context.Context, appName string, builder fly.LaunchMachineInput) (out *fly.Machine, err error) {
	return m.LaunchFunc(ctx, appName, builder)
}

func (m *FlapsClient) List(ctx context.Context, appName, state string) ([]*fly.Machine, error) {
	return m.ListFunc(ctx, appName, state)
}

func (m *FlapsClient) ListActive(ctx context.Context, appName string) ([]*fly.Machine, error) {
	return m.ListActiveFunc(ctx, appName)
}

func (m *FlapsClient) ListApps(ctx context.Context, req flaps.ListAppsRequest) ([]flaps.App, error) {
	return m.ListAppsFunc(ctx, req)
}

func (m *FlapsClient) ListAppSecrets(ctx context.Context, appName string, version *uint64, showSecrets bool) ([]fly.AppSecret, error) {
	return m.ListAppSecretsFunc(ctx, appName, version, showSecrets)
}

func (m *FlapsClient) ListCertificates(ctx context.Context, appName string, opts *flaps.ListCertificatesOpts) (*fly.ListCertificatesResponse, error) {
	return m.ListCertificatesFunc(ctx, appName, opts)
}

func (m *FlapsClient) ListFlyAppsMachines(ctx context.Context, appName string) ([]*fly.Machine, *fly.Machine, error) {
	return m.ListFlyAppsMachinesFunc(ctx, appName)
}

func (m *FlapsClient) ListManagedPostgresClusters(ctx context.Context, req flaps.ListManagedPostgresClustersRequest) ([]flaps.ManagedPostgresClusterSummary, error) {
	return m.ListManagedPostgresClustersFunc(ctx, req)
}

func (m *FlapsClient) ListManagedPostgresDatabases(ctx context.Context, id string) ([]flaps.ManagedPostgresDatabase, error) {
	return m.ListManagedPostgresDatabasesFunc(ctx, id)
}

func (m *FlapsClient) ListManagedPostgresUsers(ctx context.Context, id string) ([]flaps.ManagedPostgresUser, error) {
	return m.ListManagedPostgresUsersFunc(ctx, id)
}

func (m *FlapsClient) ListManagedPostgresUsersWithSupport(ctx context.Context, id string) (flaps.ManagedPostgresUserList, error) {
	return m.ListManagedPostgresUsersWithSupportFunc(ctx, id)
}

func (m *FlapsClient) ListManagedPostgresBackups(ctx context.Context, id string) ([]flaps.ManagedPostgresBackup, error) {
	return m.ListManagedPostgresBackupsFunc(ctx, id)
}

func (m *FlapsClient) ListManagedPostgresExtensions(ctx context.Context, id, database string) ([]flaps.ManagedPostgresExtension, error) {
	return m.ListManagedPostgresExtensionsFunc(ctx, id, database)
}

func (m *FlapsClient) ListManagedPostgresPlans(ctx context.Context, orgSlug string) ([]flaps.ManagedPostgresPlan, error) {
	return m.ListManagedPostgresPlansFunc(ctx, orgSlug)
}

func (m *FlapsClient) ListManagedPostgresRoles(ctx context.Context, id string) (flaps.ManagedPostgresRoleList, error) {
	return m.ListManagedPostgresRolesFunc(ctx, id)
}

func (m *FlapsClient) ListManagedPostgresRoleMembers(ctx context.Context, id, role string) ([]flaps.ManagedPostgresRoleMember, error) {
	return m.ListManagedPostgresRoleMembersFunc(ctx, id, role)
}

func (m *FlapsClient) CreateManagedPostgresRole(ctx context.Context, id, name string) (flaps.ManagedPostgresRole, error) {
	return m.CreateManagedPostgresRoleFunc(ctx, id, name)
}

func (m *FlapsClient) DeleteManagedPostgresRole(ctx context.Context, id, role string) error {
	return m.DeleteManagedPostgresRoleFunc(ctx, id, role)
}

func (m *FlapsClient) AddManagedPostgresRoleMember(ctx context.Context, id, role, member string) error {
	return m.AddManagedPostgresRoleMemberFunc(ctx, id, role, member)
}

func (m *FlapsClient) RemoveManagedPostgresRoleMember(ctx context.Context, id, role, member string) error {
	return m.RemoveManagedPostgresRoleMemberFunc(ctx, id, role, member)
}

func (m *FlapsClient) ListManagedPostgresAccess(ctx context.Context, id, grantee string) ([]flaps.ManagedPostgresAccess, error) {
	return m.ListManagedPostgresAccessFunc(ctx, id, grantee)
}

func (m *FlapsClient) SetManagedPostgresAccess(ctx context.Context, id string, req flaps.SetManagedPostgresAccessRequest) error {
	return m.SetManagedPostgresAccessFunc(ctx, id, req)
}

func (m *FlapsClient) RemoveManagedPostgresAccess(ctx context.Context, id, grantee, database string, schema *string) error {
	return m.RemoveManagedPostgresAccessFunc(ctx, id, grantee, database, schema)
}

func (m *FlapsClient) ListSecretKeys(ctx context.Context, appName string, version *uint64) ([]fly.SecretKey, error) {
	return m.ListSecretKeysFunc(ctx, appName, version)
}

func (m *FlapsClient) NewRequest(ctx context.Context, method, path string, in any, headers map[string][]string) (*http.Request, error) {
	return m.NewRequestFunc(ctx, method, path, in, headers)
}

func (m *FlapsClient) RefreshLease(ctx context.Context, appName, machineID string, ttl *int, nonce string) (*fly.MachineLease, error) {
	return m.RefreshLeaseFunc(ctx, appName, machineID, ttl, nonce)
}

func (m *FlapsClient) ReleaseLease(ctx context.Context, appName, machineID, nonce string) error {
	return m.ReleaseLeaseFunc(ctx, appName, machineID, nonce)
}

func (m *FlapsClient) RestoreManagedPostgresCluster(ctx context.Context, id string, req flaps.RestoreManagedPostgresClusterRequest) (flaps.ManagedPostgresCluster, error) {
	return m.RestoreManagedPostgresClusterFunc(ctx, id, req)
}

func (m *FlapsClient) Restart(ctx context.Context, appName string, in fly.RestartMachineInput, nonce string) (err error) {
	return m.RestartFunc(ctx, appName, in, nonce)
}

func (m *FlapsClient) SetMetadata(ctx context.Context, appName, machineID, key, value string) error {
	return m.SetMetadataFunc(ctx, appName, machineID, key, value)
}

func (m *FlapsClient) SetAppSecret(ctx context.Context, appName, name string, value string) (*fly.SetAppSecretResp, error) {
	return m.SetAppSecretFunc(ctx, appName, name, value)
}

func (m *FlapsClient) SetSecretKey(ctx context.Context, appName, name string, typ string, value []byte) (*fly.SetSecretKeyResp, error) {
	return m.SetSecretKeyFunc(ctx, appName, name, typ, value)
}

func (m *FlapsClient) Start(ctx context.Context, appName, machineID string, nonce string) (out *fly.MachineStartResponse, err error) {
	return m.StartFunc(ctx, appName, machineID, nonce)
}

func (m *FlapsClient) Stop(ctx context.Context, appName string, in fly.StopMachineInput, nonce string) (err error) {
	return m.StopFunc(ctx, appName, in, nonce)
}

func (m *FlapsClient) Suspend(ctx context.Context, appName, machineID, nonce string) error {
	return m.SuspendFunc(ctx, appName, machineID, nonce)
}

func (m *FlapsClient) Uncordon(ctx context.Context, appName, machineID string, nonce string) (err error) {
	return m.UncordonFunc(ctx, appName, machineID, nonce)
}

func (m *FlapsClient) Update(ctx context.Context, appName string, builder fly.LaunchMachineInput, nonce string) (out *fly.Machine, err error) {
	return m.UpdateFunc(ctx, appName, builder, nonce)
}

func (m *FlapsClient) UpdateAppSecrets(ctx context.Context, appName string, values map[string]*string) (*fly.UpdateAppSecretsResp, error) {
	return m.UpdateAppSecretsFunc(ctx, appName, values)
}

func (m *FlapsClient) UpdateManagedPostgresMaintenanceWindow(ctx context.Context, id string, req flaps.UpdateManagedPostgresMaintenanceWindowRequest) (*flaps.ManagedPostgresMaintenanceWindow, error) {
	return m.UpdateManagedPostgresMaintenanceWindowFunc(ctx, id, req)
}

func (m *FlapsClient) UpdateManagedPostgresUserRole(ctx context.Context, id, username string, req flaps.UpdateManagedPostgresUserRoleRequest) error {
	return m.UpdateManagedPostgresUserRoleFunc(ctx, id, username, req)
}

func (m *FlapsClient) RotateManagedPostgresUserPassword(ctx context.Context, id, username string, req flaps.RotateManagedPostgresUserPasswordRequest) (flaps.ManagedPostgresUserCredentials, error) {
	return m.RotateManagedPostgresUserPasswordFunc(ctx, id, username, req)
}

func (m *FlapsClient) SetManagedPostgresUserDatabases(ctx context.Context, id, username string, req flaps.SetManagedPostgresUserDatabasesRequest) error {
	return m.SetManagedPostgresUserDatabasesFunc(ctx, id, username, req)
}

func (m *FlapsClient) UpdateVolume(ctx context.Context, appName, volumeId string, req fly.UpdateVolumeRequest) (*fly.Volume, error) {
	return m.UpdateVolumeFunc(ctx, appName, volumeId, req)
}

func (m *FlapsClient) Wait(ctx context.Context, appName string, machineID string, waitOpts ...flaps.WaitOption) (err error) {
	return m.WaitFunc(ctx, appName, machineID, waitOpts...)
}

func (m *FlapsClient) WaitForApp(ctx context.Context, name string) error {
	return m.WaitForAppFunc(ctx, name)
}

func (m *FlapsClient) UpdateCertificate(ctx context.Context, appName, hostname string, req fly.UpdateCertificateRequest) (*fly.CertificateDetailResponse, error) {
	return m.UpdateCertificateFunc(ctx, appName, hostname, req)
}
