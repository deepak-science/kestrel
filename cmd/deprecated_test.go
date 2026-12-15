package cmd

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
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

// kest use switches and lists contexts; context use and context list still do, hidden, with a warning.
func TestUseSpellings(t *testing.T) {
	dir := t.TempDir()
	kubeconfig := filepath.Join(dir, "config")
	if err := os.WriteFile(kubeconfig, []byte(`
apiVersion: v1
kind: Config
current-context: my-cluster
contexts:
- name: my-cluster
  context:
    cluster: my-cluster
- name: eks-dev
  context:
    cluster: eks-dev
`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", kubeconfig)
	calls := filepath.Join(dir, "kubectl-calls")
	stub := "#!/bin/sh\necho \"$@\" >> " + calls + "\n"
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(filepath.ListSeparator)+os.Getenv("PATH"))

	cases := []struct {
		args       []string
		warn       string
		wantSwitch bool
	}{
		{[]string{"use", "dev"}, "", true},
		{[]string{"context", "use", "dev"}, `Command "use" is deprecated, use 'kest use'`, true},
		{[]string{"use", "--list"}, "", false},
		{[]string{"context", "list"}, `Command "list" is deprecated, use 'kest use --list'`, false},
	}
	pre, post, prevCfg := rootCmd.PersistentPreRunE, rootCmd.PersistentPostRun, cfg
	t.Cleanup(func() {
		rootCmd.PersistentPreRunE, rootCmd.PersistentPostRun, cfg = pre, post, prevCfg
		rootCmd.SetOut(nil)
		rootCmd.SetArgs(nil)
	})
	rootCmd.PersistentPreRunE, rootCmd.PersistentPostRun = nil, nil
	cfg = &config.Config{}
	for _, tc := range cases {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			t.Cleanup(func() {
				useList = false
				useCmd.Flags().VisitAll(func(f *pflag.Flag) { f.Changed = false })
				_ = os.Remove(calls)
			})
			var warnings bytes.Buffer
			rootCmd.SetOut(&warnings)
			rootCmd.SetArgs(tc.args)
			stdout := captureStdout(t, func() {
				if err := rootCmd.Execute(); err != nil {
					t.Fatal(err)
				}
			})

			got, _ := os.ReadFile(calls)
			if tc.wantSwitch && strings.TrimSpace(string(got)) != "config use-context eks-dev" {
				t.Errorf("kubectl calls %q, want config use-context eks-dev", got)
			}
			if !tc.wantSwitch {
				if len(got) != 0 {
					t.Errorf("listing ran kubectl: %q", got)
				}
				if !strings.Contains(stdout, "* my-cluster") || !strings.Contains(stdout, "  eks-dev") {
					t.Errorf("list output %q", stdout)
				}
			}
			if tc.warn == "" && warnings.String() != "" {
				t.Errorf("unexpected warning %q", warnings.String())
			}
			if !strings.Contains(warnings.String(), tc.warn) {
				t.Errorf("warnings %q lack %q", warnings.String(), tc.warn)
			}
		})
	}

	t.Run("use nope", func(t *testing.T) {
		before, _ := os.ReadFile(kubeconfig)
		var stderr bytes.Buffer
		rootCmd.SetErr(&stderr)
		t.Cleanup(func() { rootCmd.SetErr(nil) })
		rootCmd.SetArgs([]string{"use", "nope"})
		err := rootCmd.Execute()
		if err == nil || !strings.Contains(err.Error(), "no contexts match") {
			t.Errorf("err = %v, want no contexts match", err)
		}
		if _, statErr := os.Stat(calls); !os.IsNotExist(statErr) {
			t.Error("kubectl ran on no match")
		}
		if after, _ := os.ReadFile(kubeconfig); !bytes.Equal(before, after) {
			t.Error("kubeconfig changed on no match")
		}
	})

	t.Run("completion", func(t *testing.T) {
		t.Cleanup(func() { useCmd.Flags().Lookup("list").Changed = false })
		if names, _ := completeContextNames(useCmd, nil, ""); len(names) != 2 {
			t.Errorf("first arg completes %v, want both contexts", names)
		}
		if names, _ := completeContextNames(useCmd, []string{"eks-dev"}, ""); names != nil {
			t.Errorf("second arg completes %v", names)
		}
		useCmd.Flags().Lookup("list").Changed = true
		if names, _ := completeContextNames(useCmd, nil, ""); names != nil {
			t.Errorf("--list completes %v", names)
		}
	})

	if !contextCmd.Hidden || useCmd.Hidden {
		t.Errorf("context hidden = %v, use hidden = %v", contextCmd.Hidden, useCmd.Hidden)
	}
}

func captureStdout(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = orig }()
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	f()
	_ = w.Close()
	return <-done
}
