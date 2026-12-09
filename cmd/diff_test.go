package cmd

import (
	"testing"

	"github.com/spf13/pflag"
)

// diff is deploy --diff, so each of its flags is one of deploy's, with the same type and default.
func TestDiffFlagsAreDeployFlags(t *testing.T) {
	diffCmd.Flags().VisitAll(func(f *pflag.Flag) {
		d := deployCmd.Flags().Lookup(f.Name)
		switch {
		case d == nil:
			t.Errorf("diff --%s: deploy has no such flag", f.Name)
		case d.Value.Type() != f.Value.Type() || d.DefValue != f.DefValue || d.NoOptDefVal != f.NoOptDefVal:
			t.Errorf("diff --%s differs from deploy's", f.Name)
		}
	})
}
