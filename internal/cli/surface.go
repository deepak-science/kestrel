package cli

import (
	"fmt"
	"slices"
	"sort"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// Shared lists the commands both binaries have, by name. Their arguments and flags must match except for PostureFlags.
var Shared = []string{"init", "plan", "apply", "diff", "deploy", "snapshot", "drift", "list", "status", "versions"}

// PostureFlags are the flags one binary has on a shared command because of its posture, keyed by command, then flag.
// The value names the binary that has it.
var PostureFlags = map[string]map[string]string{
	// kestci never prompts, and always enforces its guards.
	"apply":  {"force": Kest},
	"deploy": {"confirm": Kest, "force": Kest},
}

// SurfaceDiff compares the shared commands of two roots and describes each difference that isn't posture.
// A kestci command missing from Shared is a difference too: kestci is kest without the workstation commands, never more.
func SurfaceDiff(kest, kestci *cobra.Command) []string {
	var diffs []string
	for _, c := range kestci.Commands() {
		if name := c.Name(); name != "help" && name != "completion" && !slices.Contains(Shared, name) {
			diffs = append(diffs, fmt.Sprintf("%s: in kestci but not in cli.Shared", name))
		}
	}
	for _, name := range Shared {
		a, b := findCmd(kest, name), findCmd(kestci, name)
		switch {
		case a == nil && b == nil:
			diffs = append(diffs, fmt.Sprintf("%s: missing from both", name))
			continue
		case a == nil:
			diffs = append(diffs, fmt.Sprintf("%s: missing from kest", name))
			continue
		case b == nil:
			diffs = append(diffs, fmt.Sprintf("%s: missing from kestci", name))
			continue
		}
		if a.Use != b.Use {
			diffs = append(diffs, fmt.Sprintf("%s: usage %q in kest, %q in kestci", name, a.Use, b.Use))
		}
		fa, fb := flagMap(a), flagMap(b)
		for _, f := range unionKeys(fa, fb) {
			x, y := fa[f], fb[f]
			switch {
			case x == nil:
				if PostureFlags[name][f] != KestCI {
					diffs = append(diffs, fmt.Sprintf("%s --%s: only in kestci", name, f))
				}
			case y == nil:
				if PostureFlags[name][f] != Kest {
					diffs = append(diffs, fmt.Sprintf("%s --%s: only in kest", name, f))
				}
			case flagSig(x) != flagSig(y):
				diffs = append(diffs, fmt.Sprintf("%s --%s: %s in kest, %s in kestci", name, f, flagSig(x), flagSig(y)))
			}
		}
	}
	return diffs
}

func findCmd(root *cobra.Command, name string) *cobra.Command {
	for _, c := range root.Commands() {
		if c.Name() == name {
			return c
		}
	}
	return nil
}

func flagMap(c *cobra.Command) map[string]*pflag.Flag {
	m := map[string]*pflag.Flag{}
	c.LocalNonPersistentFlags().VisitAll(func(f *pflag.Flag) {
		if f.Name != "help" {
			m[f.Name] = f
		}
	})
	return m
}

func flagSig(f *pflag.Flag) string {
	return fmt.Sprintf("%s(short=%q default=%q noopt=%q)", f.Value.Type(), f.Shorthand, f.DefValue, f.NoOptDefVal)
}

func unionKeys(a, b map[string]*pflag.Flag) []string {
	var keys []string
	for k := range a {
		keys = append(keys, k)
	}
	for k := range b {
		if !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}
