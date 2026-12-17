package drift

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/adrg/xdg"
	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/deploy"
	"github.com/deepak-science/kestrel/internal/swoop"
	"github.com/deepak-science/kestrel/internal/testutil"
)

// fakeTerraform plans from fake-plan.{out,code} in the root dir, shows fake-show.json, and fails init where fake-init-fails exists.
// A plan writes its planfile and records the path in fake-plan.path.
const fakeTerraform = `case "$1" in
init) [ -f fake-init-fails ] && { echo "Error: Failed to query available provider packages" >&2; exit 1; }; exit 0 ;;
plan)
  for a in "$@"; do case "$a" in -out=*) echo secret > "${a#-out=}"; printf %s "${a#-out=}" > fake-plan.path ;; esac; done
  cat fake-plan.out; echo "│ Error: Unsupported attribute" >&2; exit "$(cat fake-plan.code)" ;;
show) [ -f "$3" ] || { echo "Error: no planfile" >&2; exit 1; }; cat fake-show.json ;;
esac
`

const fakeShowJSON = `{"resource_changes": [
  {"address": "aws_db_instance.main", "change": {"actions": ["update"], "before": {"password": "old", "size": 10}, "after": {"password": "new", "size": 20}, "before_sensitive": {"password": true}, "after_sensitive": {"password": true}}},
  {"address": "aws_s3_bucket.logs", "change": {"actions": ["create"], "before": null, "after": {}}}
]}`

const fakeKubectl = `p="$3"
case "$1" in
diff) printf 'diff -u -N /tmp/LIVE-1/apps.v1.Deployment.media.web /tmp/MERGED-2/apps.v1.Deployment.media.web\n'; exit 1 ;;
get|apply) echo '{"kind":"List","items":[]}' ;;
esac
`

func fakeRoot(t *testing.T, path string, code int, out string, initialized bool) swoop.Root {
	t.Helper()
	dir := t.TempDir()
	for name, content := range map[string]string{"fake-plan.code": strconv.Itoa(code), "fake-plan.out": out} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return swoop.Root{Path: path, AbsPath: dir, Dir: strings.Split(path, "/")[0], Initialized: initialized}
}

func setup(t *testing.T) {
	t.Helper()
	testutil.FakeBin(t, "terraform", fakeTerraform)
	testutil.FakeBin(t, "kubectl", fakeKubectl)
	orig := xdg.StateHome
	xdg.StateHome = t.TempDir()
	t.Cleanup(func() { xdg.StateHome = orig })
}

