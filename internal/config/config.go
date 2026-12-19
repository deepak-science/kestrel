package config

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/adrg/xdg"
	"github.com/deepak-science/kestrel/internal/fieldpath"
	"gopkg.in/yaml.v3"
)

type Config struct {
	Helm       HelmConfig       `yaml:"helm,omitempty"`
	Terraform  TerraformConfig  `yaml:"terraform,omitempty"`
	Swoop      SwoopConfig      `yaml:"swoop,omitempty"`
	AWS        AWSConfig        `yaml:"aws,omitempty"`
	Kubernetes KubernetesConfig `yaml:"kubernetes,omitempty"`

	// Targets are named deployment targets for helm (project config, committed).
	// Each maps a name (= values file) to a cluster.
	Targets map[string]TargetConfig `yaml:"targets,omitempty"`

	// Directories maps top-level directory names to AWS account IDs (project config).
	// Used for centralized IaC repos where auto-discovery might miss some dirs.
	Directories map[string]string `yaml:"directories,omitempty"`

	// Roots holds per-root settings (project config), keyed by a root path as `kest swoop list` shows it, or a directory of roots.
	// The longest matching key applies.
	Roots map[string]RootConfig `yaml:"roots,omitempty"`

	// Deploys are named app deploys (project config). Each deploys one app to a
	// target via a helm chart or a directory of raw manifests; the executor is
	// inferred from which source is set. See internal/deploy.
	Deploys map[string]Deploy `yaml:"deploys,omitempty"`

	// Removed lists deploys taken out of deploys: whose objects are to be deleted from a target (project config).
	Removed []Removed `yaml:"removed,omitempty"`

	// Snapshot holds defaults for `kest snapshot` / `deploy --snapshot` (project config).
	Snapshot SnapshotConfig `yaml:"snapshot,omitempty"`

	// Drift configures the `drift` sweep (project config).
	Drift DriftConfig `yaml:"drift,omitempty"`

	// Coverage tunes the "nothing deploys this" checks in `kest doctor` (project config).
	Coverage CoverageConfig `yaml:"coverage,omitempty"`

	Guards GuardsConfig `yaml:"guards,omitempty"`

	// Project names the project in deploy records, so two projects' records can be told apart (project config). Empty uses the origin remote.
	Project string `yaml:"project,omitempty"`
	// Records is whether a deploy writes a record of itself to the cluster (project config). nil is on; a target or a deploy can override it.
	Records *bool `yaml:"records,omitempty"`
	// RecordNamespace is where a manifest deploy's record goes when neither the deploy nor its target says and its manifests don't settle on one namespace (project config).
	RecordNamespace string `yaml:"record_namespace,omitempty"`
	// Inventory is whether a manifest deploy's record lists the objects it applied (project config). nil is off; a deploy can override it.
	Inventory *bool `yaml:"inventory,omitempty"`

	// Raw layers preserved for source-aware commands (not serialised).
	ProjectTargets map[string]TargetConfig `yaml:"-"`
	Sources        Sources                 `yaml:"-"`
}

// TargetConfig defines a deployment target in project config.
type TargetConfig struct {
	Cluster string `yaml:"cluster,omitempty"`
	// Host is the SSH destination (a ~/.ssh/config Host, or user@host) of a NixOS host. A target sets cluster: or host:, not both.
	Host       string `yaml:"host,omitempty"`
	AWSAccount string `yaml:"aws_account,omitempty"` // 12-digit AWS account ID
	Region     string `yaml:"region,omitempty"`      // AWS region (e.g. us-east-1)

	// Kubeconfig is an optional explicit kubeconfig file (path relative to the
	// project root), e.g. one written by a terraform output. Empty uses the
	// ambient kubeconfig ($KUBECONFIG / ~/.kube/config).
	Kubeconfig string `yaml:"kubeconfig,omitempty"`

	// Snapshot holds snapshot settings for every deploy on this target.
	Snapshot TargetSnapshotConfig `yaml:"snapshot,omitempty"`

	// Records overrides the top-level records: for every deploy on this target.
	Records *bool `yaml:"records,omitempty"`
	// RecordNamespace overrides the top-level record_namespace: for this target.
	RecordNamespace string `yaml:"record_namespace,omitempty"`
}

// TargetSnapshotConfig describes the target cluster's storage for `kest snapshot` / `deploy --snapshot`.
type TargetSnapshotConfig struct {
	// SkipStorageClasses leaves PVCs of these storage classes out of every deploy's snapshots; "" matches PVCs with no storage class.
	SkipStorageClasses []string `yaml:"skip_storage_classes,omitempty"`
}

// RootConfig is the per-root settings block under `roots:`.
type RootConfig struct {
	// Target binds the root to a target: its cluster becomes the root's kube context (KUBE_CTX), and its aws_account the AWS fallback in place of `-e`.
	Target string `yaml:"target,omitempty"`
}

