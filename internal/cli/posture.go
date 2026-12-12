// Package cli is the command line kest and kestci share. A shared command is built once here and registered on
// both binaries; the binaries differ only in the Posture they pass, never in a command's name, arguments or flags.
package cli

import (
	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/swoop"
)

// Binary names, as drift exclusions' only: spells them.
const (
	Kest   = "kest"
	KestCI = "kestci"
)

// Posture is what differs between kest and kestci on a shared command: name matching, credentials, guards and prompts.
// Fields are read when a command runs, after the binary's root has loaded config.
type Posture struct {
	// Binary is Kest or KestCI.
	Binary string
	// Config returns the loaded config.
	Config func() *config.Config
	// Environment returns the -e/--environment value.
	Environment func() string
	// Preflight runs before a shared command does anything, e.g. kestci's CI check. Nil skips it.
	Preflight func() error
	// BaseDir is where terraform roots are discovered.
	BaseDir func() (string, error)
	// Discover finds and enriches the roots under baseDir.
	Discover func(baseDir string) ([]swoop.Root, error)
	// Login refreshes credentials for an AWS profile before a command reads a cluster or plans. Nil means credentials are ambient.
	Login func(profile string) error
	// Ask puts a yes/no question to the user before acting on a loose name match. Nil means the posture never asks and refuses loose matches.
	Ask func(question string) bool
}

// CI reports whether this is the kestci posture.
func (p Posture) CI() bool { return p.Binary == KestCI }

// Ambient reports whether credentials come from the environment rather than a resolved profile.
func (p Posture) Ambient() bool { return p.Login == nil }

func (p Posture) preflight() error {
	if p.Preflight == nil {
		return nil
	}
	return p.Preflight()
}

// login refreshes each distinct non-empty profile once, before parallel work could each prompt.
func (p Posture) login(profiles []string) error {
	if p.Login == nil {
		return nil
	}
	seen := map[string]bool{"": true}
	for _, prof := range profiles {
		if seen[prof] {
			continue
		}
		seen[prof] = true
		if err := p.Login(prof); err != nil {
			return err
		}
	}
	return nil
}