func TestSweep(t *testing.T) {
	setup(t)
	roots := []swoop.Root{
		fakeRoot(t, "dev/vpc", 0, "No changes. Your infrastructure matches the configuration.\n", true),
		fakeRoot(t, "prd/rds", 2, "Plan: 1 to add, 0 to change, 0 to destroy.\n", true),
		fakeRoot(t, "prd/broken", 1, "", true),
		fakeRoot(t, "prd/new", 0, "", false),
	}
	if err := os.WriteFile(filepath.Join(roots[1].AbsPath, "fake-show.json"), []byte(fakeShowJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	// A reviewed plan waiting for `apply --saved`, which a sweep must leave alone.
	saved := swoop.PlanPath(roots[1])
	if err := os.MkdirAll(filepath.Dir(saved), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(saved, []byte("reviewed"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Targets: map[string]config.TargetConfig{"dev": {}},
		Deploys: map[string]config.Deploy{"web": {Target: "dev", Manifests: "manifests/web"}},
	}
	base := t.TempDir()
	var progress bytes.Buffer
	orphans := func(target string) (deploy.OrphanReport, error) {
		if target != "dev" {
			t.Errorf("orphans looked for on target %q", target)
		}
		return deploy.OrphanReport{Orphans: []deploy.Orphan{{Deploy: "retired", Details: []string{"orphaned: it is no longer in .kestconfig"}}}, Partial: "only some namespaces"}, nil
	}
	items := Sweep{Cfg: cfg, BaseDir: base, Parallel: 3, Progress: &progress, Orphans: orphans}.Run(roots, []string{"web", "gone"})

	want := []struct{ name, status, text string }{
		{"dev/vpc", Clean, "no changes"},
		// The planfile, not the plan text, gives the tally: the stub prints a line that disagrees with its show -json.
		{"prd/rds", Drift, "1 to add, 1 to change, 0 to destroy"},
		{"prd/broken", Error, "terraform plan: Error: Unsupported attribute"},
		{"prd/new", Error, "not initialized"},
		{"web", Drift, "differs from git: apps.v1.Deployment.media.web"},
		{"gone", Error, "not found in .kestconfig"},
		// What a removed deploy left on the one target the checked deploys name.
		{"retired", Drift, "orphaned: it is no longer in .kestconfig"},
	}
	if len(items) != len(want) {
		t.Fatalf("got %d items, want %d", len(items), len(want))
	}
	for i, w := range want {
		it := items[i]
		text := it.Summary + it.Error + strings.Join(it.Details, ";")
		if it.Name != w.name || it.Status != w.status || !strings.Contains(text, w.text) {
			t.Errorf("item %d = %+v, want %s %s containing %q", i, it, w.name, w.status, w.text)
		}
	}
	if !strings.Contains(progress.String(), "note: orphans on dev: only some namespaces\norphans on dev: 1\n") {
		t.Errorf("progress lacks the orphan sweep:\n%s", progress.String())
	}
	// A line per check, and two for the target's orphan sweep in place of the orphan's own.
	if n := strings.Count(progress.String(), "\n"); n != len(want)+1 {
		t.Errorf("progress has %d lines, want %d:\n%s", n, len(want), progress.String())
	}

	wantDetails := []string{"~   aws_db_instance.main", "      password: (sensitive) → (sensitive)", "      size: 10 → 20", "+   aws_s3_bucket.logs"}
	if got := items[1].Details; !slices.Equal(got, wantDetails) {
		t.Errorf("drifted root's details = %q, want %q", got, wantDetails)
	}
	if got, _ := os.ReadFile(saved); string(got) != "reviewed" {
		t.Errorf("saved plan = %q, want it untouched", got)
	}
	planfile, err := os.ReadFile(filepath.Join(roots[1].AbsPath, "fake-plan.path"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(string(planfile), roots[1].AbsPath) {
		t.Errorf("sweep planfile %s is inside the root", planfile)
	}
	if _, err := os.Stat(string(planfile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("sweep planfile %s wasn't removed (%v)", planfile, err)
	}

	state, err := swoop.LoadState(base)
	if err != nil {
		t.Fatal(err)
	}
	if e := state.Entries["prd/rds"]; e == nil || e.LastPlan == nil {
		t.Error("drifted root's plan wasn't recorded")
	}
	if e := state.Entries["prd/broken"]; e != nil && e.LastPlan != nil {
		t.Error("failed plan was recorded")
	}

	if err := Result(items); err == nil || errors.Is(err, swoop.ErrChanges) {
		t.Errorf("Result with errors = %v, want a failure", err)
	}
	if err := Result(items[:2]); !errors.Is(err, swoop.ErrChanges) {
		t.Errorf("Result with drift only = %v, want ErrChanges", err)
	}
	if err := Result(items[:1]); err != nil {
		t.Errorf("Result clean = %v", err)
	}
}

func TestSweep_Init(t *testing.T) {
	setup(t)
	ok := fakeRoot(t, "dev/vpc", 0, "No changes.\n", false)
	bad := fakeRoot(t, "dev/dns", 0, "", false)
	if err := os.WriteFile(filepath.Join(bad.AbsPath, "fake-init-fails"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Targets: map[string]config.TargetConfig{"dev": {}},
		Roots:   map[string]config.RootConfig{"dev/dns": {Target: "dev"}},
	}
	items := Sweep{Cfg: cfg, BaseDir: t.TempDir(), Init: true, Progress: &bytes.Buffer{}}.Run([]swoop.Root{ok, bad}, nil)
	if items[0].Status != Clean || items[0].Target != "" {
		t.Errorf("initialized, unbound root = %+v, want clean with no target", items[0])
	}
	if items[1].Target != "dev" {
		t.Errorf("failed init of a bound root has target %q, want dev", items[1].Target)
	}
	if items[1].Status != Error || !strings.Contains(items[1].Error, "Failed to query available provider packages") {
		t.Errorf("failed init = %+v", items[1])
	}
}

func TestPrintTable(t *testing.T) {
	var b bytes.Buffer
	PrintTable(&b, []Item{
		{Kind: "root", Name: "dev/vpc", Status: Clean, Summary: "no changes"},
		{Kind: "root", Name: "prd/rds", Status: Drift, Summary: "0 to add, 1 to change, 0 to destroy", Details: []string{"~   aws_db_instance.main", "      size: 10 → 20"}},
		{Kind: "deploy", Name: "web", Status: Drift, Details: []string{"differs from git: x", "kubectl-patch on deployment.apps/web: spec.replicas"}},
		{Kind: "deploy", Name: "db", Status: Error, Error: "kubectl diff: boom"},
	})
	got := b.String()
	for _, want := range []string{"DRIFT", "kubectl-patch on deployment.apps/web", "ERROR   kubectl diff: boom", "DRIFT   0 to add, 1 to change, 0 to destroy\n", "~   aws_db_instance.main\n", "      size: 10 → 20\n", "4 checked: 1 clean, 2 drifted, 1 errored"} {
		if !strings.Contains(got, want) {
			t.Errorf("table missing %q:\n%s", want, got)
		}
	}
}

func rootPaths(roots []swoop.Root) string {
	var p []string
	for _, r := range roots {
		p = append(p, r.Path)
	}
	return strings.Join(p, ",")
}

func TestSelect(t *testing.T) {
	cfg := &config.Config{Deploys: map[string]config.Deploy{
		"web": {Target: "dev", Manifests: "m"},
		"db":  {Target: "prod", Manifests: "m"},
	}}
	roots := []swoop.Root{{Path: "dev/vpc", Dir: "dev"}, {Path: "prd/vpc", Dir: "prd"}}
	all := cfg.DeployNames()
	check := func(name string, picked []swoop.Root, deploys []string, f Filter, wantRoots, wantDeploys string, wantSkipped int) {
		t.Helper()
		sel, err := Select(cfg, roots, picked, deploys, f)
		if err != nil || rootPaths(sel.Roots) != wantRoots || strings.Join(sel.Deploys, ",") != wantDeploys || len(sel.Skipped) != wantSkipped {
			t.Errorf("%s = %+v, %v; want roots %q, deploys %q, %d skipped", name, sel, err, wantRoots, wantDeploys, wantSkipped)
		}
	}
	check("picked", roots[:1], []string{"db"}, Filter{}, "dev/vpc", "db", 0)
	check("--only deploys", roots, all, Filter{Only: "deploys"}, "", "db,web", 0)
	check("--only terraform", roots, all, Filter{Only: "terraform"}, "dev/vpc,prd/vpc", "", 0)
	check("excludes", roots, all, Filter{ExcludeRoots: []string{"prd/"}, ExcludeDeploys: []string{"db"}}, "dev/vpc", "web", 2)
	// An excluded root outside the selection is still a known root, not a typo, and isn't reported as skipped.
	check("exclude outside selection", roots[:1], nil, Filter{ExcludeRoots: []string{"prd/vpc"}, Only: "terraform"}, "dev/vpc", "", 0)

	if _, err := Select(cfg, nil, nil, all, Filter{Only: "terraform"}); err == nil {
		t.Error("empty selection wasn't an error")
	}
	if err := (Filter{Only: "helm"}).Validate(); err == nil {
		t.Error("--only helm accepted")
	}
	// An exclusion that matches nothing must not shrink the sweep to whatever else is left.
	for name, f := range map[string]Filter{
		"unmatched --exclude-root":   {ExcludeRoots: []string{"prd/vp"}},
		"unmatched --exclude-deploy": {ExcludeDeploys: []string{"typo"}},
		"--exclude-root, apps only":  {Only: "deploys", ExcludeRoots: []string{"prd"}},
		"--exclude-deploy, tf only":  {Only: "terraform", ExcludeDeploys: []string{"db"}},
		"everything excluded":        {Only: "terraform", ExcludeRoots: []string{"dev", "prd"}},
	} {
		if _, err := Select(cfg, roots, roots, all, f); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestSelect_ConfiguredExclusions(t *testing.T) {
	deploys := map[string]config.Deploy{
		"web": {Target: "dev", Manifests: "m"},
		"db":  {Target: "prod", Manifests: "m"},
	}
	cfg := &config.Config{Deploys: deploys, Drift: config.DriftConfig{
		ExcludeRoots: []config.RootExclusion{
			{Path: "prd", Reason: "CI role can't plan prd", Only: "kestci"},
			{Path: "dev/dns", Reason: "provider needs a VPN"},
		},
		ExcludeDeploys: []config.DeployExclusion{{Name: "db", Reason: "password generated per render", Only: "kest"}},
	}}
	roots := []swoop.Root{{Path: "dev/vpc", Dir: "dev"}, {Path: "dev/dns", Dir: "dev"}, {Path: "prd/vpc", Dir: "prd"}}
	skipped := func(sel Selection) string {
		var s []string
		for _, it := range sel.Skipped {
			if it.Status != Skipped {
				t.Errorf("skipped item has status %q", it.Status)
			}
			s = append(s, it.Kind+" "+it.Name+": "+it.Summary)
		}
		return strings.Join(s, "; ")
	}

	names := cfg.DeployNames()
	sel, err := Select(cfg, roots, roots, names, Filter{})
	if err != nil || rootPaths(sel.Roots) != "dev/vpc,prd/vpc" || strings.Join(sel.Deploys, ",") != "web" {
		t.Errorf("kest = %+v, %v", sel, err)
	}
	if got, want := skipped(sel), "root dev/dns: provider needs a VPN; deploy db: password generated per render"; got != want {
		t.Errorf("kest skipped = %q, want %q", got, want)
	}

	sel, err = Select(cfg, roots, roots, names, Filter{CI: true, ExcludeDeploys: []string{"web"}, ExcludeRoots: []string{"prd/vpc"}})
	if err != nil || rootPaths(sel.Roots) != "dev/vpc" || strings.Join(sel.Deploys, ",") != "db" {
		t.Errorf("kestci = %+v, %v", sel, err)
	}
	// The configured reason wins over a flag naming the same root.
	if got, want := skipped(sel), "root dev/dns: provider needs a VPN; root prd/vpc: CI role can't plan prd; deploy web: --exclude-deploy"; got != want {
		t.Errorf("kestci skipped = %q, want %q", got, want)
	}

	// Roots aren't discovered with --only deploys, so root exclusions aren't checked against them.
	if sel, err := Select(cfg, nil, nil, names, Filter{Only: "deploys"}); err != nil || len(sel.Skipped) != 1 {
		t.Errorf("--only deploys = %+v, %v", sel, err)
	}

	for name, d := range map[string]config.DriftConfig{
		"unmatched root":        {ExcludeRoots: []config.RootExclusion{{Path: "prd/vp", Reason: "r"}}},
		"unmatched root, other": {ExcludeRoots: []config.RootExclusion{{Path: "typo", Reason: "r", Only: "kestci"}}},
		"unknown deploy":        {ExcludeDeploys: []config.DeployExclusion{{Name: "typo", Reason: "r"}}},
		"unknown deploy, other": {ExcludeDeploys: []config.DeployExclusion{{Name: "typo", Reason: "r", Only: "kestci"}}},
		"no reason":             {ExcludeRoots: []config.RootExclusion{{Path: "prd"}}},
		"blank reason":          {ExcludeDeploys: []config.DeployExclusion{{Name: "db", Reason: " "}}},
		"no path":               {ExcludeRoots: []config.RootExclusion{{Reason: "r"}}},
		"bad only":              {ExcludeRoots: []config.RootExclusion{{Path: "prd", Reason: "r", Only: "ci"}}},
	} {
		if _, err := Select(&config.Config{Deploys: deploys, Drift: d}, roots, roots, names, Filter{}); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestSkippedItems(t *testing.T) {
	items := []Item{
		{Kind: "root", Name: "dev/vpc", Status: Clean, Summary: "no changes"},
		{Kind: "root", Name: "prd/vpc", Status: Skipped, Summary: "CI role can't plan prd"},
	}
	if err := Result(items); err != nil {
		t.Errorf("Result with a skipped item = %v, want nil", err)
	}
	var b bytes.Buffer
	PrintTable(&b, items)
	for _, want := range []string{"SKIPPED  CI role can't plan prd", "1 checked: 1 clean, 0 drifted, 0 errored; 1 skipped"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("table missing %q:\n%s", want, b.String())
		}
	}
}

func TestPrintJSON(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	var b bytes.Buffer
	err := PrintJSON(&b, Document{Schema: SchemaVersion, GeneratedAt: at, Commit: "abc123", Items: []Item{
		{Kind: "deploy", Name: "web", Target: "dev", Status: Drift, Details: []string{"differs from git: x"}},
		{Kind: "root", Name: "dev/vpc", Status: Clean, Summary: "no changes"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Schema      int              `json:"schema"`
		GeneratedAt string           `json:"generated_at"`
		Commit      string           `json:"commit"`
		Items       []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(b.Bytes(), &got); err != nil {
		t.Fatalf("%v\n%s", err, b.String())
	}
	if got.Schema != 1 || got.GeneratedAt != "2026-01-02T03:04:05Z" || got.Commit != "abc123" || len(got.Items) != 2 {
		t.Errorf("document = %+v", got)
	}
	if got.Items[0]["target"] != "dev" {
		t.Errorf("deploy item has no target: %v", got.Items[0])
	}
	if _, ok := got.Items[1]["target"]; ok {
		t.Errorf("an unbound root has a target key: %v", got.Items[1])
	}

	// A sweep with nothing to report is still a document with an items array.
	b.Reset()
	if err := PrintJSON(&b, Document{Schema: SchemaVersion, GeneratedAt: at}); err != nil || !strings.Contains(b.String(), `"items": []`) {
		t.Errorf("empty document = %s, %v", b.String(), err)
	}
}

func TestSelect_Ignore(t *testing.T) {
	deploys := map[string]config.Deploy{
		"grafana": {Target: "dev", Chart: "grafana/grafana"},
		"vault":   {Target: "dev", Chart: "hashicorp/vault"},
		"web":     {Target: "dev", Manifests: "m"},
	}
	secret := config.DriftIgnore{Deploy: "grafana", Kind: "Secret", Fields: []string{"data.admin-password"}, Reason: "random per render"}
	ciOnly := config.DriftIgnore{Deploy: "grafana", Kind: "Certificate", Reason: "CI can't read certs", Only: "kestci"}
	vault := config.DriftIgnore{Deploy: "vault", Kind: "Secret", Reason: "r"}
	cfg := &config.Config{Deploys: deploys, Drift: config.DriftConfig{
		Ignore:         []config.DriftIgnore{secret, ciOnly, vault},
		ExcludeDeploys: []config.DeployExclusion{{Name: "vault", Reason: "r"}},
	}}

	sel, err := Select(cfg, nil, nil, cfg.DeployNames(), Filter{Only: "deploys"})
	if err != nil {
		t.Fatal(err)
	}
	if got := sel.Ignore["grafana"]; len(got) != 1 || got[0].Kind != "Secret" {
		t.Errorf("kest rules = %+v", sel.Ignore)
	}
	if _, ok := sel.Ignore["vault"]; ok {
		t.Error("an excluded deploy got rules")
	}
	if sel, _ = Select(cfg, nil, nil, cfg.DeployNames(), Filter{Only: "deploys", CI: true}); len(sel.Ignore["grafana"]) != 2 {
		t.Errorf("kestci rules = %+v", sel.Ignore)
	}

	for name, rule := range map[string]config.DriftIgnore{
		"unknown deploy":  {Deploy: "typo", Kind: "Secret", Reason: "r"},
		"manifest deploy": {Deploy: "web", Kind: "Secret", Reason: "r"},
		"no reason":       {Deploy: "grafana", Kind: "Secret"},
		"no object":       {Deploy: "grafana", Fields: []string{"data"}, Reason: "r"},
		"bad field":       {Deploy: "grafana", Kind: "Secret", Fields: []string{"data..x"}, Reason: "r"},
		"bad glob":        {Deploy: "grafana", Name: "[", Reason: "r"},
		"bad only":        {Deploy: "grafana", Kind: "Secret", Reason: "r", Only: "ci"},
	} {
		c := &config.Config{Deploys: deploys, Drift: config.DriftConfig{Ignore: []config.DriftIgnore{rule}}}
		if _, err := Select(c, nil, nil, c.DeployNames(), Filter{Only: "deploys"}); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestPrintTable_Ignored(t *testing.T) {
	items := []Item{
		{Kind: "deploy", Name: "grafana", Status: Clean, Ignored: []string{"Secret/grafana: data.admin-password"}},
		{Kind: "deploy", Name: "vault", Status: Drift, Details: []string{"differs from chart: v1.ConfigMap.vault.cfg"}, Ignored: []string{"Secret/vault"}},
	}
	var b bytes.Buffer
	PrintTable(&b, items)
	for _, want := range []string{
		"CLEAN   ignored (drift.ignore): Secret/grafana: data.admin-password",
		"DRIFT   differs from chart: v1.ConfigMap.vault.cfg",
		"ignored (drift.ignore): Secret/vault",
	} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("table missing %q:\n%s", want, b.String())
		}
	}
}

func TestExclusions(t *testing.T) {
	cfg := &config.Config{
		Deploys: map[string]config.Deploy{"web": {Target: "dev", Manifests: "m"}, "db": {Target: "prod", Manifests: "m"}},
		Drift: config.DriftConfig{
			ExcludeRoots:   []config.RootExclusion{{Path: "prd", Reason: "no prd access", Only: "kestci"}},
			ExcludeDeploys: []config.DeployExclusion{{Name: "db", Reason: "generated password"}},
		},
	}
	all := []swoop.Root{{Path: "dev/vpc", Dir: "dev"}, {Path: "prd/vpc", Dir: "prd"}}
	names := func(items []Item) string {
		var s []string
		for _, it := range items {
			s = append(s, it.Kind+" "+it.Name)
		}
		return strings.Join(s, ",")
	}
	got, err := Exclusions(cfg, all, all, []string{"db", "web"}, Filter{})
	if err != nil || names(got) != "deploy db" {
		t.Errorf("kest = %q, %v", names(got), err)
	}
	got, err = Exclusions(cfg, all, all, []string{"db", "web"}, Filter{CI: true})
	if err != nil || names(got) != "root prd/vpc,deploy db" {
		t.Errorf("kestci = %q, %v", names(got), err)
	}
	// Narrowed to dev, an exclusion of prd still validates against every root and lists nothing.
	got, err = Exclusions(cfg, all, all[:1], nil, Filter{CI: true})
	if err != nil || names(got) != "" {
		t.Errorf("narrowed = %q, %v", names(got), err)
	}
	// Nothing selected at all is not an error here, unlike Select.
	if _, err := Exclusions(cfg, all, nil, nil, Filter{}); err != nil {
		t.Errorf("empty: %v", err)
	}
}

func TestIgnoreRules_Kinds(t *testing.T) {
	rule := func(deploy string) config.DriftIgnore {
		return config.DriftIgnore{Deploy: deploy, Kind: "Secret", Reason: "generated"}
	}
	cfg := &config.Config{Deploys: map[string]config.Deploy{
		"chart":  {Chart: "charts/x", Target: "dev"},
		"web":    {Manifests: "k8s/web", Target: "dev"},
		"broken": {Target: "dev"},
		"myapp":  {Nixos: "nixos#myapp-vm", Target: "app-vm"},
	}}
	for deploy, want := range map[string]string{
		"chart":  "",
		"web":    `drift.ignore "web": does not apply to a manifest deploy; a manifest deploy's objects are in git`,
		"myapp":  `drift.ignore "myapp": does not apply to a nixos deploy; a host's system is one store path`,
		"broken": `drift.ignore "broken": deploy "broken": set either chart:`,
		"nope":   `drift.ignore "nope" is not a configured deploy`,
	} {
		cfg.Drift.Ignore = []config.DriftIgnore{rule(deploy)}
		got, err := ignoreRules(cfg, []string{deploy}, Filter{})
		switch {
		case want == "" && (err != nil || len(got[deploy]) != 1):
			t.Errorf("%s: %v %v", deploy, got, err)
		case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
			t.Errorf("%s: %v, want %q", deploy, err, want)
		}
	}
}

// A nixos deploy is skipped, not run against a cluster, and its host is not swept for orphans.
func TestSweep_Nixos(t *testing.T) {
	cfg := &config.Config{
		Targets: map[string]config.TargetConfig{"app-vm": {Host: "myapp-vm"}},
		Deploys: map[string]config.Deploy{"myapp": {Nixos: "nixos#myapp-vm", Target: "app-vm"}},
	}
	orphans := func(target string) (deploy.OrphanReport, error) {
		t.Errorf("orphans looked for on host target %q", target)
		return deploy.OrphanReport{}, nil
	}
	items := Sweep{Cfg: cfg, Progress: io.Discard, Orphans: orphans}.Run(nil, []string{"myapp"})
	if len(items) != 1 || items[0].Status != Skipped || !strings.Contains(items[0].Summary, "not implemented yet") {
		t.Errorf("items = %+v", items)
	}
}
