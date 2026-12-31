package uiexutil

import (
	"context"
	"net/http"
	"net/url"
	"time"

	"github.com/superfly/flyctl/internal/uiex"
)

type Client interface {
	// Transport
	BaseURL() *url.URL
	HTTPClient() *http.Client

	// Basic
	ListOrganizations(ctx context.Context, admin bool) ([]uiex.Organization, error)
	GetOrganization(ctx context.Context, orgSlug string) (*uiex.Organization, error)
	GetLaunchChecks(ctx context.Context, orgSlug string) (*uiex.LaunchChecks, error)
	GetManagedPostgresLaunchBlock(ctx context.Context, orgSlug, plan string) (string, error)

	// Feedback
	SubmitFeedback(ctx context.Context, in uiex.FeedbackRequest) (*uiex.FeedbackResponse, error)

	// Egress IPs
	PromoteMachineEgressIP(ctx context.Context, appName string, egressIP string) error

	// Builders
	CreateBuild(ctx context.Context, in uiex.CreateBuildRequest) (*uiex.BuildResponse, error)
	FinishBuild(ctx context.Context, in uiex.FinishBuildRequest) (*uiex.BuildResponse, error)
	EnsureDepotBuilder(ctx context.Context, in uiex.EnsureDepotBuilderRequest) (*uiex.EnsureDepotBuilderResponse, error)
	CreateFlyManagedBuilder(ctx context.Context, orgSlug string, region string) (uiex.CreateFlyManagedBuilderResponse, error)

	// Billing
	GetBillingSummary(ctx context.Context, orgSlug string) (*uiex.BillingSummary, error)
	GetSpendAlert(ctx context.Context, orgSlug string) (*uiex.SpendAlert, error)
	SetSpendAlert(ctx context.Context, orgSlug string, amountCents int) (*uiex.SpendAlert, error)
	ClearSpendAlert(ctx context.Context, orgSlug string) error
	CreateCreditCheckout(ctx context.Context, orgSlug string, amountCents int) (*uiex.CreditCheckout, error)
	GetCreditCheckout(ctx context.Context, orgSlug, id string) (*uiex.CreditCheckout, error)
	GetBillingUsage(ctx context.Context, orgSlug string, q uiex.BillingUsageQuery) (*uiex.BillingUsage, time.Duration, error)
	RequestMPPChallenge(ctx context.Context, orgSlug string, dollars int) (*uiex.MPPChallenge, error)
	PayMPP(ctx context.Context, orgSlug string, dollars int, challenge *uiex.MPPChallenge, spt string) (*uiex.MPPPurchase, error)

	// Deployments
	ListDeployments(ctx context.Context, appName string, limit int, before int64) (*uiex.DeploymentPage, error)
	GetDeployment(ctx context.Context, appName, id string, wait time.Duration) (*uiex.Deployment, error)
	GetDeploymentLogs(ctx context.Context, appName, id string, q uiex.DeploymentLogsQuery) (*uiex.DeploymentLogs, error)
	GetDeploymentDiagnosis(ctx context.Context, appName, id string, lines int) (string, error)
	CreateDeployment(ctx context.Context, appName string, in uiex.CreateDeploymentRequest) (*uiex.Deployment, error)
	RetryDeployment(ctx context.Context, appName, id string) (*uiex.Deployment, error)
	CancelDeployment(ctx context.Context, appName, id string) (*uiex.Deployment, error)
	GetDeploymentSource(ctx context.Context, appName string) (*uiex.DeploymentSource, error)
	UpdateDeploymentSource(ctx context.Context, appName string, in uiex.UpdateDeploymentSourceRequest) (*uiex.DeploymentSource, error)

	// Releases
	GetAllAppsCurrentReleaseTimestamps(ctx context.Context, orgSlug string) (*map[string]time.Time, error)
	ListReleases(ctx context.Context, appName string, count int) ([]uiex.Release, error)
	GetCurrentRelease(ctx context.Context, appName string) (*uiex.Release, error)
	CreateRelease(ctx context.Context, req uiex.CreateReleaseRequest) (*uiex.Release, error)
	UpdateRelease(ctx context.Context, releaseID, status string, metadata any) (*uiex.Release, error)

	// Pull request previews
	GetPreviewSettings(ctx context.Context, appName string) (*uiex.PreviewSettings, error)
	UpdatePreviewSettings(ctx context.Context, appName string, update uiex.PreviewSettingsUpdate) (*uiex.PreviewSettings, error)
	ListPreviews(ctx context.Context, appName string) ([]uiex.Preview, error)
	GetPreview(ctx context.Context, appName string, pr int, wait int) (*uiex.Preview, error)
	RebuildPreview(ctx context.Context, appName string, pr int, freshBaseline bool) (*uiex.Preview, error)
	ApprovePreview(ctx context.Context, appName string, pr int, sha string) (*uiex.Preview, error)
	BuildPreview(ctx context.Context, appName string, pr int) (*uiex.Preview, error)
	RemovePreview(ctx context.Context, appName string, pr int) error
	RemoveAllPreviews(ctx context.Context, appName string) (int, error)
	ListPreviewPullRequests(ctx context.Context, appName string) ([]uiex.PreviewPullRequest, error)
	GetPreviewBuild(ctx context.Context, appName string, id int64) (*uiex.PreviewBuild, error)
	GetPreviewBaseline(ctx context.Context, appName string) (*uiex.PreviewBaseline, error)
	RebuildPreviewBaseline(ctx context.Context, appName string) (*uiex.PreviewBuild, error)
	CleanUpPreviews(ctx context.Context, appName string) error
	CheckPreviewConfig(ctx context.Context, appName string, in uiex.PreviewConfigCheckRequest) (*uiex.PreviewConfigCheck, error)
}

type contextKey struct{}

var clientContextKey = &contextKey{}

// NewContextWithClient derives a Context that carries c from ctx.
func NewContextWithClient(ctx context.Context, c Client) context.Context {
	return context.WithValue(ctx, clientContextKey, c)
}

// ClientFromContext returns the Client ctx carries.
func ClientFromContext(ctx context.Context) Client {
	c, _ := ctx.Value(clientContextKey).(Client)

	return c
}
