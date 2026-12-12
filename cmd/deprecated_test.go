package cmd

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/cli"
	"github.com/spf13/cobra"
)

// Each old spelling names a current command in its warning.
func TestOldSpellingsNameCurrentCommand(t *testing.T) {
	cases := []struct{ old, current string }{
		{"swoop init", "init"},
		{"swoop plan", "plan"},
		{"swoop apply", "apply"},
		{"swoop list", "list"},
		{"swoop versions", "versions"},
		{"deploy list", "list"},
	}
	for _, tc := range cases {
		old, _, err := rootCmd.Find(strings.Fields(tc.old))
		if err != nil || old.CommandPath() != "kest "+tc.old {
			t.Fatalf("%s: found %q, %v", tc.old, old.CommandPath(), err)
		}
		if !strings.Contains(old.Deprecated, "'kest "+tc.current+"'") {
			t.Errorf("%s: deprecation %q doesn't name kest %s", tc.old, old.Deprecated, tc.current)
		}
		cur, _, err := rootCmd.Find([]string{tc.current})
		if err != nil || cur.Name() != tc.current || cur.Deprecated != "" {
			t.Errorf("%s: kest %s isn't a current command", tc.old, tc.current)
		}
	}
	if d := deployCmd.Flags().Lookup("diff").Deprecated; !strings.Contains(d, "'kest diff'") {
		t.Errorf("deploy --diff: deprecation %q doesn't name kest diff", d)
	}
}

// An old spelling warns, then runs as before with its flags parsed.
func TestOldSpellingWarnsAndRuns(t *testing.T) {
	if rootCmd.OutOrStderr() != os.Stderr {
		t.Fatal("warnings wouldn't go to stderr")
	}
	pre, post, run := rootCmd.PersistentPreRunE, rootCmd.PersistentPostRun, swoopPlanCmd.RunE
	t.Cleanup(func() {
		rootCmd.PersistentPreRunE, rootCmd.PersistentPostRun, swoopPlanCmd.RunE = pre, post, run
		rootCmd.SetOut(nil)
		rootCmd.SetArgs(nil)
		swoopSel = cli.Selector{}
		swoopPlanCmd.Flags().Lookup("dir").Changed = false
	})
	rootCmd.PersistentPreRunE, rootCmd.PersistentPostRun = nil, nil
	var gotArgs []string
	swoopPlanCmd.RunE = func(_ *cobra.Command, args []string) error { gotArgs = args; return nil }

	var out bytes.Buffer
	rootCmd.SetOut(&out)
	rootCmd.SetArgs([]string{"swoop", "plan", "vpc", "--dir", "dev"})
	if err := rootCmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if len(gotArgs) != 1 || gotArgs[0] != "vpc" || swoopSel.Dir != "dev" {
		t.Errorf("ran with args %v, --dir %q", gotArgs, swoopSel.Dir)
	}
	for _, want := range []string{
		`Command "plan" is deprecated, use 'kest plan'`,
		"Flag --dir has been deprecated, select roots by name or glob instead",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("warnings %q lack %q", out.String(), want)
		}
	}
}
