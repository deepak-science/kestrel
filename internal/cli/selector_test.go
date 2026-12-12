package cli

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/swoop"
	"github.com/spf13/cobra"
)

func selectorConfig() *config.Config {
	return &config.Config{
		Deploys: map[string]config.Deploy{
			"web":       {Target: "dev", Manifests: "m"},
			"web-admin": {Target: "dev", Manifests: "m"},
			"db":        {Target: "prod", Manifests: "m"},
			"grafana":   {Target: "prod", Manifests: "m"},
			// Named like a root, so a name can match both kinds.
			"vpc": {Target: "prod", Manifests: "m"},
		},
		Roots:   map[string]config.RootConfig{"dev": {Target: "dev"}},
		Removed: []config.Removed{{Deploy: "old-app", Target: "dev"}},
	}
}

func selectorRoots() []swoop.Root {
	var roots []swoop.Root
	for _, p := range []string{"dev/vpc", "dev/rds", "prd/vpc", "live/dev", "svc/live/dev2", "svc/live/dev3"} {
		roots = append(roots, swoop.Root{Path: p, Dir: strings.SplitN(p, "/", 2)[0]})
	}
	return roots
}

// postures returns kest's, answering ask, and kestci's, over the test config and roots.
func postures(ask bool) (kest, kestci Posture) {
	cfg := selectorConfig()
	base := Posture{
		Config:   func() *config.Config { return cfg },
		BaseDir:  func() (string, error) { return "/repo", nil },
		Discover: func(string) ([]swoop.Root, error) { return selectorRoots(), nil },
	}
	kest, kestci = base, base
	kest.Binary = Kest
	kest.Ask = func(string) bool { return ask }
	kestci.Binary = KestCI
	return kest, kestci
}

func rootList(roots []swoop.Root) string {
	var out []string
	for _, r := range roots {
		out = append(out, r.Path)
	}
	return strings.Join(out, ",")
}

func TestPickRoots(t *testing.T) {
	kest, kestci := postures(true)
	_, kestNo := postures(false)
	kestNo.Binary, kestNo.Ask = Kest, func(string) bool { return false }
	cases := []struct {
		name string
		p    Posture
		sel  Selector
		want string // root paths, or "error: <substring>"
	}{
		{"kest exact", kest, Selector{Name: "dev/vpc"}, "dev/vpc"},
		{"kestci exact", kestci, Selector{Name: "dev/vpc"}, "dev/vpc"},
		{"kest glob", kest, Selector{Name: "*/vpc"}, "dev/vpc,prd/vpc"},
		{"kestci glob", kestci, Selector{Name: "*/vpc"}, "dev/vpc,prd/vpc"},
		{"kest unique substring", kest, Selector{Name: "rds"}, "dev/rds"},
		{"kestci refuses a substring", kestci, Selector{Name: "rds"}, "error: not a root's exact path or a glob"},
		{"kest ambiguous substring", kest, Selector{Name: "vpc"}, "error: matches 2 roots"},
		{"kest substring narrowed by --dir", kest, Selector{Name: "vpc", Dir: "prd"}, "prd/vpc"},
		{"kest fuzzy, answered yes", kest, Selector{Name: "de/rd"}, "dev/rds"},
		{"kest fuzzy, answered no", kestNo, Selector{Name: "de/rd"}, "error: aborted"},
		{"kestci refuses fuzzy", kestci, Selector{Name: "de/rd"}, "error: not a root's exact path or a glob"},
		// --dir drops the exact root; the name mustn't fall through to a substring of the roots left.
		{"kest filter can't redirect", kest, Selector{Name: "live/dev", Dir: "svc"}, "error: " + swoop.ErrNoMatches.Error()},
		{"kestci filter can't redirect", kestci, Selector{Name: "live/de?", Dir: "svc"}, "error: " + swoop.ErrNoMatches.Error()},
		{"--all", kestci, Selector{All: true}, "dev/vpc,dev/rds,prd/vpc,live/dev,svc/live/dev2,svc/live/dev3"},
		{"--all --target", kestci, Selector{All: true, Target: "dev"}, "dev/vpc,dev/rds"},
		{"--dir alias", kestci, Selector{Dir: "dev"}, "dev/vpc,dev/rds"},
		{"--target on no root", kest, Selector{All: true, Target: "prod"}, "error: " + swoop.ErrNoMatches.Error()},
		{"nothing selected", kest, Selector{}, "error: name a root"},
		{"--target alone", kest, Selector{Target: "dev"}, "error: --target narrows a batch"},
		{"name and --all", kestci, Selector{Name: "dev/vpc", All: true}, "error: pick one"},
		{"--changed=applied", kestci, Selector{Changed: "applied"}, "error: terraform roots have none"},
	}
	for _, c := range cases {
		got, err := c.p.PickRoots(c.sel, selectorRoots(), "/repo")
		res := rootList(got)
		if err != nil {
			res = "error: " + err.Error()
		}
		if !strings.HasPrefix(c.want, "error: ") && res != c.want || strings.HasPrefix(c.want, "error: ") && !strings.Contains(res, strings.TrimPrefix(c.want, "error: ")) {
			t.Errorf("%s: got %q, want %q", c.name, res, c.want)
		}
	}
}

