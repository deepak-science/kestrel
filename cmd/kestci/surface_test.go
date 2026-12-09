package main

import (
	"testing"

	kest "github.com/deepak-science/kestrel/cmd"
	"github.com/deepak-science/kestrel/internal/cli"
)

// The shared commands keep one command line across both binaries; see cli.Shared and cli.PostureFlags.
func TestSharedSurface(t *testing.T) {
	for _, d := range cli.SurfaceDiff(kest.Root(), rootCmd) {
		t.Error(d)
	}
}
