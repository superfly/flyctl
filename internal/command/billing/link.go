package billing

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strconv"
	"sync"
	"time"

	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

var linkCLI = "link-cli"

func buyWithLink(ctx context.Context, org *organization, dollars int, spt string) error {
	io := iostreams.FromContext(ctx)
	client := uiexutil.ClientFromContext(ctx)

	challenge, err := client.RequestMPPChallenge(ctx, org.RawSlug, dollars)
	if err != nil {
		return linkError(org, err)
	}

	if spt == "" {
		if spt, err = linkSPT(ctx, org, challenge); err != nil {
			return err
		}
		// Link approval can take 30 minutes, longer than a challenge lasts.
		if time.Until(challenge.Expires) < time.Minute {
			if challenge, err = client.RequestMPPChallenge(ctx, org.RawSlug, dollars); err != nil {
				return linkError(org, err)
			}
		}
		fmt.Fprintln(io.ErrOut, "Approved. Paying…")
	}

	purchase, err := client.PayMPP(ctx, org.RawSlug, dollars, challenge, spt)
	if err != nil {
		return linkError(org, err)
	}

	out := &buyOutput{
		Organization:    org.RawSlug,
		Method:          "link",
		AmountCents:     purchase.AmountCents,
		PaymentIntentID: purchase.PaymentIntentID,
	}

	after, added := waitForCredit(ctx, org, purchase.AmountCents)

	return printCreditResult(ctx, out, org, after, added)
}

func linkError(org *organization, err error) error {
	var billingErr *uiex.BillingError
	if !errors.As(err, &billingErr) {
		return err
	}

	switch billingErr.StatusCode {
	case http.StatusTooManyRequests:
		return fmt.Errorf("%s. Wait %s, then run the command again. Nothing was charged", billingErr.Message, billingErr.RetryAfter)
	case http.StatusInternalServerError:
		return fmt.Errorf("Fly.io could not confirm the payment. Don't pay again. Check fly billing credits -o %s in 15 minutes", org.RawSlug)
	case http.StatusNotFound:
		return fmt.Errorf("%s can't buy credit with Link. Run with --pay-with checkout, or buy at https://fly.io/dashboard/%s/billing", org.RawSlug, org.RawSlug)
	}

	return err
}

func linkSPT(ctx context.Context, org *organization, challenge *uiex.MPPChallenge) (string, error) {
	path, err := exec.LookPath(linkCLI)
	if err != nil {
		return "", errors.New("Install Link CLI (npm install -g @stripe/link-cli), or pass --spt")
	}

	// os/exec copies stderr on a goroutine unless it is an *os.File.
	errOut := &lockedWriter{w: iostreams.FromContext(ctx).ErrOut}
	amount := money(challenge.AmountCents)
	cents := strconv.Itoa(challenge.AmountCents)

	fmt.Fprintf(errOut, "Asking Link for a %s payment to Fly.io for %s.\n", amount, org.RawSlug)

	cmd := exec.CommandContext(ctx, path, "spend-request", "create",
		"--credential-type", "shared_payment_token",
		"--network-id", challenge.NetworkID,
		"--amount", cents,
		"--currency", challenge.Currency,
		"--context", fmt.Sprintf("Buy %s of Fly.io credit for the organization %s. Fly.io adds it to the "+
			"organization's credit balance, which pays for its usage. Requested with flyctl (fly billing credits buy).",
			amount, org.RawSlug),
		"--line-item", fmt.Sprintf("name:Fly.io credit for %s,unit_amount:%s,quantity:1", org.RawSlug, cents),
		"--total", "type:total,display_text:Total,amount:"+cents,
		"--format", "jsonl",
	)
	cmd.Stderr = errOut

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("couldn't run link-cli: %w", err)
	}

	var spt, status string
	shown := false
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		var out struct {
			Status             string `json:"status"`
			ApprovalURL        string `json:"approval_url"`
			SharedPaymentToken struct {
				ID string `json:"id"`
			} `json:"shared_payment_token"`
		}
		if json.Unmarshal(scanner.Bytes(), &out) != nil {
			continue
		}
		if out.ApprovalURL != "" && !shown {
			fmt.Fprintf(errOut, "Approve it in the Link app: %s  (up to 30 minutes)\n", out.ApprovalURL)
			fmt.Fprintln(errOut, "Agents: run this in the background and show the person the link.")
			shown = true
		}
		if out.Status != "" {
			status = out.Status
		}
		if out.SharedPaymentToken.ID != "" {
			spt = out.SharedPaymentToken.ID
		}
	}

	waitErr := cmd.Wait()
	switch {
	case spt != "":
		return spt, nil
	case waitErr != nil:
		return "", fmt.Errorf("link-cli failed: %w. Nothing was charged", waitErr)
	case status != "":
		return "", fmt.Errorf("Link didn't approve the payment (status: %s). Nothing was charged", status)
	default:
		return "", errors.New("Link didn't approve the payment. Nothing was charged")
	}
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.w.Write(p)
}
