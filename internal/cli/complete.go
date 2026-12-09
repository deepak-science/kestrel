package cli

import (
	"github.com/deepak-science/kestrel/internal/swoop"
	"github.com/spf13/cobra"
)

func (p Posture) completeDeploys(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 || p.Config() == nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	return p.Config().DeployNames(), cobra.ShellCompDirectiveNoFileComp
}

func (p Posture) completeTargets(_ *cobra.Command, _ []string, _ string) ([]string, cobra.ShellCompDirective) {
	if p.Config() == nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	return p.Config().TargetNames(), cobra.ShellCompDirectiveNoFileComp
}

// completionRoots discovers roots without enrichment: completion has to be quick.
func (p Posture) completionRoots() []swoop.Root {
	baseDir, err := p.BaseDir()
	if err != nil {
		return nil
	}
	roots, _ := swoop.Discover(baseDir)
	return roots
}

func (p Posture) completeRoots(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	var paths []string
	for _, r := range p.completionRoots() {
		paths = append(paths, r.Path)
	}
	return paths, cobra.ShellCompDirectiveNoFileComp
}

func (p Posture) completeDirs(_ *cobra.Command, _ []string, _ string) ([]string, cobra.ShellCompDirective) {
	seen := map[string]bool{}
	var dirs []string
	for _, r := range p.completionRoots() {
		if r.Dir != "" && !seen[r.Dir] {
			seen[r.Dir] = true
			dirs = append(dirs, r.Dir)
		}
	}
	return dirs, cobra.ShellCompDirectiveNoFileComp
}

// completeSelection registers completions for the --dir and --target flags a command has.
func (p Posture) completeSelection(c *cobra.Command) {
	if c.Flags().Lookup("dir") != nil {
		_ = c.RegisterFlagCompletionFunc("dir", p.completeDirs)
	}
	if c.Flags().Lookup("target") != nil {
		_ = c.RegisterFlagCompletionFunc("target", p.completeTargets)
	}
}
