package mock

import (
	"context"
	"net/http"
	"net/url"
	"time"

	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
)

var _ uiexutil.Client = (*UiexClient)(nil)

// UiexClient implements the uiexutil.Client interface for testing
type UiexClient struct {
	ListOrganizationsFunc      func(ctx context.Context, admin bool) ([]uiex.Organization, error)
	GetOrganizationFunc        func(ctx context.Context, orgSlug string) (*uiex.Organization, error)
	GetLaunchChecksFunc        func(ctx context.Context, orgSlug string) (*uiex.LaunchChecks, error)
	PromoteMachineEgressIPFunc func(ctx context.Context, appName string, egressIP string) error
	SubmitFeedbackFunc         func(ctx context.Context, in uiex.FeedbackRequest) (*uiex.FeedbackResponse, error)

	CreateBuildFunc                        func(ctx context.Context, in uiex.CreateBuildRequest) (*uiex.BuildResponse, error)
	FinishBuildFunc                        func(ctx context.Context, in uiex.FinishBuildRequest) (*uiex.BuildResponse, error)
	EnsureDepotBuilderFunc                 func(ctx context.Context, in uiex.EnsureDepotBuilderRequest) (*uiex.EnsureDepotBuilderResponse, error)
	CreateFlyManagedBuilderFunc            func(ctx context.Context, orgSlug string, region string) (uiex.CreateFlyManagedBuilderResponse, error)
	GetManagedPostgresLaunchBlockFunc      func(ctx context.Context, orgSlug, plan string) (string, error)
	GetAllAppsCurrentReleaseTimestampsFunc func(ctx context.Context, orgSlug string) (*map[string]time.Time, error)
	ListReleasesFunc                       func(ctx context.Context, appName string, count int) ([]uiex.Release, error)
	GetCurrentReleaseFunc                  func(ctx context.Context, appName string) (*uiex.Release, error)
	CreateReleaseFunc                      func(ctx context.Context, req uiex.CreateReleaseRequest) (*uiex.Release, error)
	UpdateReleaseFunc                      func(ctx context.Context, releaseID, status string, metadata any) (*uiex.Release, error)

	GetBillingSummaryFunc    func(ctx context.Context, orgSlug string) (*uiex.BillingSummary, error)
	GetSpendAlertFunc        func(ctx context.Context, orgSlug string) (*uiex.SpendAlert, error)
	SetSpendAlertFunc        func(ctx context.Context, orgSlug string, amountCents int) (*uiex.SpendAlert, error)
	ClearSpendAlertFunc      func(ctx context.Context, orgSlug string) error
	CreateCreditCheckoutFunc func(ctx context.Context, orgSlug string, amountCents int) (*uiex.CreditCheckout, error)
	GetCreditCheckoutFunc    func(ctx context.Context, orgSlug, id string) (*uiex.CreditCheckout, error)
	GetBillingUsageFunc      func(ctx context.Context, orgSlug string, q uiex.BillingUsageQuery) (*uiex.BillingUsage, time.Duration, error)
	RequestMPPChallengeFunc  func(ctx context.Context, orgSlug string, dollars int) (*uiex.MPPChallenge, error)
	PayMPPFunc               func(ctx context.Context, orgSlug string, dollars int, challenge *uiex.MPPChallenge, spt string) (*uiex.MPPPurchase, error)

	ListDeploymentsFunc         func(ctx context.Context, appName string, limit int, before int64) (*uiex.DeploymentPage, error)
	GetDeploymentFunc           func(ctx context.Context, appName, id string, wait time.Duration) (*uiex.Deployment, error)
	GetDeploymentLogsFunc       func(ctx context.Context, appName, id string, q uiex.DeploymentLogsQuery) (*uiex.DeploymentLogs, error)
	GetDeploymentDiagnosisFunc  func(ctx context.Context, appName, id string, lines int) (string, error)
	CreateDeploymentFunc        func(ctx context.Context, appName string, in uiex.CreateDeploymentRequest) (*uiex.Deployment, error)
	RetryDeploymentFunc         func(ctx context.Context, appName, id string) (*uiex.Deployment, error)
	CancelDeploymentFunc        func(ctx context.Context, appName, id string) (*uiex.Deployment, error)
	GetDeploymentSourceFunc     func(ctx context.Context, appName string) (*uiex.DeploymentSource, error)
	UpdateDeploymentSourceFunc  func(ctx context.Context, appName string, in uiex.UpdateDeploymentSourceRequest) (*uiex.DeploymentSource, error)
	GetPreviewSettingsFunc      func(ctx context.Context, appName string) (*uiex.PreviewSettings, error)
	UpdatePreviewSettingsFunc   func(ctx context.Context, appName string, update uiex.PreviewSettingsUpdate) (*uiex.PreviewSettings, error)
	ListPreviewsFunc            func(ctx context.Context, appName string) ([]uiex.Preview, error)
	GetPreviewFunc              func(ctx context.Context, appName string, pr int, wait int) (*uiex.Preview, error)
	RebuildPreviewFunc          func(ctx context.Context, appName string, pr int, freshBaseline bool) (*uiex.Preview, error)
	ApprovePreviewFunc          func(ctx context.Context, appName string, pr int, sha string) (*uiex.Preview, error)
	BuildPreviewFunc            func(ctx context.Context, appName string, pr int) (*uiex.Preview, error)
	RemovePreviewFunc           func(ctx context.Context, appName string, pr int) error
	RemoveAllPreviewsFunc       func(ctx context.Context, appName string) (int, error)
	ListPreviewPullRequestsFunc func(ctx context.Context, appName string) ([]uiex.PreviewPullRequest, error)
	GetPreviewBuildFunc         func(ctx context.Context, appName string, id int64) (*uiex.PreviewBuild, error)
	GetPreviewBaselineFunc      func(ctx context.Context, appName string) (*uiex.PreviewBaseline, error)
	RebuildPreviewBaselineFunc  func(ctx context.Context, appName string) (*uiex.PreviewBuild, error)
	CleanUpPreviewsFunc         func(ctx context.Context, appName string) error
	CheckPreviewConfigFunc      func(ctx context.Context, appName string, in uiex.PreviewConfigCheckRequest) (*uiex.PreviewConfigCheck, error)
}

