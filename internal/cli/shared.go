package cli

import "github.com/spf13/cobra"

// NewSharedCmds builds every command kest and kestci share, for one binary's root.
func NewSharedCmds(p Posture) []*cobra.Command {
	return []*cobra.Command{NewDriftCmd(p), NewVersionsCmd(p), NewSnapshotCmd(p), NewListCmd(p), NewStatusCmd(p)}
}
