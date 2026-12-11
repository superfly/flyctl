package uiex

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/config"
)

func newBillingTestClient(t *testing.T, handler http.HandlerFunc) (context.Context, *Client) {
	t.Helper()

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	t.Setenv("FLY_UIEX_BASE_URL", server.URL)

	ctx := config.NewContext(context.Background(), &config.Config{Tokens: tokens.Parse("fo1_test")})
	client, err := NewWithOptions(ctx, NewClientOpts{})
	require.NoError(t, err)

	return ctx, client
}

func TestBillingBaseURL(t *testing.T) {
	ctx := context.Background()

	t.Setenv("FLY_UIEX_BASE_URL", "")
	client, err := NewWithOptions(ctx, NewClientOpts{})
	require.NoError(t, err)
	assert.Equal(t, "https://api.fly.io", client.baseUrl.String())
	assert.Equal(t, "https://fly.io", client.billingBaseUrl.String(), "api.fly.io sends billing routes to web")

	t.Setenv("FLY_UIEX_BASE_URL", "http://localhost:4000")
	client, err = NewWithOptions(ctx, NewClientOpts{})
	require.NoError(t, err)
	assert.Equal(t, "http://localhost:4000", client.billingBaseUrl.String())

	base, _ := url.Parse("http://[fdaa::3]:4000")
	client, err = NewWithOptions(ctx, NewClientOpts{BaseURL: base})
	require.NoError(t, err)
	assert.Equal(t, base, client.billingBaseUrl)
}

func TestGetBillingSummary(t *testing.T) {
	ctx, client := newBillingTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/organizations/acme/billing", r.URL.Path)
		assert.Equal(t, "Bearer fo1_test", r.Header.Get("Authorization"))
		w.Write([]byte(`{"organization":"acme","plan":"Pay As You Go Plan","credits":[{"kind":"starter","name":"Starter credit","remaining_cents":62,"granted_cents":100,"expires_at":"2026-12-04T18:00:00Z"}],"period":{"start":"2026-11-01T00:00:00Z","end":"2026-12-01T00:00:00Z","usage_cents":1240,"credit_used_cents":1000,"total_cents":240},"spend_alert_available":true,"spend_alert":null,"purchase":{"checkout":false,"link":"card"},"unavailable":[]}`))
	})

	summary, err := client.GetBillingSummary(ctx, "acme")
	require.NoError(t, err)
	assert.Equal(t, "Pay As You Go Plan", *summary.Plan)
	assert.Equal(t, 62, summary.Credits[0].RemainingCents)
	assert.Equal(t, time.Date(2026, 12, 4, 18, 0, 0, 0, time.UTC), *summary.Credits[0].ExpiresAt)
	assert.Equal(t, 240, summary.Period.TotalCents)
	assert.Nil(t, summary.SpendAlert)
	assert.Equal(t, "card", *summary.Purchase.Link)
}

func TestBillingErrors(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		header  string
		message string
	}{
		{"server message", http.StatusForbidden, `{"error":"Only admins of acme can change its spend alert."}`, "", "Only admins of acme can change its spend alert."},
		{"problem detail", http.StatusPaymentRequired, `{"detail":"The card was declined."}`, "", "The card was declined."},
		{"no JSON", http.StatusBadGateway, `upstream down`, "", "Fly.io answered 502: upstream down"},
		{"retry after", http.StatusTooManyRequests, `{"error":"Too many requests"}`, "30", "Too many requests"},
		{"errors detail", http.StatusUnprocessableEntity, `{"errors":{"detail":"Unprocessable Entity"}}`, "", "Unprocessable Entity"},
		{"token check 404", http.StatusNotFound, `{"errors":{"detail":"not found"}}`, "", "Only the organization's admins can change its billing, and this token can't. Log in as an admin (fly auth login) and try again"},
		{"route 404", http.StatusNotFound, `{"error":"Spend alerts aren't available for this organization."}`, "", "Spend alerts aren't available for this organization."},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, client := newBillingTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if tt.header != "" {
					w.Header().Set("Retry-After", tt.header)
				}
				w.WriteHeader(tt.status)
				w.Write([]byte(tt.body))
			})

			_, err := client.SetSpendAlert(ctx, "acme", 5000)
			var billingErr *BillingError
			require.ErrorAs(t, err, &billingErr)
			assert.Equal(t, tt.status, billingErr.StatusCode)
			assert.Equal(t, tt.message, billingErr.Message)
			if tt.header != "" {
				assert.Equal(t, 30*time.Second, billingErr.RetryAfter)
			}
			assert.Equal(t, tt.name == "token check 404", billingErr.NoAccess)
		})
	}
}

