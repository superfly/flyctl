package uiex

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// MPPChallenge is a `Payment` challenge (https://paymentauth.org).
type MPPChallenge struct {
	// Params are the challenge as received, echoed back in the credential.
	Params      map[string]string
	AmountCents int
	Currency    string
	NetworkID   string
	Description string
	Expires     time.Time
}

type MPPPurchase struct {
	AmountCents     int    `json:"amount_cents"`
	Currency        string `json:"currency"`
	PaymentIntentID string `json:"payment_intent"`
	// Status is "added", or "pending" when Fly.io adds the credit shortly.
	Status string `json:"status"`
}

type mppPurchaseRequest struct {
	OrgSlug string `json:"org_slug"`
	Amount  string `json:"amount"`
}

func (c *Client) RequestMPPChallenge(ctx context.Context, orgSlug string, dollars int) (*MPPChallenge, error) {
	res, err := c.mppRequest(ctx, orgSlug, dollars, "", "")
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusPaymentRequired {
		return nil, billingError(res)
	}

	return ParseMPPChallenge(res.Header.Values("WWW-Authenticate"))
}

func (c *Client) PayMPP(ctx context.Context, orgSlug string, dollars int, challenge *MPPChallenge, spt string) (*MPPPurchase, error) {
	credential, err := json.Marshal(map[string]any{
		"challenge": challenge.Params,
		"payload":   map[string]string{"spt": spt},
	})
	if err != nil {
		return nil, err
	}

	header := challenge.Params["header"]
	if header == "" {
		header = "Payment-Authorization"
	}

	res, err := c.mppRequest(ctx, orgSlug, dollars, header, "Payment "+base64.RawURLEncoding.EncodeToString(credential))
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		return nil, billingError(res)
	}

	var out struct {
		Credit MPPPurchase `json:"credit"`
	}
	if err := json.Unmarshal(res.Body, &out); err != nil {
		return nil, fmt.Errorf("failed to decode response, please try again: %w", err)
	}

	return &out.Credit, nil
}

func (c *Client) mppRequest(ctx context.Context, orgSlug string, dollars int, header, credential string) (*billingResponse, error) {
	in := mppPurchaseRequest{OrgSlug: orgSlug, Amount: strconv.Itoa(dollars)}
	var opts []func(*http.Request)
	if credential != "" {
		opts = append(opts, withHeader(header, credential))
	}

	return c.billingRequest(ctx, http.MethodPost, "/api/v1/mpp/credits", in, opts...)
}

func ParseMPPChallenge(values []string) (*MPPChallenge, error) {
	for _, value := range values {
		for _, params := range parsePaymentChallenges(value) {
			if params["method"] != "stripe" || params["intent"] != "charge" {
				continue
			}

			raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(params["request"], "="))
			if err != nil {
				return nil, fmt.Errorf("Fly.io sent a payment challenge flyctl can't read: %w", err)
			}

			var request struct {
				Amount        string `json:"amount"`
				Currency      string `json:"currency"`
				Description   string `json:"description"`
				MethodDetails struct {
					NetworkID string `json:"networkId"`
				} `json:"methodDetails"`
			}
			if err := json.Unmarshal(raw, &request); err != nil {
				return nil, fmt.Errorf("Fly.io sent a payment challenge flyctl can't read: %w", err)
			}

			amount, err := strconv.Atoi(request.Amount)
			if err != nil {
				return nil, fmt.Errorf("Fly.io sent a payment challenge with no amount")
			}

			challenge := &MPPChallenge{
				Params:      params,
				AmountCents: amount,
				Currency:    request.Currency,
				NetworkID:   request.MethodDetails.NetworkID,
				Description: request.Description,
			}
			if expires, err := time.Parse(time.RFC3339, params["expires"]); err == nil {
				challenge.Expires = expires
			}

			return challenge, nil
		}
	}

	return nil, errors.New("Fly.io didn't send a Stripe payment challenge")
}

func parsePaymentChallenges(header string) []map[string]string {
	var (
		challenges []map[string]string
		current    map[string]string
		s          = header
	)

	for {
		s = strings.TrimLeft(s, " \t,")
		if s == "" {
			break
		}

		token := s
		if i := strings.IndexAny(s, " \t=,"); i >= 0 {
			token = s[:i]
		}
		rest := s[len(token):]

		if !strings.HasPrefix(strings.TrimLeft(rest, " \t"), "=") {
			// A scheme name starts a new challenge.
			current = nil
			if strings.EqualFold(token, "Payment") {
				current = map[string]string{}
				challenges = append(challenges, current)
			}
			s = rest

			continue
		}

		rest = strings.TrimLeft(strings.TrimLeft(rest, " \t")[1:], " \t")
		var value string
		if strings.HasPrefix(rest, `"`) {
			var b strings.Builder
			i := 1
			for ; i < len(rest) && rest[i] != '"'; i++ {
				if rest[i] == '\\' && i+1 < len(rest) {
					i++
				}
				b.WriteByte(rest[i])
			}
			value = b.String()
			s = rest[min(i+1, len(rest)):]
		} else {
			end := strings.IndexAny(rest, " \t,")
			if end < 0 {
				end = len(rest)
			}
			value, s = rest[:end], rest[end:]
		}

		if current != nil {
			current[strings.ToLower(token)] = value
		}
	}

	return challenges
}
