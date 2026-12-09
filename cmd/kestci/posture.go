package main

import (
	"fmt"

	"github.com/deepak-science/kestrel/internal/cli"
	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/swoop"
)

// posture is kestci's side of the shared command line: ambient credentials and the CI check.
var posture = cli.Posture{
	Binary:      cli.KestCI,
	Config:      func() *config.Config { return cfg },
	Environment: func() string { return environment },
	Preflight:   requireCI,
	BaseDir:     ciResolveBaseDir,
	Discover: func(baseDir string) ([]swoop.Root, error) {
		roots, err := swoop.Discover(baseDir)
		if err != nil {
			return nil, fmt.Errorf("discovering roots: %w", err)
		}
		swoop.EnrichWithAccountIDs(roots, baseDir)
		return roots, nil
	},
}

func init() {
	for _, c := range cli.NewSharedCmds(posture) {
		rootCmd.AddCommand(c)
	}
}
