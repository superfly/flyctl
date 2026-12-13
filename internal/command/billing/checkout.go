package billing

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/skratchdot/open-golang/open"

	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

var (
	checkoutWait     = 15 * time.Minute
	checkoutInterval = 2 * time.Second
	openURL          = open.Run
)

func buyWithCheckout(ctx context.Context, org *organization, dollars int) error {
	io := iostreams.FromContext(ctx)
	client := uiexutil.ClientFromContext(ctx)

	checkout, err := client.CreateCreditCheckout(ctx, org.RawSlug, dollars*100)
	if err != nil {
		var billingErr *uiex.BillingError
		if errors.As(err, &billingErr) && billingErr.StatusCode == http.StatusForbidden {
			if linkAvailable(billingErr.Link) && slices.Contains(linkAmounts, dollars) {
				return fmt.Errorf("%w Pay with Link: fly billing credits buy %d -o %s --pay-with link", err, dollars, org.RawSlug)
			}

			return billingGuidance(org, err)
		}

		return err
	}
	if httpsHost(checkout.URL) != "checkout.stripe.com" {
		return fmt.Errorf("Fly.io gave a payment page that isn't on checkout.stripe.com, so flyctl won't show it. "+
			"Nothing was charged. Buy at https://fly.io/dashboard/%s/billing", org.RawSlug)
	}

	out := &buyOutput{
		Organization: org.RawSlug,
		Method:       "checkout",
		AmountCents:  dollars * 100,
		Credit:       "awaiting_payment",
		CheckoutID:   checkout.ID,
		CheckoutURL:  checkout.URL,
		ExpiresAt:    checkout.ExpiresAt,
	}

	if flag.GetBool(ctx, "no-wait") {
		if config.FromContext(ctx).JSONOutput {
			return render.JSON(io.Out, out)
		}
		fmt.Fprintf(io.Out, "Pay on this Stripe page: %s\n", checkout.URL)
		fmt.Fprintf(io.Out, "Then check the credit with: fly billing credits -o %s\n", org.RawSlug)

		return nil
	}

	if openURL(checkout.URL) != nil {
		fmt.Fprintf(io.ErrOut, "Pay on this Stripe page: %s\n", checkout.URL)
	} else {
		fmt.Fprintf(io.ErrOut, "Opening %s\n", checkout.URL)
	}
	fmt.Fprintf(io.ErrOut, "Waiting for the payment (up to %s, Ctrl-C to stop; the page stays valid).\n", inWords(checkoutWait))

	stopped := fmt.Errorf("Stopped waiting for the payment. If you pay on the open page, Fly.io still adds the credit, "+
		"so don't start another purchase. Check fly billing credits -o %s", org.RawSlug)
	deadline := time.Now().Add(checkoutWait)
	var paidAt time.Time
	for {
		select {
		case <-ctx.Done():
			return stopped
		case <-time.After(checkoutInterval):
		}

		status, err := client.GetCreditCheckout(ctx, org.RawSlug, checkout.ID)
		switch {
		case err != nil:
		case status.Credit == "added":
			return printCreditResult(ctx, out, org, true)
		case status.Status == "expired":
			return errors.New("The payment page expired. Nothing was charged")
		case status.Status == "complete" && paidAt.IsZero():
			paidAt = time.Now()
		}

		switch {
		case !paidAt.IsZero() && time.Since(paidAt) >= creditWait:
			return printCreditResult(ctx, out, org, false)
		case paidAt.IsZero() && time.Now().After(deadline):
			return stopped
		}
	}
}
