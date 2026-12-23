package deploy

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/config"
)

func changedCfg(dir string) *config.Config {
	scripts := []string{"scripts/migrate.sh"}
	return &config.Config{
		Sources: config.Sources{Project: filepath.Join(dir, ".kestconfig")},
		Helm:    config.HelmConfig{DeployScripts: []string{"scripts/shared.sh"}},
		Deploys: map[string]config.Deploy{
			"web":    {Target: "dev", Manifests: "k8s/web", PostDeployScripts: []string{"scripts/after.sh"}},
			"local":  {Target: "dev", Chart: "charts/app", Values: []string{"deploys/local.yaml"}, DeployScripts: &scripts},
			"remote": {Target: "dev", Chart: "charts/app", Repo: "https://charts.example.com", Version: "1.0.0"},
			"oci":    {Target: "dev", Chart: "oci://registry.example.com/charts/app"},
		},
		Targets: map[string]config.TargetConfig{"dev": {Cluster: "eks-dev"}},
	}
}

func TestChangedDeploys_Files(t *testing.T) {
	dir := t.TempDir()
	cfg := changedCfg(dir)
	names := cfg.DeployNames()
	for _, tc := range []struct{ file, want string }{
		{"k8s/web/10-deployment.yaml", "web"},
		{"k8s/web/config.json", "web"},
		// kubectl apply -f <dir> reads neither of these.
		{"k8s/web/README.md", ""},
		{"k8s/web/extra/patch.yaml", ""},
		{"k8s/webhook/10-deployment.yaml", ""},
		// A chart with a repo, or an OCI ref, isn't the directory of the same name.
		{"charts/app/templates/deployment.yaml", "local"},
		{"deploys/local.yaml", "local"},
		{"scripts/migrate.sh", "local"},
		// Inherited helm.deploy_scripts; local overrides them.
		{"scripts/shared.sh", "oci,remote,web"},
		{"scripts/after.sh", "web"},
		{"docs/notes.md", ""},
	} {
		got := mustChangedDeploys(t, cfg, nil, nil, false, names, []string{filepath.Join(dir, tc.file)})
		if strings.Join(got, ",") != tc.want {
			t.Errorf("%s selected %v, want %q", tc.file, got, tc.want)
		}
	}

	// Absolute paths are used as written, trailing slash and all.
	cfg.Deploys = map[string]config.Deploy{
		"web":   {Target: "dev", Manifests: filepath.Join(dir, "k8s/web") + "/"},
		"local": {Target: "dev", Chart: filepath.Join(dir, "charts/app") + "/"},
	}
	for file, want := range map[string]string{"k8s/web/10-deployment.yaml": "web", "charts/app/templates/deployment.yaml": "local"} {
		got := mustChangedDeploys(t, cfg, nil, nil, false, cfg.DeployNames(), []string{filepath.Join(dir, file)})
		if strings.Join(got, ",") != want {
			t.Errorf("%s with a trailing-slash absolute path selected %v, want %q", file, got, want)
		}
	}
}