func (m *UiexClient) BaseURL() *url.URL {
	return nil
}

func (m *UiexClient) HTTPClient() *http.Client {
	return nil
}

func (m *UiexClient) ListOrganizations(ctx context.Context, admin bool) ([]uiex.Organization, error) {
	if m.ListOrganizationsFunc != nil {
		return m.ListOrganizationsFunc(ctx, admin)
	}

	return []uiex.Organization{}, nil
}

func (m *UiexClient) GetOrganization(ctx context.Context, orgSlug string) (*uiex.Organization, error) {
	if m.GetOrganizationFunc != nil {
		return m.GetOrganizationFunc(ctx, orgSlug)
	}

	return &uiex.Organization{Slug: orgSlug}, nil
}

func (m *UiexClient) GetLaunchChecks(ctx context.Context, orgSlug string) (*uiex.LaunchChecks, error) {
	if m.GetLaunchChecksFunc != nil {
		return m.GetLaunchChecksFunc(ctx, orgSlug)
	}

	return &uiex.LaunchChecks{}, nil
}

func (m *UiexClient) GetManagedPostgresLaunchBlock(ctx context.Context, orgSlug, plan string) (string, error) {
	if m.GetManagedPostgresLaunchBlockFunc != nil {
		return m.GetManagedPostgresLaunchBlockFunc(ctx, orgSlug, plan)
	}
	return "", nil
}

func (m *UiexClient) PromoteMachineEgressIP(ctx context.Context, appName string, egressIP string) error {
	if m.PromoteMachineEgressIPFunc != nil {
		return m.PromoteMachineEgressIPFunc(ctx, appName, egressIP)
	}

	return nil
}

func (m *UiexClient) CreateBuild(ctx context.Context, in uiex.CreateBuildRequest) (*uiex.BuildResponse, error) {
	if m.CreateBuildFunc != nil {
		return m.CreateBuildFunc(ctx, in)
	}

	return &uiex.BuildResponse{}, nil
}

func (m *UiexClient) FinishBuild(ctx context.Context, in uiex.FinishBuildRequest) (*uiex.BuildResponse, error) {
	if m.FinishBuildFunc != nil {
		return m.FinishBuildFunc(ctx, in)
	}

	return &uiex.BuildResponse{}, nil
}

func (m *UiexClient) EnsureDepotBuilder(ctx context.Context, in uiex.EnsureDepotBuilderRequest) (*uiex.EnsureDepotBuilderResponse, error) {
	if m.EnsureDepotBuilderFunc != nil {
		return m.EnsureDepotBuilderFunc(ctx, in)
	}

	return &uiex.EnsureDepotBuilderResponse{}, nil
}

