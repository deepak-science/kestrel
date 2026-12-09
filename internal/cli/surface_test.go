package cli

import (
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func surfaceRoot(build func(name string) *cobra.Command) *cobra.Command {
	root := &cobra.Command{Use: "x"}
	for _, name := range Shared {
		if c := build(name); c != nil {
			root.AddCommand(c)
		}
	}
	return root
}

func plainCmd(name string) *cobra.Command {
	c := &cobra.Command{Use: name + " [target]"}
	c.Flags().String("dir", "", "")
	return c
}

func TestSurfaceDiffMatching(t *testing.T) {
	kestRoot := surfaceRoot(func(name string) *cobra.Command {
		c := plainCmd(name)
		if name == "deploy" {
			c.Flags().Bool("confirm", false, "")
		}
		return c
	})
	if d := SurfaceDiff(kestRoot, surfaceRoot(plainCmd)); len(d) != 0 {
		t.Errorf("posture-only difference reported: %v", d)
	}
}

func TestSurfaceDiffReports(t *testing.T) {
	kestRoot := surfaceRoot(func(name string) *cobra.Command {
		c := plainCmd(name)
		switch name {
		case "drift":
			c.Flags().Bool("extra", false, "")
		case "plan":
			c.Flags().Lookup("dir").DefValue = "infra"
		}
		return c
	})
	ciRoot := surfaceRoot(func(name string) *cobra.Command {
		switch name {
		case "init":
			return nil
		case "apply":
			return &cobra.Command{Use: "apply"}
		case "deploy":
			c := plainCmd(name)
			c.Flags().Bool("confirm", false, "")
			return c
		}
		return plainCmd(name)
	})
	ciRoot.AddCommand(&cobra.Command{Use: "only-ci"})
	got := strings.Join(SurfaceDiff(kestRoot, ciRoot), "\n")
	for _, want := range []string{
		"init: missing from kestci",
		"only-ci: in kestci but not in cli.Shared",
		`apply: usage "apply [target]" in kest, "apply" in kestci`,
		"apply --dir: only in kest",
		"deploy --confirm: only in kestci",
		"drift --extra: only in kest",
		`plan --dir: string(short="" default="infra" noopt="") in kest`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}
