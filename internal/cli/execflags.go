package cli

import (
	"github.com/deepak-science/kestrel/internal/config"
	"github.com/spf13/cobra"
)

// ExecutorFlagsSet lists the executor flags the user gave c, plus config.ArgsFlag when there are args after --.
// A flag left at its default is not listed, so a default such as --wait=true is never checked against a kind.
func ExecutorFlagsSet(c *cobra.Command, extra []string) []string {
	var set []string
	for _, f := range config.ExecutorFlags() {
		if f == config.ArgsFlag {
			if len(extra) > 0 {
				set = append(set, f)
			}
			continue
		}
		if c.Flags().Changed(f) {
			set = append(set, f)
		}
	}
	return set
}