func TestPickRootsNoMatchIsSentinel(t *testing.T) {
	kest, kestci := postures(true)
	for _, p := range []Posture{kest, kestci} {
		if _, err := p.PickRoots(Selector{Name: "nothing-like-it"}, selectorRoots(), "/repo"); !errors.Is(err, swoop.ErrNoMatches) {
			t.Errorf("%s: err = %v, want ErrNoMatches", p.Binary, err)
		}
	}
}

func TestPickDeployName(t *testing.T) {
	kest, kestci := postures(true)
	asked := 0
	kest.Ask = func(string) bool { asked++; return true }
	candidates := DeployCandidates(kest.Config())
	cases := []struct {
		name string
		p    Posture
		arg  string
		act  bool
		want string
	}{
		{"kest exact", kest, "web", true, "web"},
		{"kestci exact", kestci, "web", true, "web"},
		{"removed entry", kestci, "old-app", true, "old-app"},
		{"kest glob", kest, "web*", true, "web,web-admin"},
		{"kestci glob", kestci, "web*", true, "web,web-admin"},
		{"kest substring", kest, "graf", true, "grafana"},
		{"kest substring, read-only", kest, "graf", false, "grafana"},
		{"kestci refuses a substring", kestci, "graf", true, "error: not a deploy's exact name or a glob"},
		{"kest no match", kest, "admin-", true, "error: not found"},
		{"kest several substrings", kest, "a", true, "error: matches 3 deploys"},
		{"unknown", kestci, "nope", true, "error: not found"},
	}
	for _, c := range cases {
		got, err := c.p.PickDeployName(c.arg, candidates, c.act)
		res := strings.Join(got, ",")
		if err != nil {
			res = "error: " + err.Error()
		}
		if !strings.HasPrefix(c.want, "error: ") && res != c.want || strings.HasPrefix(c.want, "error: ") && !strings.Contains(res, strings.TrimPrefix(c.want, "error: ")) {
			t.Errorf("%s: got %q, want %q", c.name, res, c.want)
		}
	}
	if asked != 1 {
		t.Errorf("kest asked %d times, want once: a substring it acts on", asked)
	}
}

func TestPickDeploys(t *testing.T) {
	kest, kestci := postures(true)
	candidates := DeployCandidates(kest.Config())
	for _, p := range []Posture{kest, kestci} {
		got, err := p.PickDeploys(Selector{All: true, Target: "prod"}, candidates)
		if err != nil || !got.Batch || !got.Removals || strings.Join(got.Names, ",") != "db,grafana,vpc" {
			t.Errorf("%s --all --target prod = %+v, %v", p.Binary, got, err)
		}
		got, err = p.PickDeploys(Selector{Name: "web*"}, candidates)
		if err != nil || !got.Batch || got.Removals || strings.Join(got.Names, ",") != "web,web-admin" {
			t.Errorf("%s web* = %+v, %v", p.Binary, got, err)
		}
		got, err = p.PickDeploys(Selector{Name: "web"}, candidates)
		if err != nil || got.Batch || strings.Join(got.Names, ",") != "web" {
			t.Errorf("%s web = %+v, %v", p.Binary, got, err)
		}
		if _, err := p.PickDeploys(Selector{Name: "*", Target: "nowhere"}, candidates); err == nil {
			t.Errorf("%s: a glob with nothing on the target wasn't an error", p.Binary)
		}
		if _, err := p.PickDeploys(Selector{}, candidates); err == nil || !strings.Contains(err.Error(), "app name required") {
			t.Errorf("%s: no selection = %v", p.Binary, err)
		}
		if _, err := p.PickDeploys(Selector{Name: "web", All: true}, candidates); err == nil {
			t.Errorf("%s: a name with --all wasn't an error", p.Binary)
		}
	}
}

