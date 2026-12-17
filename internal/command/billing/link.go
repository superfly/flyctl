package billing

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

var (
	linkCLI          = "link-cli"
	linkApprovalWait = 30 * time.Minute
	linkSPTAttempts  = 5
	linkSPTDelay     = 2 * time.Second

	// Values that go on link-cli's command line, where a Windows .cmd shim lets cmd.exe read & and |.
	linkArg = regexp.MustCompile(`^[A-Za-z0-9_]{1,128}$`)
)

func buyWithLink(ctx context.Context, org *organization, dollars int, spt string) error {
	io := iostreams.FromContext(ctx)
	client := uiexutil.ClientFromContext(ctx)

	challenge, err := requestChallenge(ctx, org, dollars)
	if err != nil {
		return err
	}

	if spt == "" {
		if spt, err = linkSPT(ctx, org, challenge); err != nil {
			return err
		}
		// Link approval can take 30 minutes, longer than a challenge lasts.
		if time.Until(challenge.Expires) < time.Minute {
			if challenge, err = requestChallenge(ctx, org, dollars); err != nil {
				return err
			}
		}
		fmt.Fprintln(io.ErrOut, "Approved. Paying…")
	}

	purchase, err := client.PayMPP(ctx, org.RawSlug, dollars, challenge, spt)
	if err != nil {
		return paymentError(org, err)
	}

	out := &buyOutput{
		Organization:    org.RawSlug,
		Method:          "link",
		AmountCents:     purchase.AmountCents,
		PaymentIntentID: purchase.PaymentIntentID,
	}

	return printCreditResult(ctx, out, org, purchase.Status == "added")
}

func requestChallenge(ctx context.Context, org *organization, dollars int) (*uiex.MPPChallenge, error) {
	challenge, err := uiexutil.ClientFromContext(ctx).RequestMPPChallenge(ctx, org.RawSlug, dollars)
	if err != nil {
		var billingErr *uiex.BillingError
		if errors.As(err, &billingErr) && billingErr.StatusCode == http.StatusForbidden {
			return nil, billingGuidance(org, err)
		}

		return nil, linkError(org, err)
	}

	if challenge.AmountCents != dollars*100 || !strings.EqualFold(challenge.Currency, "usd") {
		return nil, fmt.Errorf("Fly.io asked for %s %s, not the %s you confirmed. Nothing was charged",
			money(challenge.AmountCents), strings.ToUpper(challenge.Currency), money(dollars*100))
	}
	if !linkArg.MatchString(challenge.NetworkID) {
		return nil, errors.New("Fly.io sent a payment request with a network ID flyctl won't use. Nothing was charged")
	}

	return challenge, nil
}

func paymentError(org *organization, err error) error {
	var billingErr *uiex.BillingError
	if errors.As(err, &billingErr) && billingErr.StatusCode < http.StatusInternalServerError {
		return linkError(org, err)
	}

	return fmt.Errorf("Fly.io could not confirm the payment. Don't pay again. Check fly billing credits -o %s in 15 minutes", org.RawSlug)
}

func linkError(org *organization, err error) error {
	var billingErr *uiex.BillingError
	if !errors.As(err, &billingErr) {
		return err
	}

	switch {
	case billingErr.StatusCode == http.StatusTooManyRequests:
		wait := billingErr.RetryAfter
		if wait <= 0 {
			wait = time.Minute
		}

		return fmt.Errorf("Too many purchase attempts for %s. Wait %s, then run the command again. Nothing was charged", org.RawSlug, inWords(wait))
	case billingErr.StatusCode == http.StatusNotFound && !billingErr.NoAccess:
		return fmt.Errorf("%s can't buy credit with Link. Check billing at https://fly.io/dashboard/%s/billing", org.RawSlug, org.RawSlug)
	}

	return err
}

type spendRequest struct {
	ID                 string          `json:"id"`
	Status             string          `json:"status"`
	ApprovalURL        string          `json:"approval_url"`
	SharedPaymentToken json.RawMessage `json:"shared_payment_token"`
}

func (r spendRequest) spt() string {
	var token struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(r.SharedPaymentToken, &token) == nil && token.ID != "" {
		return token.ID
	}

	var id string
	_ = json.Unmarshal(r.SharedPaymentToken, &id)

	return id
}