func TestChangedDeploys_Config(t *testing.T) {
	dir := t.TempDir()
	keep := 3
	for _, tc := range []struct {
		name   string
		mutate func(old *config.Config)
		want   string
	}{
		{"unchanged", func(*config.Config) {}, ""},
		{"no config at the ref", nil, "local,oci,remote,web"},
		{"new deploy", func(old *config.Config) { delete(old.Deploys, "web") }, "web"},
		{"chart version", func(old *config.Config) {
			d := old.Deploys["remote"]
			d.Version = "0.9.0"
			old.Deploys["remote"] = d
		}, "remote"},
		{"snapshot settings change no object", func(old *config.Config) {
			d := old.Deploys["web"]
			d.SnapshotKeep, d.SnapshotSkip = &keep, []string{"cache"}
			old.Deploys["web"] = d
		}, ""},
		{"target's cluster", func(old *config.Config) { old.Targets["dev"] = config.TargetConfig{Cluster: "eks-old"} }, "local,oci,remote,web"},
		{"target's snapshot settings", func(old *config.Config) {
			old.Targets["dev"] = config.TargetConfig{Cluster: "eks-dev", Snapshot: config.TargetSnapshotConfig{SkipStorageClasses: []string{"nfs"}}}
		}, ""},
		{"inherited deploy scripts", func(old *config.Config) { old.Helm.DeployScripts = nil }, "oci,remote,web"},
		{"post-deploy scripts", func(old *config.Config) {
			d := old.Deploys["web"]
			d.PostDeployScripts = nil
			old.Deploys["web"] = d
		}, "web"},
	} {
		cfg := changedCfg(dir)
		var old *config.Config
		if tc.mutate != nil {
			old = changedCfg(dir)
			tc.mutate(old)
		}
		got := mustChangedDeploys(t, cfg, changedCfg(dir), old, true, cfg.DeployNames(), nil)
		if strings.Join(got, ",") != tc.want {
			t.Errorf("%s: selected %v, want %q", tc.name, got, tc.want)
		}
	}

	// Deploy scripts the global config supplies are in neither project file, so both sides inherit the same ones.
	global := []string{"scripts/global.sh"}
	cfg, now, old := changedCfg(dir), changedCfg(dir), changedCfg(dir)
	now.Helm, old.Helm = config.HelmConfig{}, config.HelmConfig{}
	inheritScripts(now, global)
	inheritScripts(old, global)
	if got := mustChangedDeploys(t, cfg, now, old, true, cfg.DeployNames(), nil); len(got) != 0 {
		t.Errorf("global deploy scripts selected %v, want nothing", got)
	}
	// Opting one deploy out of them is a change to that deploy.
	d := now.Deploys["web"]
	d.DeployScripts = &[]string{}
	now.Deploys["web"] = d
	if got := mustChangedDeploys(t, cfg, now, old, true, cfg.DeployNames(), nil); strings.Join(got, ",") != "web" {
		t.Errorf("opting out of global deploy scripts selected %v, want web", got)
	}
}

