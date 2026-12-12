package cmd

import (
	"os"

	"github.com/deepak-science/kestrel/internal/cli"
	"github.com/deepak-science/kestrel/internal/swoop"
	"github.com/spf13/cobra"
)

var (
	swoopVersionsJSON  bool
	swoopVersionsCheck bool
)

// swoopVersionsCmd is the earlier spelling of `kest versions --only terraform`, kept working for scripts. Its --json is the bare root report.
var swoopVersionsCmd = &cobra.Command{
	Use:        "versions [target]",
	Short:      "Show pinned tool and locked provider versions across roots (see kest versions)",
	Hidden:     true,
	Deprecated: `use 'kest versions' (its --json puts this report under "roots")`,
	Args:       cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		target := ""
		if len(args) > 0 {
			target = args[0]
		}
		report, err := posture.RootVersions(target, swoopDir)
		if err != nil {
			return err
		}
		if swoopVersionsJSON {
			if err := swoop.PrintVersionsJSON(os.Stdout, report); err != nil {
				return err
			}
		} else {
			cli.PrintRootVersions(report)
		}
		if !swoopVersionsCheck {
			return nil
		}
		return cli.CheckRootVersions(cmd, cfg, report)
	},
}

func init() {
	swoopVersionsCmd.Flags().StringVar(&swoopDir, "dir", "", "filter by top-level directory")
	swoopVersionsCmd.Flags().BoolVar(&swoopVersionsJSON, "json", false, "print the report as a JSON document")
	swoopVersionsCmd.Flags().BoolVar(&swoopVersionsCheck, "check", false, "exit 1 on a failed check: skew, unless terraform.version_checks says otherwise")
	swoopVersionsCmd.ValidArgsFunction = completeSwoopRoots
	_ = swoopVersionsCmd.RegisterFlagCompletionFunc("dir", completeSwoopDirs)
	swoopCmd.AddCommand(swoopVersionsCmd)
}