// Deploy defines a single named app deploy. Exactly one source must be set:
// Chart (helm executor), Manifests (kubectl executor) or Nixos (a NixOS host's system); see Kind.
type Deploy struct {
	// --- helm source (Chart set) ---
	// Chart is a helm chart: a local path (charts/app), an OCI ref
	// (oci://ghcr.io/org/chart), or — with Repo — a chart name in a repo.
	Chart string `yaml:"chart,omitempty"`
	// Repo is a helm chart repository URL (passed as --repo). Optional; used
	// with a bare chart name for third-party charts not referenced by OCI.
	Repo string `yaml:"repo,omitempty"`
	// Version pins the chart version (--version). Optional.
	Version string `yaml:"version,omitempty"`
	// ReleaseName overrides the helm release name. Empty defaults to the
	// deploy's key in the deploys map.
	ReleaseName string `yaml:"release_name,omitempty"`
	// Set holds inline --set key=value overrides. Optional.
	Set map[string]string `yaml:"set,omitempty"`

	// --- manifest source (Manifests set) ---
	// Manifests is a directory or file applied with `kubectl apply -f`.
	Manifests string `yaml:"manifests,omitempty"`
	// ServerSide applies with `kubectl apply --server-side --field-manager=kest`; nil means on for manifest deploys.
	ServerSide *bool `yaml:"server_side,omitempty"`

	// --- nixos source (Nixos set) ---
	// Nixos is a flake reference to one nixosConfigurations attribute, <flake path>#<name>, the path relative to the project root.
	Nixos string `yaml:"nixos,omitempty"`

	// --- common ---
	// Target is the deployment target (key in targets:). Required.
	Target string `yaml:"target"`
	// Namespace overrides the namespace (helm --namespace / kubectl
	// --namespace). Empty lets the chart/manifests carry their own.
	Namespace string `yaml:"namespace,omitempty"`
	// Values lists helm values files (paths relative to the project root),
	// layered in order. Helm-only.
	Values []string `yaml:"values,omitempty"`
	// DeployScripts overrides the top-level helm.deploy_scripts for this
	// deploy. nil = inherit; [] = skip.
	DeployScripts *[]string `yaml:"deploy_scripts,omitempty"`
	// PostDeployScripts run after a successful apply, and after its rollout wait. Not inherited.
	PostDeployScripts []string `yaml:"post_deploy_scripts,omitempty"`
	// SnapshotClass is the VolumeSnapshotClass for `kest snapshot` / `deploy --snapshot`.
	// Empty picks, per PVC, the default (or only) class for its storage driver.
	SnapshotClass string `yaml:"snapshot_class,omitempty"`
	// SnapshotSkip lists PVCs to leave out of snapshots, as globs on the PVC name or namespace/name.
	SnapshotSkip []string `yaml:"snapshot_skip,omitempty"`
	// SnapshotKeep is how many ready kest snapshots to keep per PVC. nil inherits snapshot.keep; 0 keeps them all.
	SnapshotKeep *int `yaml:"snapshot_keep,omitempty"`
	// SnapshotOnDeploy is whether an apply snapshots first. nil inherits snapshot.on_deploy.
	SnapshotOnDeploy *bool `yaml:"snapshot_on_deploy,omitempty"`
	// Records overrides the target's and the top-level records: for this deploy.
	Records *bool `yaml:"records,omitempty"`
	// RecordNamespace pins the namespace a manifest deploy's record goes in. Manifest-only: a helm deploy's record is its release.
	RecordNamespace string `yaml:"record_namespace,omitempty"`
	// Inventory overrides the top-level inventory: for this deploy. Manifest-only: a helm release already lists its objects.
	Inventory *bool `yaml:"inventory,omitempty"`
	// Prune deletes, after a successful apply, the objects this deploy applied before and no longer does. It implies inventory. Manifest-only: helm prunes its own releases.
	Prune bool `yaml:"prune,omitempty"`
	// PruneProtected names the protected kinds (ProtectedKinds) this deploy's pruning may delete.
	PruneProtected []string `yaml:"prune_protected,omitempty"`
	// PruneLimit is the most objects one deploy may prune. nil is DefaultPruneLimit.
	PruneLimit *int `yaml:"prune_limit,omitempty"`
}

// Removed asks for what a deploy that is gone from deploys: left on a target to be deleted.
// It is the only way kest deletes for a deploy it no longer has, and it stays in config until that is done.
type Removed struct {
	// Deploy is the name the deploy had.
	Deploy string `yaml:"deploy"`
	Target string `yaml:"target"`
	// PruneProtected and PruneLimit are what they are on a deploy with prune: true.
	PruneProtected []string `yaml:"prune_protected,omitempty"`
	PruneLimit     *int     `yaml:"prune_limit,omitempty"`
}

// RemovedFor lists the removed: entries for a deploy name on a target. Either left empty matches any.
func (c *Config) RemovedFor(name, target string) []Removed {
	var out []Removed
	for _, r := range c.Removed {
		if (name == "" || r.Deploy == name) && (target == "" || r.Target == target) {
			out = append(out, r)
		}
	}
	return out
}

// MaxPrune is the most objects one run may delete for the entry.
func (r Removed) MaxPrune() int {
	return Deploy{PruneLimit: r.PruneLimit}.MaxPrune()
}

// ProtectedKinds are reported by pruning and not deleted unless the deploy lists them in prune_protected: deleting one takes data along.
var ProtectedKinds = []string{"PersistentVolumeClaim", "PersistentVolume"}

// UnprunedKinds are never pruned: deleting one deletes everything inside it, or every object of its kind, whoever applied those.
var UnprunedKinds = []string{"Namespace", "CustomResourceDefinition"}

// DefaultPruneLimit is the most objects one deploy prunes when it sets no prune_limit. A plan over the limit deletes nothing.
const DefaultPruneLimit = 10

// Deploy executor kinds.
const (
	DeployHelm     = "helm"
	DeployManifest = "manifest"
	DeployNixos    = "nixos"
)

// Kind reports which executor a deploy uses: DeployHelm when Chart is set,
// DeployManifest when Manifests is set, DeployNixos when Nixos is set, or ""
// when the deploy is invalid (no source, or several). Validate surfaces the invalid case.
func (d Deploy) Kind() string {
	switch d.sources() {
	case "chart":
		return DeployHelm
	case "manifests":
		return DeployManifest
	case "nixos":
		return DeployNixos
	default:
		return ""
	}
}

// sources lists the source keys the deploy sets, in a fixed order, joined by ", ".
func (d Deploy) sources() string {
	var set []string
	for _, s := range []struct{ key, value string }{{"chart", d.Chart}, {"manifests", d.Manifests}, {"nixos", d.Nixos}} {
		if s.value != "" {
			set = append(set, s.key)
		}
	}
	return strings.Join(set, ", ")
}

// UsesServerSide reports whether a manifest deploy applies server-side, the default unless server_side: false.
func (d Deploy) UsesServerSide() bool {
	return d.Kind() == DeployManifest && (d.ServerSide == nil || *d.ServerSide)
}

