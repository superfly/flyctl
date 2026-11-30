package billing

import (
	"context"
	"errors"
	"fmt"
	"net/http"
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
		if errors.As(err, &billingErr) && billingErr.StatusCode == http.StatusForbidden && billingErr.Link != nil {
			return fmt.Errorf("%s Pay with Link: fly billing credits buy 25 -o %s --pay-with link", billingErr.Message, org.RawSlug)
		}
		return err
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

	if err := openURL(checkout.URL); err != nil {
		fmt.Fprintf(io.ErrOut, "Pay on this Stripe page: %s\n", checkout.URL)
	} else {
		fmt.Fprintf(io.ErrOut, "Opening %s\n", checkout.URL)
	}
	fmt.Fprintf(io.ErrOut, "Waiting for the payment (up to %s, Ctrl-C to stop; the page stays valid).\n", checkoutWait)

	deadline := time.Now().Add(checkoutWait)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(checkoutInterval):
		}

		status, err := client.GetCreditCheckout(ctx, org.RawSlug, checkout.ID)
		if err != nil {
			return err
		}

		switch {
		case status.Status == "expired":
			return errors.New("The payment page expired. Nothing was charged")
		case status.Credit == "added", status.Status == "complete":
			after, added := waitForCredit(ctx, org, out.AmountCents)
			return printCreditResult(ctx, out, org, after, added)
		case time.Now().After(deadline):
			return errors.New("No payment yet. If you pay later, the credit is still added")
		}
	}
}