func TestSelect_Changed(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("needs git")
	}
	dir := t.TempDir()
	// Deploy scripts only the global config supplies: in the project file at neither commit.
	globalPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(globalPath, []byte("helm:\n  deploy_scripts: [scripts/global.sh]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	config.SetGlobalConfigPath(globalPath)
	t.Cleanup(func() { config.SetGlobalConfigPath("") })
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(path, content string) {
		t.Helper()
		full := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const before = `targets:
  dev: {cluster: eks-dev}
deploys:
  web: {manifests: k8s/web, target: dev}
  db: {manifests: k8s/db, target: dev}
  gone: {manifests: k8s/gone, target: dev}
  grafana: {chart: grafana, repo: https://charts.example.com, version: "7.3.0", target: dev}
`
	write(".kestconfig", before)
	write("k8s/web/10-deployment.yaml", "a: 1\n")
	write("k8s/db/10-statefulset.yaml", "a: 1\n")
	git("init", "-q", "-b", "main")
	git("add", ".")
	git("commit", "-q", "-m", "one")

	after := strings.Replace(strings.Replace(before, `"7.3.0"`, `"8.0.0"`, 1), "  gone: {manifests: k8s/gone, target: dev}\n", "", 1)
	write(".kestconfig", after)
	write("k8s/web/10-deployment.yaml", "a: 2\n")
	// A file moved between deploys changes both: the one it left still has the object applied.
	if err := os.Mkdir(filepath.Join(dir, "k8s/cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	git("mv", "k8s/db/10-statefulset.yaml", "k8s/cache/10-statefulset.yaml")
	git("commit", "-q", "-am", "two")

	load := func(content string) *config.Config {
		t.Helper()
		cfg, err := config.Parse([]byte(content))
		if err != nil {
			t.Fatal(err)
		}
		cfg.Sources.Project = filepath.Join(dir, ".kestconfig")
		// As the global config would supply them: not in the project file at either commit.
		cfg.Helm.DeployScripts = []string{"scripts/global.sh"}
		return cfg
	}
	cfg := load(after)

	sel, err := Select(cfg, Selection{Changed: "HEAD~1"})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(sel.Names, ","); got != "db,grafana,web" {
		t.Errorf("changed since HEAD~1 = %q, want db,grafana,web", got)
	}
	if got := strings.Join(sel.Removed, ","); got != "gone" {
		t.Errorf("removed = %q, want gone", got)
	}
	// Its manifests were never committed, so git can't say where its record went.
	if notes := strings.Join(sel.Notes(), "\n"); !strings.Contains(notes, `deploy "gone" was removed`) || !strings.Contains(notes, "where its record was can't be told (k8s/gone isn't in git at ") {
		t.Errorf("notes = %q", notes)
	}

	// On main the merge-base is HEAD, so only uncommitted changes count.
	sel, err = Select(cfg, Selection{Changed: "true"})
	if err != nil || len(sel.Names) != 0 {
		t.Errorf("changed since merge-base = %v, %v; want nothing", sel.Names, err)
	}
	if notes := strings.Join(sel.Notes(), "\n"); !strings.Contains(notes, "no deploys changed since") {
		t.Errorf("notes = %q", notes)
	}

	// A new file nobody has added yet is still something the next apply reads.
	write("k8s/db/20-service.yaml", "a: 1\n")
	if sel, err = Select(cfg, Selection{Changed: "true"}); err != nil || strings.Join(sel.Names, ",") != "db" {
		t.Errorf("with an untracked manifest = %v, %v; want db", sel.Names, err)
	}
	if err := os.Remove(filepath.Join(dir, "k8s/db/20-service.yaml")); err != nil {
		t.Fatal(err)
	}

	// git quotes a non-ASCII name unless asked for NUL-separated output; tracked and untracked take different commands.
	write("k8s/db/café.yaml", "a: 1\n")
	if sel, err = Select(cfg, Selection{Changed: "true"}); err != nil || strings.Join(sel.Names, ",") != "db" {
		t.Errorf("with an untracked non-ASCII manifest = %v, %v; want db", sel.Names, err)
	}
	git("add", "k8s/db/café.yaml")
	if sel, err = Select(cfg, Selection{Changed: "true"}); err != nil || strings.Join(sel.Names, ",") != "db" {
		t.Errorf("with a staged non-ASCII manifest = %v, %v; want db", sel.Names, err)
	}
	git("rm", "-q", "-f", "k8s/db/café.yaml")

	if _, err := Select(cfg, Selection{Changed: "no-such-ref"}); err == nil {
		t.Error("an unknown ref wasn't an error")
	}
	if _, err := Select(cfg, Selection{Target: "prod"}); err == nil {
		t.Error("a target with no deploys wasn't an error")
	}
	if _, err := Select(cfg, Selection{Target: "prod", Changed: "HEAD~1"}); err == nil {
		t.Error("a target with no deploys wasn't an error under --changed")
	}

	// Removing the last deploy is an empty selection that names what was removed, not an error.
	const empty = "targets:\n  dev: {cluster: eks-dev}\n"
	write(".kestconfig", empty)
	sel, err = Select(load(empty), Selection{Changed: "HEAD"})
	if err != nil || len(sel.Names) != 0 || strings.Join(sel.Removed, ",") != "db,grafana,web" {
		t.Errorf("last deploys removed = %+v, %v; want no names, removed db,grafana,web", sel, err)
	}
	if got, want := sel.RemovedRecord("grafana"), "its record is helm release grafana in the namespace HELM_NAMESPACE or the kube context gave it, on target dev"; got != want {
		t.Errorf("grafana's record = %q, want %q", got, want)
	}
	if _, err := Select(load(empty), Selection{}); err == nil {
		t.Error("no deploys at all wasn't an error without --changed")
	}

	// A removed: entry is listed like a deploy, so a pipeline that deploys each listed name carries it out.
	const removing = empty + "removed:\n  - {deploy: web, target: dev}\n"
	write(".kestconfig", removing)
	sel, err = Select(load(removing), Selection{Changed: "HEAD"})
	if err != nil || len(sel.Names) != 0 || strings.Join(sel.Removals, ",") != "web" || strings.Join(sel.Listed(), ",") != "web" {
		t.Errorf("a new removed: entry = %+v, %v; want no names, removal web", sel, err)
	}
	notes := strings.Join(sel.Notes(), "\n")
	if !strings.Contains(notes, `deploy "web" was removed from .kestconfig since `) || !strings.Contains(notes, "a removed: entry has a deploy run delete what it left") {
		t.Errorf("notes for a covered removal = %q", notes)
	}
	if strings.Contains(notes, `deploy "web" was removed from .kestconfig since HEAD; nothing deploys it now`) || !strings.Contains(notes, `deploy "db" was removed`) {
		t.Errorf("notes = %q; want web covered and db not", notes)
	}
	if sel, err = Select(load(removing), Selection{}); err != nil || strings.Join(sel.Listed(), ",") != "web" {
		t.Errorf("removals alone = %v, %v; want web listed", sel.Listed(), err)
	}
	if sel, err = Select(load(removing), Selection{Target: "dev"}); err != nil || strings.Join(sel.Listed(), ",") != "web" {
		t.Errorf("removals on a target = %v, %v; want web listed", sel.Listed(), err)
	}
	if _, err := Select(load(removing), Selection{Target: "prod"}); err == nil {
		t.Error("a target with no deploys and no removals wasn't an error")
	}

	// An entry for another target doesn't cover the deploy: its objects on dev stay.
	const elsewhere = "targets:\n  dev: {cluster: eks-dev}\n  prod: {cluster: eks-prod}\nremoved:\n  - {deploy: web, target: prod}\n"
	write(".kestconfig", elsewhere)
	if sel, err = Select(load(elsewhere), Selection{Changed: "HEAD"}); err != nil || !strings.Contains(strings.Join(sel.Notes(), "\n"), `deploy "web" was removed from .kestconfig since HEAD; nothing deploys it now`) {
		t.Errorf("a removed: entry on another target = %q, %v; want web reported as left behind", sel.Notes(), err)
	}
	write(".kestconfig", removing)

	// Under a ref only the entries it didn't have are listed; without one, every entry still in config is.
	git("commit", "-q", "-am", "three")
	const removingTwo = removing + "  - {deploy: db, target: dev}\n"
	write(".kestconfig", removingTwo)
	if sel, err = Select(load(removingTwo), Selection{Changed: "HEAD"}); err != nil || strings.Join(sel.Removals, ",") != "db" {
		t.Errorf("a second removed: entry = %v, %v; want db alone", sel.Removals, err)
	}
	if sel, err = Select(load(removingTwo), Selection{}); err != nil || strings.Join(sel.Listed(), ",") != "db,web" {
		t.Errorf("every removal = %v, %v; want db,web", sel.Listed(), err)
	}
	// An entry whose settings changed is carried out again.
	const removingMore = empty + "removed:\n  - {deploy: web, target: dev, prune_limit: 25}\n"
	write(".kestconfig", removingMore)
	if sel, err = Select(load(removingMore), Selection{Changed: "HEAD"}); err != nil || strings.Join(sel.Removals, ",") != "web" {
		t.Errorf("a changed removed: entry = %v, %v; want web", sel.Removals, err)
	}
}

func TestCheckSymlinks(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"shared", "k8s/web", "k8s/db", "charts/real"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "shared/10-deployment.yaml"), []byte("a: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{
		"k8s/linked":                "../shared",
		"k8s/db/10-deployment.yaml": "../../shared/10-deployment.yaml",
		"charts/app":                "real",
	} {
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}
	cfg := &config.Config{
		Sources: config.Sources{Project: filepath.Join(dir, ".kestconfig")},
		Deploys: map[string]config.Deploy{
			"web":    {Target: "dev", Manifests: "k8s/web"},
			"linked": {Target: "dev", Manifests: "k8s/linked"},
			"db":     {Target: "dev", Manifests: "k8s/db"},
			"chart":  {Target: "dev", Chart: "charts/app"},
			// Not in this repo, whatever charts/app is locally.
			"remote":  {Target: "dev", Chart: "charts/app", Repo: "https://charts.example.com"},
			"missing": {Target: "dev", Manifests: "k8s/gone"},
		},
	}
	if err := checkSymlinks(cfg, []string{"web", "remote", "missing"}); err != nil {
		t.Errorf("no symlinked inputs, got %v", err)
	}
	err := checkSymlinks(cfg, cfg.DeployNames())
	if err == nil {
		t.Fatal("symlinked inputs weren't refused")
	}
	for _, want := range []string{"chart: charts/app", "db: k8s/db/10-deployment.yaml", "linked: k8s/linked", "DON'T USE SYMLINKS"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error missing %q:\n%v", want, err)
		}
	}
	for _, clean := range []string{"web:", "remote:", "missing:"} {
		if strings.Contains(err.Error(), clean) {
			t.Errorf("error names %q:\n%v", clean, err)
		}
	}
}

func TestPrintSelection(t *testing.T) {
	var b bytes.Buffer
	if err := PrintSelection(&b, nil, true); err != nil || b.String() != "[]\n" {
		t.Errorf("empty JSON = %q, %v", b.String(), err)
	}
	b.Reset()
	if err := PrintSelection(&b, []string{"db", "web"}, true); err != nil || b.String() != "[\"db\",\"web\"]\n" {
		t.Errorf("JSON = %q, %v", b.String(), err)
	}
	b.Reset()
	if err := PrintSelection(&b, []string{"db", "web"}, false); err != nil || b.String() != "db\nweb\n" {
		t.Errorf("lines = %q, %v", b.String(), err)
	}
}

func TestCheckBatchFlags(t *testing.T) {
	for _, tc := range []struct {
		name          string
		changed       string
		list, asJSON  bool
		nargs, atDash int
		ok            bool
	}{
		{"single app", "", false, false, 1, -1, true},
		{"--changed", "true", false, false, 0, -1, true},
		{"--changed with passthrough", "true", false, false, 1, 0, true},
		// `--changed HEAD~1` leaves the ref as an argument.
		{"--changed ref as an argument", "true", false, false, 1, -1, false},
		{"--list app", "", true, false, 1, -1, false},
		{"--json alone", "", false, true, 0, -1, false},
		{"--list --json", "", true, true, 0, -1, true},
	} {
		if err := CheckBatchFlags(tc.changed, tc.list, tc.asJSON, tc.nargs, tc.atDash); (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want ok=%v", tc.name, err, tc.ok)
		}
	}
}

func TestRows(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("needs git")
	}
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(path string) {
		t.Helper()
		full := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("a: 1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	config.SetGlobalConfigPath(filepath.Join(t.TempDir(), "none.yaml"))
	t.Cleanup(func() { config.SetGlobalConfigPath("") })
	const committed = `deploys:
  web: {manifests: k8s/web, target: dev}
  db: {manifests: k8s/db, target: dev}
  cache: {manifests: k8s/cache, target: dev, namespace: cache}
  grafana: {chart: grafana, repo: https://charts.example.com, version: "7.3.0", target: prod}
  loki: {chart: loki, repo: https://charts.example.com, version: "6.0.0", target: prod}
  api: {manifests: k8s/api, target: dev}
  linked: {manifests: k8s/linked, target: dev}
`
	writeConfig := func(content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, ".kestconfig"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeConfig(committed)
	write("k8s/web/10-deployment.yaml")
	write("k8s/db/10-statefulset.yaml")
	write("k8s/api/10-deployment.yaml")
	write("shared/10-deployment.yaml")
	if err := os.Symlink("../shared", filepath.Join(dir, "k8s/linked")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	git("init", "-q", "-b", "main")
	git("add", ".")
	git("commit", "-q", "-m", "one")
	// Untracked, in a directory git would otherwise report as one entry; and a rename, dirty on both sides.
	write("k8s/cache/10-deployment.yaml")
	git("mv", "k8s/db/10-statefulset.yaml", "k8s/moved.yaml")
	// Staged, then put back in the working tree only: still uncommitted.
	if err := os.WriteFile(filepath.Join(dir, "k8s/api/10-deployment.yaml"), []byte("a: 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "k8s/api/10-deployment.yaml")
	write("k8s/api/10-deployment.yaml")
	// An uncommitted version bump exists only in .kestconfig, and dirties that deploy alone.
	edited := strings.Replace(committed, `"7.3.0"`, `"8.0.0"`, 1)
	writeConfig(edited)

	cfg, err := config.Parse([]byte(edited))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Sources.Project = filepath.Join(dir, ".kestconfig")
	rows := Rows(cfg, cfg.DeployNames(), nil)
	var b bytes.Buffer
	PrintRows(&b, rows)
	got := b.String()
	for _, want := range []string{
		"NAME     KIND      TARGET  NAMESPACE  SOURCE      VERSION  RECORD    DIRTY",
		"api      manifest  dev     -          k8s/api     -        unplaced  *",
		"cache    manifest  dev     cache      k8s/cache   -        unplaced  *",
		"db       manifest  dev     -          k8s/db      -        unplaced  *",
		"grafana  helm      prod    -          grafana     8.0.0    release   *",
		// A change behind the symlink can't be seen, so this isn't reported clean.
		"linked   manifest  dev     -          k8s/linked  -        unplaced  ?",
		"loki     helm      prod    -          loki        6.0.0    release   \n",
		"web      manifest  dev     -          k8s/web     -        unplaced  \n",
		"unplaced = no record",
		"7 deploy(s)",
		"DON'T USE SYMLINKS",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("table missing %q:\n%s", want, got)
		}
	}
}

func mustChangedDeploys(t *testing.T, cfg, now, old *config.Config, configChanged bool, names, files []string) []string {
	t.Helper()
	got, err := changedDeploys(cfg, now, old, configChanged, names, files)
	if err != nil {
		t.Fatal(err)
	}
	return got
}