func (m *UiexClient) CreateFlyManagedBuilder(ctx context.Context, orgSlug string, region string) (uiex.CreateFlyManagedBuilderResponse, error) {
	if m.CreateFlyManagedBuilderFunc != nil {
		return m.CreateFlyManagedBuilderFunc(ctx, orgSlug, region)
	}

	return uiex.CreateFlyManagedBuilderResponse{}, nil
}

func (m *UiexClient) GetAllAppsCurrentReleaseTimestamps(ctx context.Context, orgSlug string) (*map[string]time.Time, error) {
	if m.GetAllAppsCurrentReleaseTimestampsFunc != nil {
		return m.GetAllAppsCurrentReleaseTimestampsFunc(ctx, orgSlug)
	}

	return &map[string]time.Time{}, nil
}

func (m *UiexClient) ListReleases(ctx context.Context, appName string, count int) ([]uiex.Release, error) {
	if m.ListReleasesFunc != nil {
		return m.ListReleasesFunc(ctx, appName, count)
	}

	return []uiex.Release{}, nil
}

func (m *UiexClient) GetCurrentRelease(ctx context.Context, appName string) (*uiex.Release, error) {
	if m.GetCurrentReleaseFunc != nil {
		return m.GetCurrentReleaseFunc(ctx, appName)
	}

	return &uiex.Release{}, nil
}

func (m *UiexClient) SubmitFeedback(ctx context.Context, in uiex.FeedbackRequest) (*uiex.FeedbackResponse, error) {
	if m.SubmitFeedbackFunc != nil {
		return m.SubmitFeedbackFunc(ctx, in)
	}

	return &uiex.FeedbackResponse{}, nil
}

func (m *UiexClient) CreateRelease(ctx context.Context, req uiex.CreateReleaseRequest) (*uiex.Release, error) {
	if m.CreateReleaseFunc != nil {
		return m.CreateReleaseFunc(ctx, req)
	}

	return &uiex.Release{}, nil
}

func (m *UiexClient) UpdateRelease(ctx context.Context, releaseID, status string, metadata any) (*uiex.Release, error) {
	if m.UpdateReleaseFunc != nil {
		return m.UpdateReleaseFunc(ctx, releaseID, status, metadata)
	}

	return &uiex.Release{}, nil
}

func (m *UiexClient) GetBillingSummary(ctx context.Context, orgSlug string) (*uiex.BillingSummary, error) {
	if m.GetBillingSummaryFunc != nil {
		return m.GetBillingSummaryFunc(ctx, orgSlug)
	}

	return &uiex.BillingSummary{Organization: orgSlug}, nil
}

func (m *UiexClient) GetSpendAlert(ctx context.Context, orgSlug string) (*uiex.SpendAlert, error) {
	if m.GetSpendAlertFunc != nil {
		return m.GetSpendAlertFunc(ctx, orgSlug)
	}

	return nil, nil
}

func (m *UiexClient) SetSpendAlert(ctx context.Context, orgSlug string, amountCents int) (*uiex.SpendAlert, error) {
	if m.SetSpendAlertFunc != nil {
		return m.SetSpendAlertFunc(ctx, orgSlug, amountCents)
	}

	return &uiex.SpendAlert{AmountCents: amountCents}, nil
}

func (m *UiexClient) ClearSpendAlert(ctx context.Context, orgSlug string) error {
	if m.ClearSpendAlertFunc != nil {
		return m.ClearSpendAlertFunc(ctx, orgSlug)
	}

	return nil
}

func (m *UiexClient) CreateCreditCheckout(ctx context.Context, orgSlug string, amountCents int) (*uiex.CreditCheckout, error) {
	if m.CreateCreditCheckoutFunc != nil {
		return m.CreateCreditCheckoutFunc(ctx, orgSlug, amountCents)
	}

	return &uiex.CreditCheckout{AmountCents: amountCents}, nil
}

func (m *UiexClient) GetCreditCheckout(ctx context.Context, orgSlug, id string) (*uiex.CreditCheckout, error) {
	if m.GetCreditCheckoutFunc != nil {
		return m.GetCreditCheckoutFunc(ctx, orgSlug, id)
	}

	return &uiex.CreditCheckout{ID: id}, nil
}