func TestBillingReadWithNoAccess(t *testing.T) {
	ctx, client := newBillingTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"errors":{"detail":"not found"}}`))
	})

	_, err := client.GetBillingSummary(ctx, "acme")
	var billingErr *BillingError
	require.ErrorAs(t, err, &billingErr)
	assert.True(t, billingErr.NoAccess)
	assert.Equal(t, "This token has no access to the organization's billing", billingErr.Message)
}

func TestBillingRequestsDontFollowRedirects(t *testing.T) {
	var followed []string
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		followed = append(followed, r.Header.Get("Payment-Authorization")+r.Header.Get("Authorization"))
	}))
	t.Cleanup(elsewhere.Close)

	ctx, client := newBillingTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+"/elsewhere", http.StatusFound)
	})

	_, err := client.PayMPP(ctx, "acme", 25, &MPPChallenge{Params: map[string]string{"id": "ch_1"}}, "spt_123")
	var billingErr *BillingError
	require.ErrorAs(t, err, &billingErr)
	assert.Equal(t, http.StatusFound, billingErr.StatusCode)

	_, err = client.GetBillingSummary(ctx, "acme")
	require.ErrorAs(t, err, &billingErr)
	assert.Equal(t, http.StatusFound, billingErr.StatusCode)

	assert.Empty(t, followed)
}

func TestBillingCapsRetryAfter(t *testing.T) {
	ctx, client := newBillingTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "99999999999999999")
		w.WriteHeader(http.StatusTooManyRequests)
	})

	_, err := client.GetBillingSummary(ctx, "acme")
	var billingErr *BillingError
	require.ErrorAs(t, err, &billingErr)
	assert.Equal(t, time.Hour, billingErr.RetryAfter)
}

func TestBillingRequestsAreSentOnce(t *testing.T) {
	requests := map[string]int{}
	ctx, client := newBillingTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		requests[r.Method+" "+r.URL.Path]++
		w.WriteHeader(http.StatusServiceUnavailable)
	})

	_, err := client.SetSpendAlert(ctx, "acme", 5000)
	require.Error(t, err)
	require.Error(t, client.ClearSpendAlert(ctx, "acme"))
	_, err = client.CreateCreditCheckout(ctx, "acme", 5000)
	require.Error(t, err)
	_, err = client.PayMPP(ctx, "acme", 25, &MPPChallenge{Params: map[string]string{"id": "ch_1"}}, "spt_123")
	require.Error(t, err)
	_, err = client.GetBillingSummary(ctx, "acme")
	require.Error(t, err)
	_, err = client.GetSpendAlert(ctx, "acme")
	require.Error(t, err)

	assert.Equal(t, map[string]int{
		"PUT /api/v1/organizations/acme/billing/spend_alert":       1,
		"DELETE /api/v1/organizations/acme/billing/spend_alert":    1,
		"POST /api/v1/organizations/acme/billing/credit_checkouts": 1,
		"POST /api/v1/mpp/credits":                                 1,
		"GET /api/v1/organizations/acme/billing":                   1,
		"GET /api/v1/organizations/acme/billing/spend_alert":       1,
	}, requests, "a 503 is sent once, not retried")
}

func TestBillingCreditWithoutAGrantedAmount(t *testing.T) {
	ctx, client := newBillingTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"organization":"acme","credits":[{"kind":"purchased","name":"Purchased credit","remaining_cents":1500,"granted_cents":null,"expires_at":null}],"purchase":{"checkout":true,"link":null},"unavailable":[]}`))
	})

	summary, err := client.GetBillingSummary(ctx, "acme")
	require.NoError(t, err)
	assert.Nil(t, summary.Credits[0].GrantedCents)
	assert.Equal(t, 1500, summary.Credits[0].RemainingCents)
}

func TestSpendAlertRequests(t *testing.T) {
	var got []string
	ctx, client := newBillingTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.Path)
		assert.Equal(t, "/api/v1/organizations/acme/billing/spend_alert", r.URL.Path)

		switch r.Method {
		case http.MethodPut:
			var in map[string]int
			require.NoError(t, json.NewDecoder(r.Body).Decode(&in))
			assert.Equal(t, map[string]int{"amount_cents": 5000}, in)
			w.Write([]byte(`{"organization":"acme","spend_alert":{"amount_cents":5000,"approaching_cents":4500,"reached":false,"approaching_reached":false}}`))
		default:
			w.Write([]byte(`{"organization":"acme","spend_alert":null}`))
		}
	})

	alert, err := client.SetSpendAlert(ctx, "acme", 5000)
	require.NoError(t, err)
	assert.Equal(t, &SpendAlert{AmountCents: 5000, ApproachingCents: 4500}, alert)

	alert, err = client.GetSpendAlert(ctx, "acme")
	require.NoError(t, err)
	assert.Nil(t, alert)

	require.NoError(t, client.ClearSpendAlert(ctx, "acme"))
	assert.Equal(t, []string{
		"PUT /api/v1/organizations/acme/billing/spend_alert",
		"GET /api/v1/organizations/acme/billing/spend_alert",
		"DELETE /api/v1/organizations/acme/billing/spend_alert",
	}, got)
}

