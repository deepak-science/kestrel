package cli

import (
	"github.com/deepak-science/kestrel/internal/deploy"
	"github.com/spf13/cobra"
)

// SaveFlag registers diff --save[=<file>], on diff and on deploy (for deploy --diff).
func SaveFlag(c *cobra.Command, file *string) {
	c.Flags().StringVar(file, "save", "", "nixos deploys: keep the system the diff built for deploy --saved: write its store path, the commit, the inputs' fingerprint and the host's machine-id to `file` (default "+deploy.SavedDefault+" in the project), and root the path on the host, replacing the root an earlier --save made")
	c.Flags().Lookup("save").NoOptDefVal = deploy.SavedDefault
}

// SavedFlag registers deploy --saved[=<file>].
func SavedFlag(c *cobra.Command, file *string) {
	c.Flags().StringVar(file, "saved", "", "nixos deploys: switch to the system a diff --save kept in `file` (default "+deploy.SavedDefault+" in the project), without evaluating again; refused when the host isn't the one it was saved on or no longer has the path, or the inputs' fingerprint changed")
	c.Flags().Lookup("saved").NoOptDefVal = deploy.SavedDefault
}
