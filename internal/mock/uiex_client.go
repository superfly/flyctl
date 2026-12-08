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
	GetAllAppsCurrentReleaseTimestampsFunc func(ctx context.Context, orgSlug string) (*map[string]time.Time, error)
	ListReleasesFunc                       func(ctx context.Context, appName string, count int) ([]uiex.Release, error)
	GetCurrentReleaseFunc                  func(ctx context.Context, appName string) (*uiex.Release, error)
	CreateReleaseFunc                      func(ctx context.Context, req uiex.CreateReleaseRequest) (*uiex.Release, error)
	UpdateReleaseFunc                      func(ctx context.Context, releaseID, status string, metadata any) (*uiex.Release, error)

	GetBillingSummaryFunc    func(ctx context.Context, orgSlug string) (*uiex.BillingSummary, error)
	GetSpendAlertFunc        func(ctx context.Context, orgSlug string) (*uiex.SpendAlert, error)
	SetSpendAlertFunc        func(ctx context.Context, orgSlug string, amountCents int) (*uiex.SpendAlert, error)
	ClearSpendAlertFunc      func(ctx context.Context, orgSlug string) error
	GetSpendLimitFunc        func(ctx context.Context, orgSlug string) (*uiex.SpendLimit, error)
	SetSpendLimitFunc        func(ctx context.Context, orgSlug string, amountCents int, stop []string) (*uiex.SpendLimit, error)
	RemoveSpendLimitFunc     func(ctx context.Context, orgSlug string) error
	CreateCreditCheckoutFunc func(ctx context.Context, orgSlug string, amountCents int) (*uiex.CreditCheckout, error)
	GetCreditCheckoutFunc    func(ctx context.Context, orgSlug, id string) (*uiex.CreditCheckout, error)
	GetBillingUsageFunc      func(ctx context.Context, orgSlug string, q uiex.BillingUsageQuery) (*uiex.BillingUsage, time.Duration, error)
	RequestMPPChallengeFunc  func(ctx context.Context, orgSlug string, dollars int) (*uiex.MPPChallenge, error)
	PayMPPFunc               func(ctx context.Context, orgSlug string, dollars int, challenge *uiex.MPPChallenge, spt string) (*uiex.MPPPurchase, error)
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

func (m *UiexClient) GetSpendLimit(ctx context.Context, orgSlug string) (*uiex.SpendLimit, error) {
	if m.GetSpendLimitFunc != nil {
		return m.GetSpendLimitFunc(ctx, orgSlug)
	}

	return nil, nil
}

func (m *UiexClient) SetSpendLimit(ctx context.Context, orgSlug string, amountCents int, stop []string) (*uiex.SpendLimit, error) {
	if m.SetSpendLimitFunc != nil {
		return m.SetSpendLimitFunc(ctx, orgSlug, amountCents, stop)
	}

	return &uiex.SpendLimit{AmountCents: amountCents, Stop: stop}, nil
}

func (m *UiexClient) RemoveSpendLimit(ctx context.Context, orgSlug string) error {
	if m.RemoveSpendLimitFunc != nil {
		return m.RemoveSpendLimitFunc(ctx, orgSlug)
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
