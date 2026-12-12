package cmd

import (
	"github.com/deepak-science/kestrel/internal/cli"
	"github.com/deepak-science/kestrel/internal/config"
)

// posture is kest's side of the shared command line: resolved profiles, SSO login, and discovery with git status.
var posture = cli.Posture{
	Binary:      cli.Kest,
	Config:      func() *config.Config { return cfg },
	Environment: func() string { return environment },
	BaseDir:     resolveBaseDir,
	Discover:    discoverRoots,
	Login:       ensureSSOSession,
	Ask:         askProceed,
}

func init() {
	for _, c := range cli.NewSharedCmds(posture) {
		c.GroupID = "deploy"
		rootCmd.AddCommand(c)
	}
}
