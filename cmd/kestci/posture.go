package main

import (
	"github.com/deepak-science/kestrel/internal/cli"
	"github.com/deepak-science/kestrel/internal/config"
)

// posture is kestci's side of the shared command line: ambient credentials and the CI check.
var posture = cli.Posture{
	Binary:      cli.KestCI,
	Config:      func() *config.Config { return cfg },
	Environment: func() string { return environment },
	Preflight:   requireCI,
	BaseDir:     ciResolveBaseDir,
	Discover:    cli.DiscoverRoots,
}

func init() {
	for _, c := range cli.NewSharedCmds(posture) {
		rootCmd.AddCommand(c)
	}
}
