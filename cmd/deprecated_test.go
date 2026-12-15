package cmd

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/cli"
	"github.com/deepak-science/kestrel/internal/config"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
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

// plan --save and apply --saved set the saved-plan options; --out and --plan still do, hidden, with a warning.
func TestSavedPlanSpellings(t *testing.T) {
	cases := []struct {
		args []string
		flag *bool
		warn string
	}{
		{[]string{"plan", "--save"}, &swoopSavePlan, ""},
		{[]string{"plan", "--out"}, &swoopSavePlan, "Flag --out has been deprecated, use --save instead"},
		{[]string{"apply", "--saved"}, &swoopApplyPlan, ""},
		{[]string{"apply", "--plan"}, &swoopApplyPlan, "Flag --plan has been deprecated, use --saved instead"},
	}
	pre, post := rootCmd.PersistentPreRunE, rootCmd.PersistentPostRun
	t.Cleanup(func() {
		rootCmd.PersistentPreRunE, rootCmd.PersistentPostRun = pre, post
		rootCmd.SetOut(nil)
		rootCmd.SetArgs(nil)
	})
	rootCmd.PersistentPreRunE, rootCmd.PersistentPostRun = nil, nil
	for _, tc := range cases {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			c, _, err := rootCmd.Find(tc.args[:1])
			if err != nil {
				t.Fatal(err)
			}
			run := c.RunE
			t.Cleanup(func() {
				c.RunE = run
				swoopSavePlan, swoopApplyPlan = false, false
				c.Flags().VisitAll(func(f *pflag.Flag) { f.Changed = false })
			})
			set := false
			c.RunE = func(*cobra.Command, []string) error { set = *tc.flag; return nil }

			var out bytes.Buffer
			rootCmd.SetOut(&out)
			rootCmd.SetArgs(tc.args)
			if err := rootCmd.Execute(); err != nil {
				t.Fatal(err)
			}
			if !set {
				t.Errorf("%v didn't set the saved-plan option", tc.args)
			}
			got := out.String()
			if tc.warn == "" && got != "" {
				t.Errorf("unexpected warning %q", got)
			}
			if !strings.Contains(got, tc.warn) {
				t.Errorf("warnings %q lack %q", got, tc.warn)
			}
			if f := c.Flags().Lookup(strings.TrimPrefix(tc.args[1], "--")); f.Hidden != (tc.warn != "") {
				t.Errorf("%s: hidden = %v", tc.args[1], f.Hidden)
			}
		})
	}
}

// config init --overwrite replaces existing mappings; --force still does, hidden, with a warning.
func TestConfigInitOverwriteSpellings(t *testing.T) {
	cases := []struct {
		args []string
		warn string
	}{
		{[]string{"config", "init", "--overwrite"}, ""},
		{[]string{"config", "init", "--force"}, "Flag --force has been deprecated, use --overwrite instead"},
		{[]string{"swoop", "setup", "--overwrite"}, `Command "setup" is deprecated, use 'kest config init'`},
	}
	pre, post := rootCmd.PersistentPreRunE, rootCmd.PersistentPostRun
	t.Cleanup(func() {
		rootCmd.PersistentPreRunE, rootCmd.PersistentPostRun = pre, post
		rootCmd.SetOut(nil)
		rootCmd.SetArgs(nil)
	})
	rootCmd.PersistentPreRunE, rootCmd.PersistentPostRun = nil, nil
	existing := &config.Config{Directories: map[string]string{"dev": "111122223333"}}
	proposed := &config.Config{Directories: map[string]string{"dev": "444455556666"}}
	for _, tc := range cases {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			c, _, err := rootCmd.Find(tc.args[:2])
			if err != nil {
				t.Fatal(err)
			}
			run := c.RunE
			t.Cleanup(func() {
				c.RunE = run
				configInitOverwrite = false
				c.Flags().VisitAll(func(f *pflag.Flag) { f.Changed = false })
			})
			var got string
			c.RunE = func(*cobra.Command, []string) error {
				got = mergeSetupResult(existing, proposed, configInitOverwrite).Directories["dev"]
				return nil
			}

			var out bytes.Buffer
			rootCmd.SetOut(&out)
			rootCmd.SetArgs(tc.args)
			if err := rootCmd.Execute(); err != nil {
				t.Fatal(err)
			}
			if got != "444455556666" {
				t.Errorf("%v kept the existing mapping %q", tc.args, got)
			}
			if tc.warn == "" && out.String() != "" {
				t.Errorf("unexpected warning %q", out.String())
			}
			if !strings.Contains(out.String(), tc.warn) {
				t.Errorf("warnings %q lack %q", out.String(), tc.warn)
			}
		})
	}
	if !configInitCmd.Flags().Lookup("force").Hidden {
		t.Error("config init --force isn't hidden")
	}
}
