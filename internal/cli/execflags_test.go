package cli

import (
	"slices"
	"testing"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/spf13/cobra"
)

func TestExecutorFlagsSet_Wait(t *testing.T) {
	for args, want := range map[string][]string{
		"":             nil,
		"--wait":       {"wait"},
		"--wait=true":  {"wait"},
		"--wait=false": {"wait", config.NoWaitFlag},
	} {
		c := &cobra.Command{Use: "deploy", RunE: func(*cobra.Command, []string) error { return nil }}
		c.Flags().Bool("wait", true, "")
		var argv []string
		if args != "" {
			argv = []string{args}
		}
		if err := c.ParseFlags(argv); err != nil {
			t.Fatal(err)
		}
		if got := ExecutorFlagsSet(c, nil); !slices.Equal(got, want) {
			t.Errorf("%q: %v, want %v", args, got, want)
		}
	}
}
