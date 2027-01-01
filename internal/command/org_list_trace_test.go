package command

import (
	"testing"

	"github.com/spf13/cobra"
)

// Ensure only the preflight verification opts in to organization list tracing.
func TestPreflightOrgListWorkflow(t *testing.T) {
	root := &cobra.Command{Use: "fly"}
	orgs := &cobra.Command{Use: "orgs"}
	root.AddCommand(orgs)
	list := &cobra.Command{Use: "list"}
	orgs.AddCommand(list)
	for _, tc := range []struct{ value, want string }{{"", ""}, {"1", "cmd.orgs.list"}} {
		t.Setenv("FLY_PREFLIGHT_ORG_CHECK", tc.value)
		if got := workflowCommand(list); got != tc.want {
			t.Fatalf("workflow = %q, want %q", got, tc.want)
		}
	}
}