func TestCreditCheckoutForbiddenSaysHowLinkCanPay(t *testing.T) {
	ctx, client := newBillingTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/organizations/acme/billing/credit_checkouts", r.URL.Path)
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"error":"acme can't buy credit by Stripe Checkout.","link":"prepaid"}`))
	})

	_, err := client.CreateCreditCheckout(ctx, "acme", 5000)
	var billingErr *BillingError
	require.ErrorAs(t, err, &billingErr)
	assert.Equal(t, "prepaid", *billingErr.Link)
}

func TestGetBillingUsage(t *testing.T) {
	const body = `{"organization":"acme","start_date":"2026-11-01","end_date":"2026-11-30","group_by":"sprite","filter":{"service":"sprites","app":null,"sprite":"dev"},"usage_cents":12.4,"usage":[{"sprite":"dev","organization":"acme","usage_cents":12.4,"products":[{"product":"Sprites: CPU","quantity":3.2208,"unit":"CPU-hours","unit_price_cents":3.85,"usage_cents":12.4}]}]}`
	calls := 0
	ctx, client := newBillingTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		assert.Equal(t, "/api/v1/organizations/acme/billing/usage", r.URL.Path)
		assert.Equal(t, url.Values{
			"start_date": {"2026-11-01"},
			"end_date":   {"2026-11-30"},
			"group_by":   {"sprite"},
			"sprite":     {"dev"},
		}, r.URL.Query())

		if calls == 1 {
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(http.StatusAccepted)
			w.Write([]byte(`{"status":"pending","days_ready":1,"days_total":30}`))
			return
		}
		w.Write([]byte(body))
	})

	q := BillingUsageQuery{
		From:    time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		To:      time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC),
		GroupBy: "sprite",
		Sprite:  "dev",
	}

	usage, wait, err := client.GetBillingUsage(ctx, "acme", q)
	require.NoError(t, err)
	assert.Nil(t, usage)
	assert.Equal(t, 3*time.Second, wait)

	usage, wait, err = client.GetBillingUsage(ctx, "acme", q)
	require.NoError(t, err)
	assert.Zero(t, wait)
	assert.Equal(t, body, string(usage.Body))

	str := func(s string) *string { return &s }
	num := func(f float64) *float64 { return &f }
	assert.Equal(t, BillingUsageFilter{Service: str("sprites"), Sprite: str("dev")}, usage.Filter)
	assert.Equal(t, 12.4, usage.UsageCents)
	assert.Equal(t, []BillingUsageEntry{{
		Organization: "acme",
		Sprite:       str("dev"),
		UsageCents:   12.4,
		Products: []BillingUsageProduct{
			{Product: "Sprites: CPU", Quantity: num(3.2208), Unit: str("CPU-hours"), UnitPriceCents: num(3.85), UsageCents: 12.4},
		},
	}}, usage.Usage)
}

func TestGetBillingUsageSendsOnlyTheDatesSet(t *testing.T) {
	var queries []url.Values
	ctx, client := newBillingTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.Query())
		w.Write([]byte(`{"organization":"acme","start_date":"2026-12-01","end_date":"2026-12-02","group_by":"service","filter":{},"usage_cents":0,"usage":[]}`))
	})

	day := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	for _, q := range []BillingUsageQuery{{GroupBy: "service"}, {GroupBy: "service", From: day}, {GroupBy: "service", To: day}} {
		_, _, err := client.GetBillingUsage(ctx, "acme", q)
		require.NoError(t, err)
	}

	assert.Equal(t, []url.Values{
		{"group_by": {"service"}},
		{"group_by": {"service"}, "start_date": {"2026-11-20"}},
		{"group_by": {"service"}, "end_date": {"2026-11-20"}},
	}, queries)
}

func testChallengeHeader(t *testing.T) string {
	t.Helper()

	request, err := json.Marshal(map[string]any{
		"amount":      "2500",
		"currency":    "usd",
		"description": "Add $25 of credit to the Fly.io org acme",
		"methodDetails": map[string]any{
			"networkId":          "profile_test_fly",
			"paymentMethodTypes": []string{"card", "link"},
		},
	})
	require.NoError(t, err)

	return `Payment id="abc123", realm="fly.io", method="stripe", intent="charge", request="` +
		base64.RawURLEncoding.EncodeToString(request) +
		`", description="Add $25 of credit to the Fly.io org \"acme\"", expires="2026-11-30T12:10:00Z", header="Payment-Authorization", opaque="eyJvIjoiMSJ9"`
}