// Validate returns an error if the deploy is not exactly one of helm/manifest/nixos,
// is missing a target, or sets a key its kind doesn't accept. name is the deploy's key, for the message.
// Whether its target's kind takes it is Config.validateDeployTargets, since that needs the targets.
func (d Deploy) Validate(name string) error {
	switch sources := d.sources(); {
	case sources == "":
		return fmt.Errorf("deploy %q: set either chart: (helm), manifests: (kubectl) or nixos: (a NixOS host)", name)
	case strings.Contains(sources, ","):
		return fmt.Errorf("deploy %q: set only one of chart:, manifests: or nixos:, not %s", name, sources)
	case d.Target == "":
		return fmt.Errorf("deploy %q: target is required", name)
	}
	if d.Nixos != "" {
		if err := validateNixosRef(d.Nixos); err != nil {
			return fmt.Errorf("deploy %q: nixos %q %s; give <flake path>#<name>, such as nixos#myapp-vm", name, d.Nixos, err)
		}
	}
	kind := d.Kind()
	accepts, _ := DeployAccepts(kind)
	if err := accepts.checkKeys(fmt.Sprintf("deploy %q", name), kind, "deploy", d); err != nil {
		return err
	}
	if d.RecordNamespace != "" && !IsDNSLabel(d.RecordNamespace) {
		return fmt.Errorf("deploy %q: record_namespace %q is not a namespace name", name, d.RecordNamespace)
	}
	switch {
	case d.Prune && d.Inventory != nil && !*d.Inventory:
		return fmt.Errorf("deploy %q: prune: true goes by the inventory, and inventory: false turns it off", name)
	case len(d.PruneProtected) > 0 && !d.Prune:
		return fmt.Errorf("deploy %q: prune_protected does nothing without prune: true", name)
	case d.PruneLimit != nil && !d.Prune:
		return fmt.Errorf("deploy %q: prune_limit does nothing without prune: true", name)
	case d.PruneLimit != nil && *d.PruneLimit < 1:
		return fmt.Errorf("deploy %q: prune_limit must be at least 1; take prune: true off to prune nothing", name)
	}
	for _, kind := range d.PruneProtected {
		if slices.Contains(UnprunedKinds, kind) {
			return fmt.Errorf("deploy %q: prune_protected: a %s is never pruned, since deleting one deletes what others put in it or made of it; delete it by hand", name, kind)
		}
		if !slices.Contains(ProtectedKinds, kind) {
			return fmt.Errorf("deploy %q: prune_protected: %q is not a protected kind (%s); every other kind is pruned already", name, kind, strings.Join(ProtectedKinds, ", "))
		}
	}
	if d.SnapshotKeep != nil && *d.SnapshotKeep < 0 {
		return fmt.Errorf("deploy %q: snapshot_keep can't be negative", name)
	}
	for _, pat := range d.SnapshotSkip {
		if _, err := path.Match(pat, ""); err != nil {
			return fmt.Errorf("deploy %q: snapshot_skip %q: %w", name, pat, err)
		}
	}
	return nil
}

// validateNixosRef checks a nixos: flake ref without Nix or the filesystem, returning what is wrong with it.
func validateNixosRef(ref string) error {
	flake, attr, ok := strings.Cut(ref, "#")
	switch {
	case !ok || flake == "" || attr == "":
		return fmt.Errorf("is not <flake path>#<name>")
	case strings.Contains(attr, "#"):
		return fmt.Errorf("has more than one #")
	case strings.Contains(flake, ":"):
		return fmt.Errorf("is a URL or scheme ref; the flake path is a directory relative to the project root")
	case path.IsAbs(flake) || filepath.IsAbs(flake):
		return fmt.Errorf("has an absolute flake path; it is relative to the project root")
	case strings.Contains(flake, "?"):
		// Nix reads ?dir=, ?submodules= and the like as flake attributes, outside what this check sees.
		return fmt.Errorf("has a query in the flake path; give just the directory")
	case strings.ContainsFunc(flake, unicode.IsSpace):
		return fmt.Errorf("has whitespace in the flake path")
	}
	if c := path.Clean(filepath.ToSlash(flake)); c == ".." || strings.HasPrefix(c, "../") {
		return fmt.Errorf("has a flake path outside the project root")
	}
	switch {
	case strings.Contains(attr, "."):
		return fmt.Errorf("names an attribute path; give just the host name, which kest looks up in nixosConfigurations")
	case strings.ContainsFunc(attr, unicode.IsSpace):
		return fmt.Errorf("has whitespace in the name")
	}
	return nil
}

// AWSConfig holds AWS-specific user configuration.
type AWSConfig struct {
	// Accounts maps AWS account IDs to access credentials (user config).
	Accounts map[string]AWSAccountConfig `yaml:"accounts,omitempty"`

	// AutoSSOLogin enables automatic aws sso login when a session is expired.
	AutoSSOLogin bool `yaml:"auto_sso_login,omitempty"`
}

// GuardsConfig turns individual kest apply guards off on this machine.
// It is read from the global config only, so a repo can't ship disabled guards.
type GuardsConfig struct {
	RequireCI            *bool `yaml:"require_ci,omitempty"`
	RequireCleanWorktree *bool `yaml:"require_clean_worktree,omitempty"`
	RequireMainForProd   *bool `yaml:"require_main_for_prod,omitempty"`
}

