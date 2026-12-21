package flag

import (
	"testing"
	"time"

	"github.com/spf13/cobra"
)

func TestDurationAllowBareSeconds(t *testing.T) {
	for _, tc := range []struct {
		arg  string
		want time.Duration
	}{
		{"30", 30 * time.Second},
		{"30s", 30 * time.Second},
		{"2m", 2 * time.Minute},
		{"0", 0},
	} {
		cmd := &cobra.Command{Use: "test"}
		Add(cmd, Duration{Name: "timeout", AllowBareSeconds: true})
		if err := cmd.Flags().Set("timeout", tc.arg); err != nil {
			t.Fatalf("Set(%q): %v", tc.arg, err)
		}
		got, err := cmd.Flags().GetDuration("timeout")
		if err != nil {
			t.Fatalf("GetDuration after Set(%q): %v", tc.arg, err)
		}
		if got != tc.want {
			t.Errorf("--timeout %s = %v, want %v", tc.arg, got, tc.want)
		}
		if typ := cmd.Flags().Lookup("timeout").Value.Type(); typ != "duration" {
			t.Errorf("--timeout type = %q, want duration", typ)
		}
	}

	cmd := &cobra.Command{Use: "test"}
	Add(cmd, Duration{Name: "timeout", AllowBareSeconds: true})
	if err := cmd.Flags().Set("timeout", "soon"); err == nil {
		t.Error("Set(\"soon\") succeeded, want an error")
	}
}