func TestSelectorFlagsKeepOldSpellingsHidden(t *testing.T) {
	kest, _ := postures(true)
	var sel Selector
	ran := false
	c := &cobra.Command{Use: "x", RunE: func(*cobra.Command, []string) error { ran = true; return nil }}
	kest.SelectorFlags(c, &sel, KindBoth, AliasDir, AliasOnly)
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetArgs([]string{"--dir", "dev", "--only", "terraform", "--changed", "--target", "dev", "--all"})
	if err := c.Execute(); err != nil || !ran {
		t.Fatalf("ran=%v err=%v", ran, err)
	}
	if sel != (Selector{Dir: "dev", Only: "terraform", Changed: "true", Target: "dev", All: true}) {
		t.Errorf("parsed %+v", sel)
	}
	for _, want := range []string{
		"Flag --dir has been deprecated, select roots by name or glob instead\n",
		"Flag --only has been deprecated, select by name or --target instead\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("warnings %q lack %q", out.String(), want)
		}
	}
	if strings.Contains(out.String(), "--changed") {
		t.Errorf("a current flag warned: %q", out.String())
	}
	for _, f := range []string{"dir", "only"} {
		if !c.Flags().Lookup(f).Hidden {
			t.Errorf("--%s isn't hidden", f)
		}
	}
	for _, f := range []string{"changed", "target", "all"} {
		if c.Flags().Lookup(f).Hidden {
			t.Errorf("--%s is hidden", f)
		}
	}
}

func TestPick(t *testing.T) {
	kest, kestci := postures(true)
	cases := []struct {
		name string
		p    Posture
		sel  Selector
		want string // "roots | deploys", or "error: <substring>"
	}{
		{"everything", kestci, Selector{}, "dev/vpc,dev/rds,prd/vpc,live/dev,svc/live/dev2,svc/live/dev3 | db,grafana,vpc,web,web-admin"},
		{"--all is everything", kestci, Selector{All: true}, "dev/vpc,dev/rds,prd/vpc,live/dev,svc/live/dev2,svc/live/dev3 | db,grafana,vpc,web,web-admin"},
		{"a root name leaves deploys out", kestci, Selector{Name: "dev/vpc"}, "dev/vpc | -"},
		{"a deploy name leaves roots out", kestci, Selector{Name: "web"}, "- | web"},
		{"kest: an exact deploy beats root substrings", kest, Selector{Name: "vpc"}, "- | vpc"},
		{"kestci: an exact deploy beats refused root substrings", kestci, Selector{Name: "vpc"}, "- | vpc"},
		{"kest: a root substring", kest, Selector{Name: "rds"}, "dev/rds | -"},
		{"kest: substrings of both kinds keep both", kest, Selector{Name: "v"}, "dev/vpc,dev/rds,prd/vpc,live/dev,svc/live/dev2,svc/live/dev3 | vpc"},
		{"kest: a view takes several substring matches", kest, Selector{Name: "a"}, "- | grafana,web-admin"},
		{"kestci refuses a substring", kestci, Selector{Name: "graf"}, "error: not a deploy's exact name or a glob"},
		{"a glob over deploys", kest, Selector{Name: "web-*"}, "- | web-admin"},
		{"--target narrows both kinds", kestci, Selector{Target: "dev"}, "dev/vpc,dev/rds | web,web-admin"},
		{"--target leaves out a kind with nothing on it", kestci, Selector{Target: "prod"}, "- | db,grafana,vpc"},
		{"--target matching nothing", kestci, Selector{Target: "nowhere"}, "error: --target \"nowhere\" matched no roots and deploys"},
		{"--only alias", kestci, Selector{Only: "terraform"}, "dev/vpc,dev/rds,prd/vpc,live/dev,svc/live/dev2,svc/live/dev3 | -"},
		{"--dir alias", kestci, Selector{Dir: "prd"}, "prd/vpc | -"},
		{"--dir matching nothing", kestci, Selector{Dir: "nope"}, "error: --dir \"nope\" matched no terraform roots"},
		{"bad --only", kestci, Selector{Only: "helm"}, "error: --only must be"},
		{"--changed=applied with roots only", kestci, Selector{Changed: "applied", Only: "terraform"}, "error: reads deploy records"},
		{"unknown name", kest, Selector{Name: "zzz/nope"}, "error: matched no roots and deploys"},
	}
	for _, c := range cases {
		pk, err := c.p.Pick(c.sel, c.p.Discover)
		res := "-"
		if pk.WantRoots {
			res = rootList(pk.Roots)
		}
		if pk.WantDeploys {
			res += " | " + strings.Join(pk.Deploys, ",")
		} else {
			res += " | -"
		}
		if err != nil {
			res = "error: " + err.Error()
		}
		if !strings.HasPrefix(c.want, "error: ") && res != c.want || strings.HasPrefix(c.want, "error: ") && !strings.Contains(res, strings.TrimPrefix(c.want, "error: ")) {
			t.Errorf("%s: got %q, want %q", c.name, res, c.want)
		}
	}
}
