package cli

import (
	"github.com/deepak-science/kestrel/internal/config"
	"github.com/spf13/cobra"
)

// ExecutorFlagsSet lists the executor flags the user gave c, plus config.ArgsFlag when there are args after --,
// and config.NoWaitFlag beside "wait" when --wait was given false.
// A flag left at its default is not listed, so a default such as --wait=true is never checked against a kind.
func ExecutorFlagsSet(c *cobra.Command, extra []string) []string {
	var set []string
	for _, f := range config.ExecutorFlags() {
		switch f {
		case config.ArgsFlag:
			if len(extra) > 0 {
				set = append(set, f)
			}
			continue
		case config.NoWaitFlag:
			if c.Flags().Changed("wait") {
				if wait, err := c.Flags().GetBool("wait"); err == nil && !wait {
					set = append(set, f)
				}
			}
			continue
		}
		if c.Flags().Changed(f) {
			set = append(set, f)
		}
	}
	return set
}