func TestParseMPPChallenge(t *testing.T) {
	challenge, err := ParseMPPChallenge([]string{`Bearer realm="x"`, testChallengeHeader(t)})
	require.NoError(t, err)

	assert.Equal(t, 2500, challenge.AmountCents)
	assert.Equal(t, "usd", challenge.Currency)
	assert.Equal(t, "profile_test_fly", challenge.NetworkID)
	assert.Equal(t, time.Date(2026, 11, 30, 12, 10, 0, 0, time.UTC), challenge.Expires)
	assert.Equal(t, `Add $25 of credit to the Fly.io org "acme"`, challenge.Params["description"])
	assert.Equal(t, "Payment-Authorization", challenge.Params["header"])

	_, err = ParseMPPChallenge([]string{`Payment id="x", method="tempo", intent="charge"`})
	assert.ErrorContains(t, err, "didn't send a Stripe payment challenge")
}

func TestMPPPurchase(t *testing.T) {
	header := testChallengeHeader(t)

	ctx, client := newBillingTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/mpp/credits", r.URL.Path)
		assert.Equal(t, "Bearer fo1_test", r.Header.Get("Authorization"))

		var in map[string]string
		require.NoError(t, json.NewDecoder(r.Body).Decode(&in))
		assert.Equal(t, map[string]string{"org_slug": "acme", "amount": "25"}, in)

		credential := r.Header.Get("Payment-Authorization")
		if credential == "" {
			w.Header().Set("WWW-Authenticate", header)
			w.WriteHeader(http.StatusPaymentRequired)
			return
		}

		raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(credential, "Payment "))
		require.NoError(t, err)

		var got struct {
			Challenge map[string]string `json:"challenge"`
			Payload   map[string]string `json:"payload"`
		}
		require.NoError(t, json.Unmarshal(raw, &got))
		assert.Equal(t, "abc123", got.Challenge["id"])
		assert.Equal(t, "eyJvIjoiMSJ9", got.Challenge["opaque"])
		assert.Equal(t, `Add $25 of credit to the Fly.io org "acme"`, got.Challenge["description"])
		assert.Equal(t, map[string]string{"spt": "spt_123"}, got.Payload)

		w.Write([]byte(`{"credit":{"amount_cents":2500,"currency":"usd","payment_intent":"pi_1","status":"added"}}`))
	})

	challenge, err := client.RequestMPPChallenge(ctx, "acme", 25)
	require.NoError(t, err)

	purchase, err := client.PayMPP(ctx, "acme", 25, challenge, "spt_123")
	require.NoError(t, err)
	assert.Equal(t, &MPPPurchase{AmountCents: 2500, Currency: "usd", PaymentIntentID: "pi_1", Status: "added"}, purchase)
}

func TestRequestMPPChallengeRefused(t *testing.T) {
	ctx, client := newBillingTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"error":"This card already paid for 3 Fly.io orgs with no card on file."}`))
	})

	_, err := client.RequestMPPChallenge(ctx, "acme", 25)
	assert.EqualError(t, err, "This card already paid for 3 Fly.io orgs with no card on file.")
}

func TestSpendLimitRequests(t *testing.T) {
	var got []string
	ctx, client := newBillingTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.Path)
		assert.Equal(t, "/api/v1/organizations/acme/billing/spend_limit", r.URL.Path)

		switch r.Method {
		case http.MethodPut:
			var in map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&in))
			assert.Equal(t, map[string]any{"amount_cents": 5000.0, "stop": []any{"sprites"}}, in)
			w.Write([]byte(`{"organization":"acme","spend_limit":{"amount_cents":5000,"stop":["sprites"],"reached":true,"sprites_stopped":true}}`))
		default:
			w.Write([]byte(`{"organization":"acme","spend_limit":null}`))
		}
	})

	limit, err := client.SetSpendLimit(ctx, "acme", 5000, []string{"sprites"})
	require.NoError(t, err)
	assert.Equal(t, &SpendLimit{AmountCents: 5000, Stop: []string{"sprites"}, Reached: true, SpritesStopped: true}, limit)

	limit, err = client.GetSpendLimit(ctx, "acme")
	require.NoError(t, err)
	assert.Nil(t, limit)

	require.NoError(t, client.RemoveSpendLimit(ctx, "acme"))
	assert.Equal(t, []string{
		"PUT /api/v1/organizations/acme/billing/spend_limit",
		"GET /api/v1/organizations/acme/billing/spend_limit",
		"DELETE /api/v1/organizations/acme/billing/spend_limit",
	}, got)
}