func boolOr(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

func (g GuardsConfig) CI() bool            { return boolOr(g.RequireCI, true) }
func (g GuardsConfig) CleanWorktree() bool { return boolOr(g.RequireCleanWorktree, true) }
func (g GuardsConfig) MainForProd() bool   { return boolOr(g.RequireMainForProd, true) }

// Disabled lists the yaml names of guards turned off.
func (g GuardsConfig) Disabled() []string {
	var off []string
	if !g.CI() {
		off = append(off, "require_ci")
	}
	if !g.CleanWorktree() {
		off = append(off, "require_clean_worktree")
	}
	if !g.MainForProd() {
		off = append(off, "require_main_for_prod")
	}
	return off
}

func (g GuardsConfig) isSet() bool {
	return g.RequireCI != nil || g.RequireCleanWorktree != nil || g.RequireMainForProd != nil
}

// AWSAccountConfig maps an AWS account ID to access credentials.
type AWSAccountConfig struct {
	AwsProfile string `yaml:"aws_profile,omitempty"`
}

// KubernetesConfig holds Kubernetes-specific user configuration.
type KubernetesConfig struct {
	// Contexts maps cluster names to kube context strings (user config).
	// If empty, cluster names are matched against kubeconfig at autoconfigure time.
	Contexts map[string]string `yaml:"contexts,omitempty"`
}

// Sources records the file paths that contributed to the loaded config.
type Sources struct {
	Global  string // XDG config path (may be empty if not found)
	Project string // project-level .kestconfig (may be empty if not found)
}

// HelmConfig holds helm settings shared across deploys.
type HelmConfig struct {
	// DeployScripts run before a deploy; deploys inherit these unless they set
	// their own deploy_scripts.
	DeployScripts []string `yaml:"deploy_scripts,omitempty"`
}

type TerraformConfig struct {
	IACDir string `yaml:"iac_dir,omitempty"`

	// Command is the terraform-compatible CLI to invoke (e.g. "terraform"
	// or "tofu"). Empty defaults to "terraform". Overridden at runtime by
	// the $KEST_TERRAFORM_COMMAND environment variable.
	Command string `yaml:"command,omitempty"`

	// VersionManager is the version-manager CLI kest uses for
	// .terraform-version handling: "tfenv", "tofuenv", or "off" to disable
	// kest's version-manager integration entirely. Empty auto-detects:
	// "tofuenv" when Command is "tofu", else "tfenv". Overridden by
	// $KEST_TERRAFORM_VERSION_MANAGER.
	VersionManager string `yaml:"version_manager,omitempty"`

	// WriteVersion writes a .terraform-version file into roots that lack
	// one, pinning DefaultVersion or the currently active terraform version.
	WriteVersion bool `yaml:"write_version,omitempty"`

	// DefaultVersion is the version written to .terraform-version when
	// WriteVersion is enabled. If empty, the currently active terraform
	// version is detected and used instead.
	DefaultVersion string `yaml:"default_version,omitempty"`

	// AutoInstallPinned automatically installs the pinned terraform
	// version (from .terraform-version) via the configured VersionManager
	// when a mismatch is detected, without prompting. Skipped in CI.
	AutoInstallPinned bool `yaml:"auto_install_pinned,omitempty"`

	// VersionChecks names the findings `swoop versions --check` fails on: "skew", "pin", "lock".
	// Empty means unset: skew alone, or the global list when this is the project's.
	VersionChecks []string `yaml:"version_checks,omitempty"`
}

// SwoopConfig holds user preferences for the swoop subsystem.
type SwoopConfig struct {
	// CDMode controls which shell command swoop cd emits: "cd" (default) or "pushd".
	CDMode string `yaml:"cd_mode,omitempty"`

	// Editor overrides $EDITOR for swoop edit. Empty means use $EDITOR.
	Editor string `yaml:"editor,omitempty"`

	// SortOrder controls root ordering: "recent" (default) or "alpha".
	SortOrder string `yaml:"sort_order,omitempty"`
}

type SnapshotConfig struct {
	// Keep is how many ready kest snapshots to keep per PVC; deploys inherit it unless they set snapshot_keep.
	// Zero keeps them all.
	Keep int `yaml:"keep,omitempty"`
	// OnDeploy makes every apply snapshot first, as if --snapshot were passed; deploys inherit it unless they set snapshot_on_deploy.
	OnDeploy bool `yaml:"on_deploy,omitempty"`
}

// CoverageConfig holds what the coverage checks leave alone.
type CoverageConfig struct {
	// IgnoreDirs are manifest or chart directories, or directories above them, that are meant to have no deploys: entry (templates, scratch).
	IgnoreDirs []string `yaml:"ignore_dirs,omitempty"`
}

// DriftConfig lists the checks a drift sweep skips.
type DriftConfig struct {
	ExcludeRoots   []RootExclusion   `yaml:"exclude_roots,omitempty"`
	ExcludeDeploys []DeployExclusion `yaml:"exclude_deploys,omitempty"`
	// Ignore lists what a helm deploy's check leaves out, finer than a whole deploy: objects, or fields of them.
	Ignore []DriftIgnore `yaml:"ignore,omitempty"`
}

// DriftIgnore leaves objects a helm deploy renders, or fields of them, out of its drift check.
// It is for charts that render something new every time (generated passwords, certificates, checksums of them).
type DriftIgnore struct {
	// Deploy names a helm deploy.
	Deploy string `yaml:"deploy"`
	// Kind matches the object's kind, case-insensitively. Empty matches any.
	Kind string `yaml:"kind,omitempty"`
	// Name matches the object's name, as a glob. Empty matches any.
	Name string `yaml:"name,omitempty"`
	// Namespace matches the object's namespace, the release namespace for an object that sets none. Empty matches any.
	Namespace string `yaml:"namespace,omitempty"`
	// Fields are the field paths to leave out, as drift reports them. Empty leaves out the whole object.
	Fields []string `yaml:"fields,omitempty"`
	Reason string   `yaml:"reason"`
	// Only limits the rule to one binary: "kest" or "kestci". Empty means both.
	Only string `yaml:"only,omitempty"`
}

// Subject describes what the rule matches, for messages.
func (i DriftIgnore) Subject() string {
	kind, name := i.Kind, i.Name
	if kind == "" {
		kind = "*"
	}
	if name == "" {
		name = "*"
	}
	s := i.Deploy + ": " + kind + "/" + name
	if i.Namespace != "" {
		s += " in " + i.Namespace
	}
	return s
}

// RootExclusion skips a root, or every root under a directory.
type RootExclusion struct {
	Path   string `yaml:"path"`
	Reason string `yaml:"reason"`
	// Only limits the exclusion to one binary: "kest" or "kestci". Empty means both.
	Only string `yaml:"only,omitempty"`
}

// DeployExclusion skips a deploy.
type DeployExclusion struct {
	Name   string `yaml:"name"`
	Reason string `yaml:"reason"`
	Only   string `yaml:"only,omitempty"`
}

// Validate requires each exclusion to name its subject and give a reason, so a skipped check is never unexplained.
func (d DriftConfig) Validate() error {
	check := func(key, subject, reason, only string) error {
		switch {
		case subject == "":
			return fmt.Errorf("drift.%s: an entry names nothing to exclude", key)
		case strings.TrimSpace(reason) == "":
			return fmt.Errorf("drift.%s %q: reason is required", key, subject)
		case only != "" && only != "kest" && only != "kestci":
			return fmt.Errorf("drift.%s %q: only must be kest or kestci, not %q", key, subject, only)
		}
		return nil
	}
	for _, e := range d.ExcludeRoots {
		if err := check("exclude_roots", e.Path, e.Reason, e.Only); err != nil {
			return err
		}
	}
	for _, e := range d.ExcludeDeploys {
		if err := check("exclude_deploys", e.Name, e.Reason, e.Only); err != nil {
			return err
		}
	}
	for _, e := range d.Ignore {
		if err := check("ignore", e.Deploy, e.Reason, e.Only); err != nil {
			return err
		}
		if e.Kind == "" && e.Name == "" {
			return fmt.Errorf("drift.ignore %q: set kind or name; to skip the whole deploy use drift.exclude_deploys", e.Deploy)
		}
		if _, err := path.Match(e.Name, ""); err != nil {
			return fmt.Errorf("drift.ignore %q: name %q: %w", e.Subject(), e.Name, err)
		}
		for _, f := range e.Fields {
			if _, err := fieldpath.Parse(f); err != nil {
				return fmt.Errorf("drift.ignore %q: %w", e.Subject(), err)
			}
		}
	}
	return nil
}

// ResolvedTarget holds the resolved access methods for a target.
type ResolvedTarget struct {
	KubeContext string
	AwsProfile  string
	AccountID   string // raw AWS account ID (for CI, swoop bridging)
	Region      string // from target config
	Cluster     string // from target config
}

const (
	appName        = "kest"
	configFileName = ".kestconfig"
	globalFileName = "config.yaml"
)

// globalPathOverride, when non-empty, replaces the XDG-derived global config path.
var globalPathOverride string

// SetGlobalConfigPath overrides the default global config path.
// Pass "" to reset to the default XDG path.
func SetGlobalConfigPath(path string) {
	globalPathOverride = path
}

// GlobalConfigPath returns the expected path for the global config file:
// $XDG_CONFIG_HOME/kest/config.yaml (typically ~/.config/kest/config.yaml),
// unless overridden via SetGlobalConfigPath.
func GlobalConfigPath() string {
	if globalPathOverride != "" {
		return globalPathOverride
	}
	return filepath.Join(xdg.ConfigHome, appName, globalFileName)
}

// Load reads the global XDG config (user access methods) and the project-level
// .kestconfig (infrastructure facts), composing them into a resolved config.
func Load() (*Config, error) {
	globalPath := GlobalConfigPath()
	user, err := loadFile(globalPath)
	if err != nil {
		return nil, fmt.Errorf("loading global config: %w", err)
	}

	projectPath, _ := findProjectConfig()
	project, err := loadFile(projectPath)
	if err != nil {
		return nil, fmt.Errorf("loading project config: %w", err)
	}
	if project.Guards.isSet() {
		return nil, fmt.Errorf("loading project config: %s: guards can only be set in the global config (%s)", projectPath, globalPath)
	}
	if err := project.validateRoots(); err != nil {
		return nil, fmt.Errorf("loading project config: %s: %w", projectPath, err)
	}
	if err := project.validateTargets(); err != nil {
		return nil, fmt.Errorf("loading project config: %s: %w", projectPath, err)
	}
	if err := project.validateRecords(); err != nil {
		return nil, fmt.Errorf("loading project config: %s: %w", projectPath, err)
	}

	out := compose(user, project)
	if err := out.validateDeployTargets(); err != nil {
		return nil, fmt.Errorf("loading project config: %s: %w", projectPath, err)
	}

	// Record which files actually existed.
	if fileExists(globalPath) {
		out.Sources.Global = globalPath
	}
	if projectPath != "" && fileExists(projectPath) {
		out.Sources.Project = projectPath
	}

	return out, nil
}

func findProjectConfig() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}

	for {
		candidate := filepath.Join(dir, configFileName)
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("no %s found", configFileName)
		}
		dir = parent
	}
}

