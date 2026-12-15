package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// plan --save and apply --saved set the saved-plan options; --out and --plan still do, with a warning.
func TestSavedPlanSpellings(t *testing.T) {
	cases := []struct {
		cmd  *cobra.Command
		args []string
		flag *bool
		warn string
	}{
		{tfPlanCmd, []string{"plan", "--save"}, &tfSavePlan, ""},
		{tfPlanCmd, []string{"plan", "--out"}, &tfSavePlan, "Flag --out has been deprecated, use --save instead"},
		{tfApplyCmd, []string{"apply", "--saved"}, &tfApplyPlan, ""},
		{tfApplyCmd, []string{"apply", "--plan"}, &tfApplyPlan, "Flag --plan has been deprecated, use --saved instead"},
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
			c := tc.cmd
			run := c.RunE
			t.Cleanup(func() {
				c.RunE = run
				tfSavePlan, tfApplyPlan = false, false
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
		})
	}
}