// link-cli's create exits at pending_approval; only retrieve --include gives the token.
func linkSPT(ctx context.Context, org *organization, challenge *uiex.MPPChallenge) (string, error) {
	path, err := exec.LookPath(linkCLI)
	if err != nil {
		return "", errors.New("Install Link CLI (npm install -g @stripe/link-cli), or pass --spt")
	}

	errOut := iostreams.FromContext(ctx).ErrOut
	amount := money(challenge.AmountCents)
	cents := strconv.Itoa(challenge.AmountCents)

	fmt.Fprintf(errOut, "Asking Link for a %s payment to Fly.io for %s.\n", amount, org.RawSlug)

	request, err := runLink(ctx, path, errOut, "spend-request", "create",
		"--credential-type=shared_payment_token",
		"--network-id="+challenge.NetworkID,
		"--amount="+cents,
		"--currency="+challenge.Currency,
		"--context="+fmt.Sprintf("Buy %s of Fly.io credit for the organization %s. Fly.io adds it to the "+
			"organization's credit balance, which pays for its usage. Requested with flyctl (fly billing credits buy).",
			amount, org.RawSlug),
		"--line-item="+fmt.Sprintf("name:Fly.io credit for %s,unit_amount:%s,quantity:1", org.RawSlug, cents),
		"--total=type:total,display_text:Total,amount:"+cents,
		"--format", "jsonl",
	)
	if err != nil {
		return "", err
	}
	if request.ID == "" {
		return "", errors.New("link-cli gave no spend request. Nothing was charged")
	}
	if !linkArg.MatchString(request.ID) {
		return "", errors.New("link-cli gave a spend request ID flyctl won't use. Nothing was charged")
	}
	if host := httpsHost(request.ApprovalURL); host == "link.com" || strings.HasSuffix(host, ".link.com") {
		fmt.Fprintf(errOut, "Approve it in the Link app: %s  (up to 30 minutes)\n", request.ApprovalURL)
		fmt.Fprintln(errOut, "Agents: run this in the background and show the person the link.")
	} else {
		fmt.Fprintln(errOut, "Approve it in the Link app (up to 30 minutes).")
	}

	deadline := time.Now().Add(linkApprovalWait)
	for request.Status == "created" || request.Status == "pending_approval" {
		left := time.Until(deadline)
		if left <= 0 {
			return "", errors.New("Link approval didn't come in 30 minutes. Nothing was charged")
		}

		if request, err = runLink(ctx, path, errOut, "spend-request", "retrieve", request.ID,
			"--interval=2",
			"--max-attempts="+strconv.Itoa(int(math.Ceil(left.Seconds()/2))),
			"--timeout="+strconv.Itoa(int(math.Ceil(left.Seconds()))),
			"--format", "json",
		); err != nil {
			return "", err
		}
	}
	if request.Status != "approved" {
		return "", fmt.Errorf("Link didn't approve the payment (status: %s). Nothing was charged", request.Status)
	}

	for attempt := 1; ; attempt++ {
		withToken, err := runLink(ctx, path, errOut, "spend-request", "retrieve", request.ID,
			"--include=shared_payment_token", "--format", "json")
		if err == nil && withToken.spt() != "" {
			return withToken.spt(), nil
		}
		if attempt == linkSPTAttempts {
			return "", errors.New("Link approved the payment but gave no payment token. Nothing was charged")
		}

		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(linkSPTDelay):
		}
	}
}

func runLink(ctx context.Context, path string, errOut io.Writer, args ...string) (spendRequest, error) {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Stderr = errOut
	stdout, runErr := cmd.Output()

	var request spendRequest
	var message string
	dec := json.NewDecoder(bytes.NewReader(stdout))
	for {
		var value json.RawMessage
		if dec.Decode(&value) != nil {
			break
		}

		// --format jsonl wraps each value and error in an envelope; --format json prints them bare.
		var line struct {
			Type    string                   `json:"type"`
			Data    json.RawMessage          `json:"data"`
			Message string                   `json:"message"`
			Error   struct{ Message string } `json:"error"`
		}
		if json.Unmarshal(value, &line) == nil {
			message = cmp.Or(line.Error.Message, line.Message, message)
			if line.Type == "chunk" {
				value = line.Data
			}
		}

		var items []spendRequest
		if json.Unmarshal(value, &items) != nil {
			var item spendRequest
			if json.Unmarshal(value, &item) != nil {
				continue
			}
			items = []spendRequest{item}
		}
		for _, item := range items {
			if item.ID != "" {
				request.ID = item.ID
			}
			if item.Status != "" {
				request.Status = item.Status
			}
			if item.ApprovalURL != "" {
				request.ApprovalURL = item.ApprovalURL
			}
			if len(item.SharedPaymentToken) > 0 && string(item.SharedPaymentToken) != "null" {
				request.SharedPaymentToken = item.SharedPaymentToken
			}
		}
	}

	if runErr != nil && message != "" {
		return request, fmt.Errorf("link-cli failed: %s. Nothing was charged", strings.TrimSuffix(message, "."))
	}
	if runErr != nil {
		return request, fmt.Errorf("link-cli failed: %w. Nothing was charged", runErr)
	}

	return request, nil
}

func httpsHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || strings.HasSuffix(u.Host, ":") {
		return ""
	}

	return strings.ToLower(u.Hostname())
}