func loadFile(path string) (*Config, error) {
	if path == "" {
		return &Config{}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &Config{}, nil
		}
		return nil, err
	}

	cfg, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	if cfg.Snapshot.Keep < 0 {
		return nil, fmt.Errorf("%s: snapshot.keep can't be negative", path)
	}
	return cfg, nil
}

// Parse reads one config file's contents, uncomposed and unvalidated, e.g. .kestconfig as of another commit.
func Parse(data []byte) (*Config, error) {
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// compose combines user (global) and project configs into a resolved Config.
//
// Project provides: targets, directories, helm, terraform settings.
// User provides: accounts, contexts.
func compose(user, project *Config) *Config {
	out := *user

	// Helm deploy scripts come from project config.
	if len(project.Helm.DeployScripts) > 0 {
		out.Helm.DeployScripts = project.Helm.DeployScripts
	}

	// Terraform: IACDir comes from project; behaviour flags come from user
	// (already in out) but project can override non-zero values.
	if project.Terraform.IACDir != "" {
		out.Terraform.IACDir = project.Terraform.IACDir
	}
	if project.Terraform.Command != "" {
		out.Terraform.Command = project.Terraform.Command
	}
	if project.Terraform.VersionManager != "" {
		out.Terraform.VersionManager = project.Terraform.VersionManager
	}
	if project.Terraform.DefaultVersion != "" {
		out.Terraform.DefaultVersion = project.Terraform.DefaultVersion
	}
	if len(project.Terraform.VersionChecks) > 0 {
		out.Terraform.VersionChecks = project.Terraform.VersionChecks
	}

	// Targets come from project config.
	if len(project.Targets) > 0 {
		out.Targets = project.Targets
	} else if len(user.Targets) > 0 {
		// Inherited from global config, which has no say over records.
		out.Targets = make(map[string]TargetConfig, len(user.Targets))
		for name, t := range user.Targets {
			t.Records, t.RecordNamespace = nil, ""
			out.Targets[name] = t
		}
	}
	out.ProjectTargets = project.Targets

	// Directories come from project config.
	if len(project.Directories) > 0 {
		out.Directories = project.Directories
	}

	// Roots name project targets, so they come from project config only.
	out.Roots = project.Roots
	// What gets deleted is the project's to say, never a machine's.
	out.Removed = project.Removed

	// Deploys come from project config.
	if len(project.Deploys) > 0 {
		out.Deploys = project.Deploys
	} else if len(user.Deploys) > 0 {
		out.Deploys = make(map[string]Deploy, len(user.Deploys))
		for name, d := range user.Deploys {
			d.Records, d.RecordNamespace, d.Inventory = nil, "", nil
			d.Prune, d.PruneProtected, d.PruneLimit = false, nil, nil
			out.Deploys[name] = d
		}
	}

	// Drift exclusions describe the project's roots and deploys, so they come from project config only.
	out.Drift = project.Drift
	out.Coverage = project.Coverage
	out.Snapshot = project.Snapshot
	// Records are a property of the project's deploys: a machine's global config can't turn them off or move them.
	out.Project = project.Project
	out.Records = project.Records
	out.RecordNamespace = project.RecordNamespace
	out.Inventory = project.Inventory

	// AWS, Kubernetes and Guards come from user config (already in out via *user).

	return &out
}

// ResolveTarget resolves a target name to kube_context + aws_profile.
// The target must exist in the Targets map.
// Kube context is resolved from Contexts map by cluster name.
// AWS profile is resolved from the target's explicit aws_account field,
// falling back to extracting account ID from the kube context ARN.
func (c *Config) ResolveTarget(name string) (ResolvedTarget, error) {
	target, ok := c.Targets[name]
	if !ok {
		return ResolvedTarget{}, fmt.Errorf("target %q not configured (check your .kestconfig targets)", name)
	}
	if target.IsHost() {
		return ResolvedTarget{}, HostTargetError(name)
	}

	var resolved ResolvedTarget
	resolved.Cluster = target.Cluster
	resolved.Region = target.Region

	if target.Cluster != "" {
		resolved.KubeContext = c.ResolveClusterContext(target.Cluster)
		if resolved.KubeContext == "" {
			return ResolvedTarget{}, fmt.Errorf(
				"target %q has cluster %q but no kube context configured\n"+
					"  Run 'kest config autoconfigure' or add a contexts entry for %q to %s",
				name, target.Cluster, target.Cluster, GlobalConfigPath())
		}
	}

	// AWS profile: explicit account takes priority over ARN extraction.
	if target.AWSAccount != "" {
		resolved.AccountID = target.AWSAccount
		resolved.AwsProfile = c.ResolveAccountProfile(target.AWSAccount)
	} else if resolved.KubeContext != "" {
		if accountID := ExtractAccountIDFromARN(resolved.KubeContext); accountID != "" {
			resolved.AccountID = accountID
			resolved.AwsProfile = c.ResolveAccountProfile(accountID)
		}
	}

	return resolved, nil
}

// TerraformCommand returns the terraform-compatible CLI to invoke.
// Resolution order: $KEST_TERRAFORM_COMMAND → cfg.Terraform.Command → "terraform".
// Safe to call on a nil receiver.
func (c *Config) TerraformCommand() string {
	if env := os.Getenv("KEST_TERRAFORM_COMMAND"); env != "" {
		return env
	}
	if c != nil && c.Terraform.Command != "" {
		return c.Terraform.Command
	}
	return "terraform"
}

// TerraformVersionManager returns the version-manager CLI kest uses for
// .terraform-version handling. Possible return values:
//   - "off": user explicitly disabled version-manager integration
//   - "tfenv" / "tofuenv" / other: the CLI to invoke
//
// Resolution order: $KEST_TERRAFORM_VERSION_MANAGER → cfg.Terraform.VersionManager
// → auto-detect ("tofuenv" if the resolved terraform command is "tofu",
// else "tfenv"). Auto-detect respects $KEST_TERRAFORM_COMMAND so an env
// override of the command also flips the manager default.
// Safe to call on a nil receiver.
func (c *Config) TerraformVersionManager() string {
	if env := os.Getenv("KEST_TERRAFORM_VERSION_MANAGER"); env != "" {
		return env
	}
	if c != nil && c.Terraform.VersionManager != "" {
		return c.Terraform.VersionManager
	}
	if c.TerraformCommand() == "tofu" {
		return "tofuenv"
	}
	return "tfenv"
}

// ResolveAccountProfile resolves an account ID to an AWS profile name.
func (c *Config) ResolveAccountProfile(accountID string) string {
	if acct, ok := c.AWS.Accounts[accountID]; ok {
		return acct.AwsProfile
	}
	return ""
}

// ResolveClusterContext resolves a cluster name to a kube context string.
func (c *Config) ResolveClusterContext(cluster string) string {
	if ctx, ok := c.Kubernetes.Contexts[cluster]; ok {
		return ctx
	}
	return ""
}

// validateRoots requires every `roots:` entry to name a target defined in the same file.
func (c *Config) validateRoots() error {
	seen := map[string]string{}
	for _, p := range sortedKeys(c.Roots) {
		r := c.Roots[p]
		norm := strings.Trim(filepath.ToSlash(p), "/")
		switch {
		case norm == "":
			return fmt.Errorf("roots: an entry has an empty path")
		case seen[norm] != "":
			return fmt.Errorf("roots: %q and %q name the same path", seen[norm], p)
		case r.Target == "":
			return fmt.Errorf("roots.%s: target is required", p)
		}
		seen[norm] = p
		t, ok := c.Targets[r.Target]
		if !ok {
			return fmt.Errorf("roots.%s: target %q is not defined under targets", p, r.Target)
		}
		if t.IsHost() {
			return fmt.Errorf("roots.%s: target %q is a host: target, and a root binds to a cluster", p, r.Target)
		}
	}
	return nil
}

// validateTargets refuses a key a target's kind doesn't accept.
func (c *Config) validateTargets() error {
	for _, name := range sortedKeys(c.Targets) {
		t := c.Targets[name]
		if t.Cluster != "" && t.Host != "" {
			return fmt.Errorf("targets.%s: set cluster: or host:, not both", name)
		}
		accepts, _ := TargetAccepts(t.Kind())
		if err := accepts.checkKeys("targets."+name, t.Kind(), "target", t); err != nil {
			return err
		}
	}
	return nil
}

// validateRecords checks the record_namespace settings above the deploys; Deploy.Validate checks a deploy's own.
func (c *Config) validateRecords() error {
	if c.RecordNamespace != "" && !IsDNSLabel(c.RecordNamespace) {
		return fmt.Errorf("record_namespace %q is not a namespace name", c.RecordNamespace)
	}
	for _, name := range sortedKeys(c.Targets) {
		if ns := c.Targets[name].RecordNamespace; ns != "" && !IsDNSLabel(ns) {
			return fmt.Errorf("targets.%s: record_namespace %q is not a namespace name", name, ns)
		}
	}
	seen := map[string]bool{}
	for i, r := range c.Removed {
		at := fmt.Sprintf("removed[%d]", i)
		switch d, deployed := c.Deploys[r.Deploy]; {
		case r.Deploy == "" || r.Target == "":
			return fmt.Errorf("%s: needs both a deploy: and a target: key", at)
		case seen[r.Deploy+"\x00"+r.Target]:
			return fmt.Errorf("%s: deploy %q on target %q is listed twice", at, r.Deploy, r.Target)
		case deployed && d.Target == r.Target:
			return fmt.Errorf("%s: %q is still under deploys: on target %q; take it out of one of the two", at, r.Deploy, r.Target)
		case r.PruneLimit != nil && *r.PruneLimit < 1:
			return fmt.Errorf("%s: prune_limit must be at least 1", at)
		}
		for _, kind := range r.PruneProtected {
			if !slices.Contains(ProtectedKinds, kind) {
				return fmt.Errorf("%s: prune_protected: %q is not a protected kind (%s)", at, kind, strings.Join(ProtectedKinds, ", "))
			}
		}
		seen[r.Deploy+"\x00"+r.Target] = true
	}
	for _, name := range sortedKeys(c.Deploys) {
		// The inventory is kept in the record.
		d := c.Deploys[name]
		if d.Inventory != nil && *d.Inventory && !c.RecordsOn(d) {
			return fmt.Errorf("deploy %q: inventory: true needs records on, and records: false applies to it", name)
		}
		if d.Prune && !c.RecordsOn(d) {
			return fmt.Errorf("deploy %q: prune: true needs records on, and records: false applies to it", name)
		}
	}
	return nil
}

// IsDNSLabel reports whether s can name a namespace: at most 63 of [a-z0-9-], starting and ending alphanumeric.
func IsDNSLabel(s string) bool {
	if s == "" || len(s) > 63 || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	return strings.Trim(s, "abcdefghijklmnopqrstuvwxyz0123456789-") == ""
}

// RecordsOn is whether the deploy writes a record: its own records:, else its target's, else the top-level one, else on.
func (c *Config) RecordsOn(d Deploy) bool {
	if d.Records != nil {
		return *d.Records
	}
	if t := c.Targets[d.Target].Records; t != nil {
		return *t
	}
	return boolOr(c.Records, true)
}

// InventoryOn is whether the deploy's record lists the objects it applied: its own inventory:, else the top-level one, else off.
// Only a manifest deploy with records on has anywhere to keep the list.
func (c *Config) InventoryOn(d Deploy) bool {
	if d.Kind() != DeployManifest || !c.RecordsOn(d) {
		return false
	}
	if d.Prune {
		return true
	}
	if d.Inventory != nil {
		return *d.Inventory
	}
	return boolOr(c.Inventory, false)
}

// PruneOn is whether the deploy deletes what it stopped applying: prune: true on a manifest deploy with records on.
func (c *Config) PruneOn(d Deploy) bool {
	return d.Prune && d.Kind() == DeployManifest && c.RecordsOn(d)
}

// MaxPrune is the most objects one deploy of d may prune.
func (d Deploy) MaxPrune() int {
	if d.PruneLimit != nil {
		return *d.PruneLimit
	}
	return DefaultPruneLimit
}

// RootTarget returns the target bound to a root path, from the longest `roots:` key equal to the path or a directory above it.
// Empty when no key matches.
func (c *Config) RootTarget(rootPath string) string {
	if c == nil {
		return ""
	}
	rootPath = strings.Trim(filepath.ToSlash(rootPath), "/")
	best, target := -1, ""
	for k, r := range c.Roots {
		key := strings.Trim(filepath.ToSlash(k), "/")
		if (rootPath == key || strings.HasPrefix(rootPath, key+"/")) && len(key) > best {
			best, target = len(key), r.Target
		}
	}
	return target
}

// ProjectDir is the directory holding the project .kestconfig, or the working directory when there is none.
func (c *Config) ProjectDir() string {
	if c != nil && c.Sources.Project != "" {
		return filepath.Dir(c.Sources.Project)
	}
	wd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return wd
}

// ProjectPath resolves a config-relative path against ProjectDir. Absolute paths are returned unchanged.
func (c *Config) ProjectPath(p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(c.ProjectDir(), p)
}

// HasProjectTargets returns true if the config was loaded with project-level
// target definitions (i.e. a .kestconfig with targets).
func (c *Config) HasProjectTargets() bool {
	return len(c.ProjectTargets) > 0
}

// TargetNames returns a sorted list of target names.
func (c *Config) TargetNames() []string {
	return sortedKeys(c.Targets)
}

// DeployNames returns a sorted list of deploy keys.
func (c *Config) DeployNames() []string {
	return sortedKeys(c.Deploys)
}

// DeploysForTarget returns deploy keys that target the given target name,
// sorted.
func (c *Config) DeploysForTarget(target string) []string {
	var names []string
	for k, d := range c.Deploys {
		if d.Target == target {
			names = append(names, k)
		}
	}
	for i := 1; i < len(names); i++ {
		for j := i; j > 0 && names[j] < names[j-1]; j-- {
			names[j], names[j-1] = names[j-1], names[j]
		}
	}
	return names
}

// EffectiveDeployScriptsForDeploy returns the deploy scripts for a deploy,
// falling back to the top-level HelmConfig scripts when the deploy does not
// override them (nil = inherit, [] = skip).
// A kind whose Accepts lacks helm.deploy_scripts doesn't inherit it.
func (c *Config) EffectiveDeployScriptsForDeploy(d Deploy) []string {
	if d.DeployScripts != nil {
		return *d.DeployScripts
	}
	if !takesDefault(d, "helm.deploy_scripts") {
		return nil
	}
	return c.Helm.DeployScripts
}

// EffectiveSnapshotKeep is the deploy's snapshot_keep, falling back to the top-level snapshot.keep.
func (c *Config) EffectiveSnapshotKeep(d Deploy) int {
	if d.SnapshotKeep != nil {
		return *d.SnapshotKeep
	}
	if !takesDefault(d, "snapshot") {
		return 0
	}
	return c.Snapshot.Keep
}

// SnapshotOnDeploy is whether an apply of d snapshots first: the deploy's snapshot_on_deploy, falling back to the top-level snapshot.on_deploy.
func (c *Config) SnapshotOnDeploy(d Deploy) bool {
	return boolOr(d.SnapshotOnDeploy, takesDefault(d, "snapshot") && c.Snapshot.OnDeploy)
}

// takesDefault reports whether a project-wide default reaches d. An invalid deploy, which Validate refuses, is treated as a cluster deploy.
func takesDefault(d Deploy, key string) bool {
	a, ok := DeployAccepts(d.Kind())
	return !ok || a.TakesDefault(key)
}

// SnapshotSkipStorageClasses is the deploy's target's snapshot.skip_storage_classes.
func (c *Config) SnapshotSkipStorageClasses(d Deploy) []string {
	return c.Targets[d.Target].Snapshot.SkipStorageClasses
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

// ExtractAccountIDFromARN extracts the AWS account ID from an EKS ARN.
// e.g. "arn:aws:eks:us-east-1:111122223333:cluster/eks-dev" → "111122223333"
// Returns empty string if the context is not an ARN.
func ExtractAccountIDFromARN(ctx string) string {
	// ARN format: arn:partition:service:region:account-id:resource
	if len(ctx) < 4 || ctx[:4] != "arn:" {
		return ""
	}
	parts := splitN(ctx, ':', 6)
	if len(parts) < 5 {
		return ""
	}
	accountID := parts[4]
	if len(accountID) == 12 {
		return accountID
	}
	return ""
}

func splitN(s string, sep byte, n int) []string {
	var parts []string
	for i := 0; i < n-1; i++ {
		idx := -1
		for j := 0; j < len(s); j++ {
			if s[j] == sep {
				idx = j
				break
			}
		}
		if idx < 0 {
			break
		}
		parts = append(parts, s[:idx])
		s = s[idx+1:]
	}
	parts = append(parts, s)
	return parts
}

const maxBackups = 3

// rotateBackups shifts existing .bak files up and copies the current file
// to .bak. Files beyond maxBackups are removed.
func rotateBackups(path string) {
	if _, err := os.Stat(path); err != nil {
		return // nothing to back up
	}

	// Remove oldest if it exists.
	oldest := fmt.Sprintf("%s.bak.%d", path, maxBackups)
	_ = os.Remove(oldest)

	// Shift .bak.N → .bak.N+1
	for i := maxBackups - 1; i >= 1; i-- {
		src := fmt.Sprintf("%s.bak.%d", path, i)
		dst := fmt.Sprintf("%s.bak.%d", path, i+1)
		_ = os.Rename(src, dst)
	}

	// .bak → .bak.1
	_ = os.Rename(path+".bak", path+".bak.1")

	// current → .bak
	data, err := os.ReadFile(path)
	if err == nil {
		_ = os.WriteFile(path+".bak", data, 0o644)
	}
}

// WriteGlobal writes the given config to the global config path,
// creating parent directories as needed. The previous file is rotated
// into .bak, .bak.1, .bak.2, etc.
func WriteGlobal(cfg *Config) error {
	path := GlobalConfigPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("creating config directory: %w", err)
	}

	rotateBackups(path)

	data, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshalling config: %w", err)
	}

	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return nil
}

// WriteToPath writes the given config to an arbitrary path with backup rotation.
func WriteToPath(cfg *Config, path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("creating config directory: %w", err)
	}

	rotateBackups(path)

	data, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshalling config: %w", err)
	}

	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return nil
}

// LoadFromPath reads a config from a specific file path.
func LoadFromPath(path string) (*Config, error) {
	return loadFile(path)
}

// LoadGlobal reads only the global config file (no project merge).
func LoadGlobal() (*Config, error) {
	return loadFile(GlobalConfigPath())
}
