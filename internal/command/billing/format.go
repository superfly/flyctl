package billing

import (
	"fmt"
	"time"

	"github.com/dustin/go-humanize"

	"github.com/superfly/flyctl/gql"
)

func money(cents int) string {
	sign := ""
	if cents < 0 {
		sign, cents = "-", -cents
	}
	return fmt.Sprintf("%s$%s.%02d", sign, humanize.Comma(int64(cents/100)), cents%100)
}

func date(t time.Time) string {
	return t.Format("Jan 2, 2006")
}

func statusText(status gql.BillingStatus) string {
	switch status {
	case gql.BillingStatusCurrent:
		return "Current"
	case gql.BillingStatusTrialActive:
		return "Starter Credit"
	case gql.BillingStatusTrialEnded:
		return "Starter Credit ended: add a card or buy credit"
	case gql.BillingStatusSourceRequired:
		return "Payment method required"
	case gql.BillingStatusPastDue, gql.BillingStatusDelinquent:
		return "Overdue invoices"
	case gql.BillingStatusCreditsExhausted, gql.BillingStatusPrepaidCreditsExhausted:
		return "Out of credit. Machines are stopped."
	case gql.BillingStatusSpendLimitReached:
		return "Spend limit reached. Sprites are stopped."
	case gql.BillingStatusSuspended, gql.BillingStatusBillingSuspended:
		return "Suspended"
	default:
		return string(status)
	}
}

// Bought credit lifts only this cut-off; a Free org at its cap waits for an upgrade or the 1st.
func outOfPrepaidCredit(status gql.BillingStatus) bool {
	return status == gql.BillingStatusPrepaidCreditsExhausted
}

func inWords(d time.Duration) string {
	if d >= 2*time.Minute && d%time.Minute == 0 {
		return fmt.Sprintf("%d minutes", int(d/time.Minute))
	}

	return fmt.Sprintf("%d seconds", int(d.Round(time.Second)/time.Second))
}
