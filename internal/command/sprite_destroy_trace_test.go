package command

import (
	"testing"

	"github.com/spf13/cobra"
)

// Ensure destroy aliases start a workflow, without turning other Sprite commands into delete attempts.
func TestSpriteDestroyWorkflow(t *testing.T) {
	root := &cobra.Command{Use: "fly"}
	sprites := &cobra.Command{Use: "sprites"}
	root.AddCommand(sprites)
	sprites.AddCommand(&cobra.Command{Use: "destroy", Aliases: []string{"delete", "rm"}}, &cobra.Command{Use: "list"})
	for _, alias := range []string{"destroy", "delete", "rm", "list"} {
		cmd, _, err := root.Find([]string{"sprites", alias})
		if err != nil {
			t.Fatal(err)
		}
		want := "cmd.sprites.destroy"
		if alias == "list" {
			want = ""
		}
		if got := workflowCommand(cmd); got != want {
			t.Fatalf("%s: got %q, want %q", alias, got, want)
		}
	}
}