func (m *UiexClient) GetBillingUsage(ctx context.Context, orgSlug string, q uiex.BillingUsageQuery) (*uiex.BillingUsage, time.Duration, error) {
	if m.GetBillingUsageFunc != nil {
		return m.GetBillingUsageFunc(ctx, orgSlug, q)
	}

	return &uiex.BillingUsage{}, 0, nil
}

func (m *UiexClient) RequestMPPChallenge(ctx context.Context, orgSlug string, dollars int) (*uiex.MPPChallenge, error) {
	if m.RequestMPPChallengeFunc != nil {
		return m.RequestMPPChallengeFunc(ctx, orgSlug, dollars)
	}

	return &uiex.MPPChallenge{AmountCents: dollars * 100}, nil
}

func (m *UiexClient) PayMPP(ctx context.Context, orgSlug string, dollars int, challenge *uiex.MPPChallenge, spt string) (*uiex.MPPPurchase, error) {
	if m.PayMPPFunc != nil {
		return m.PayMPPFunc(ctx, orgSlug, dollars, challenge, spt)
	}

	return &uiex.MPPPurchase{AmountCents: dollars * 100, Status: "added"}, nil
}

func (m *UiexClient) ListDeployments(ctx context.Context, appName string, limit int, before int64) (*uiex.DeploymentPage, error) {
	if m.ListDeploymentsFunc != nil {
		return m.ListDeploymentsFunc(ctx, appName, limit, before)
	}

	return &uiex.DeploymentPage{}, nil
}

func (m *UiexClient) GetDeployment(ctx context.Context, appName, id string, wait time.Duration) (*uiex.Deployment, error) {
	if m.GetDeploymentFunc != nil {
		return m.GetDeploymentFunc(ctx, appName, id, wait)
	}

	return &uiex.Deployment{}, nil
}

func (m *UiexClient) GetDeploymentLogs(ctx context.Context, appName, id string, q uiex.DeploymentLogsQuery) (*uiex.DeploymentLogs, error) {
	if m.GetDeploymentLogsFunc != nil {
		return m.GetDeploymentLogsFunc(ctx, appName, id, q)
	}

	return &uiex.DeploymentLogs{}, nil
}

func (m *UiexClient) GetDeploymentDiagnosis(ctx context.Context, appName, id string, lines int) (string, error) {
	if m.GetDeploymentDiagnosisFunc != nil {
		return m.GetDeploymentDiagnosisFunc(ctx, appName, id, lines)
	}

	return "", nil
}

func (m *UiexClient) CreateDeployment(ctx context.Context, appName string, in uiex.CreateDeploymentRequest) (*uiex.Deployment, error) {
	if m.CreateDeploymentFunc != nil {
		return m.CreateDeploymentFunc(ctx, appName, in)
	}

	return &uiex.Deployment{}, nil
}

func (m *UiexClient) RetryDeployment(ctx context.Context, appName, id string) (*uiex.Deployment, error) {
	if m.RetryDeploymentFunc != nil {
		return m.RetryDeploymentFunc(ctx, appName, id)
	}

	return &uiex.Deployment{}, nil
}

func (m *UiexClient) CancelDeployment(ctx context.Context, appName, id string) (*uiex.Deployment, error) {
	if m.CancelDeploymentFunc != nil {
		return m.CancelDeploymentFunc(ctx, appName, id)
	}

	return &uiex.Deployment{}, nil
}

func (m *UiexClient) GetDeploymentSource(ctx context.Context, appName string) (*uiex.DeploymentSource, error) {
	if m.GetDeploymentSourceFunc != nil {
		return m.GetDeploymentSourceFunc(ctx, appName)
	}

	return &uiex.DeploymentSource{}, nil
}

func (m *UiexClient) UpdateDeploymentSource(ctx context.Context, appName string, in uiex.UpdateDeploymentSourceRequest) (*uiex.DeploymentSource, error) {
	if m.UpdateDeploymentSourceFunc != nil {
		return m.UpdateDeploymentSourceFunc(ctx, appName, in)
	}

	return &uiex.DeploymentSource{}, nil
}

func (m *UiexClient) GetPreviewSettings(ctx context.Context, appName string) (*uiex.PreviewSettings, error) {
	if m.GetPreviewSettingsFunc != nil {
		return m.GetPreviewSettingsFunc(ctx, appName)
	}

	return &uiex.PreviewSettings{}, nil
}

