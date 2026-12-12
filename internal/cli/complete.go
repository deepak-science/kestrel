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

// completeNames offers root paths and deploy names, for a command that selects both.
func (p Posture) completeNames(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	names, dir := p.completeRoots(cmd, args, toComplete)
	if len(args) == 0 && p.Config() != nil {
		names = append(names, p.Config().DeployNames()...)
	}
	return names, dir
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
