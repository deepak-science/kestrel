package cmd

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/deepak-science/kestrel/internal/swoop"
	"github.com/spf13/cobra"
)

var (
	swoopVersionsJSON  bool
	swoopVersionsCheck bool
)

var swoopVersionsCmd = &cobra.Command{
	Use:   "versions [target]",
	Short: "Show pinned tool and locked provider versions across roots, with skew",
	Long: `Read each root's version-pin file (.opentofu-version or .terraform-version)
and .terraform.lock.hcl, and print one row per version in use. A tool or
provider that roots hold at more than one version is skew, and its row names
the roots off the most common version. Roots with no pin file or no lock file
get a row of their own. A row names at most five roots; --json has them all.

Read from files alone: nothing is initialised and no registry is asked what is
newest. Target and --dir narrow the roots as for swoop list.

--check exits 1 when anything skews. terraform.version_checks in config picks
what it fails on, from skew, pin (a root with no pin) and lock (no lock file).`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		baseDir, err := resolveBaseDir()
		if err != nil {
			return err
		}
		roots, err := swoop.Discover(baseDir)
		if err != nil {
			return fmt.Errorf("discovering roots: %w", err)
		}
		if swoopDir != "" {
			roots = swoop.ResolveByDir(roots, swoopDir)
		}
		if len(args) > 0 {
			roots = swoop.Resolve(roots, args[0])
		}

		report, err := swoop.Versions(roots, cfg.TerraformCommand())
		if err != nil {
			return err
		}
		if swoopVersionsJSON {
			if err := swoop.PrintVersionsJSON(os.Stdout, report); err != nil {
				return err
			}
		} else if len(roots) == 0 {
			fmt.Fprintln(os.Stderr, "No matching roots found.")
		} else {
			swoop.PrintVersions(os.Stdout, report)
			if notes := swoop.VersionNotes(report); len(notes) > 0 {
				fmt.Fprintln(os.Stderr, "\n"+strings.Join(notes, "\n"))
			}
		}

		if !swoopVersionsCheck {
			return nil
		}
		failed, err := report.Failed(cfg.Terraform.VersionChecks)
		if err != nil {
			return err
		}
		if len(failed) > 0 {
			cmd.SilenceUsage = true
			return errors.New(strings.Join(failed, "; "))
		}
		return nil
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