func (m *UiexClient) UpdatePreviewSettings(ctx context.Context, appName string, update uiex.PreviewSettingsUpdate) (*uiex.PreviewSettings, error) {
	if m.UpdatePreviewSettingsFunc != nil {
		return m.UpdatePreviewSettingsFunc(ctx, appName, update)
	}

	return &uiex.PreviewSettings{}, nil
}

func (m *UiexClient) ListPreviews(ctx context.Context, appName string) ([]uiex.Preview, error) {
	if m.ListPreviewsFunc != nil {
		return m.ListPreviewsFunc(ctx, appName)
	}

	return []uiex.Preview{}, nil
}

func (m *UiexClient) GetPreview(ctx context.Context, appName string, pr int, wait int) (*uiex.Preview, error) {
	if m.GetPreviewFunc != nil {
		return m.GetPreviewFunc(ctx, appName, pr, wait)
	}

	return &uiex.Preview{PRNumber: pr}, nil
}

func (m *UiexClient) RebuildPreview(ctx context.Context, appName string, pr int, freshBaseline bool) (*uiex.Preview, error) {
	if m.RebuildPreviewFunc != nil {
		return m.RebuildPreviewFunc(ctx, appName, pr, freshBaseline)
	}

	return &uiex.Preview{PRNumber: pr}, nil
}

func (m *UiexClient) ApprovePreview(ctx context.Context, appName string, pr int, sha string) (*uiex.Preview, error) {
	if m.ApprovePreviewFunc != nil {
		return m.ApprovePreviewFunc(ctx, appName, pr, sha)
	}

	return &uiex.Preview{PRNumber: pr}, nil
}

func (m *UiexClient) BuildPreview(ctx context.Context, appName string, pr int) (*uiex.Preview, error) {
	if m.BuildPreviewFunc != nil {
		return m.BuildPreviewFunc(ctx, appName, pr)
	}

	return &uiex.Preview{PRNumber: pr}, nil
}

func (m *UiexClient) RemovePreview(ctx context.Context, appName string, pr int) error {
	if m.RemovePreviewFunc != nil {
		return m.RemovePreviewFunc(ctx, appName, pr)
	}

	return nil
}

func (m *UiexClient) RemoveAllPreviews(ctx context.Context, appName string) (int, error) {
	if m.RemoveAllPreviewsFunc != nil {
		return m.RemoveAllPreviewsFunc(ctx, appName)
	}

	return 0, nil
}

func (m *UiexClient) ListPreviewPullRequests(ctx context.Context, appName string) ([]uiex.PreviewPullRequest, error) {
	if m.ListPreviewPullRequestsFunc != nil {
		return m.ListPreviewPullRequestsFunc(ctx, appName)
	}

	return []uiex.PreviewPullRequest{}, nil
}

func (m *UiexClient) GetPreviewBuild(ctx context.Context, appName string, id int64) (*uiex.PreviewBuild, error) {
	if m.GetPreviewBuildFunc != nil {
		return m.GetPreviewBuildFunc(ctx, appName, id)
	}

	return &uiex.PreviewBuild{ID: id}, nil
}

func (m *UiexClient) GetPreviewBaseline(ctx context.Context, appName string) (*uiex.PreviewBaseline, error) {
	if m.GetPreviewBaselineFunc != nil {
		return m.GetPreviewBaselineFunc(ctx, appName)
	}

	return &uiex.PreviewBaseline{}, nil
}

func (m *UiexClient) RebuildPreviewBaseline(ctx context.Context, appName string) (*uiex.PreviewBuild, error) {
	if m.RebuildPreviewBaselineFunc != nil {
		return m.RebuildPreviewBaselineFunc(ctx, appName)
	}

	return &uiex.PreviewBuild{}, nil
}

func (m *UiexClient) CleanUpPreviews(ctx context.Context, appName string) error {
	if m.CleanUpPreviewsFunc != nil {
		return m.CleanUpPreviewsFunc(ctx, appName)
	}

	return nil
}

func (m *UiexClient) CheckPreviewConfig(ctx context.Context, appName string, in uiex.PreviewConfigCheckRequest) (*uiex.PreviewConfigCheck, error) {
	if m.CheckPreviewConfigFunc != nil {
		return m.CheckPreviewConfigFunc(ctx, appName, in)
	}

	return &uiex.PreviewConfigCheck{Valid: true}, nil
}
