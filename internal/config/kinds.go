package config

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// Accepts declares what one kind of deploy or target takes. Anything it doesn't list is refused, naming the kind.
type Accepts struct {
	// Keys are the yaml keys of the deploy or target entry.
	Keys []string
	// Flags are the executor flags (TuningFlags, SingleDeployModes), without the dashes; ArgsFlag stands for `-- <args>`.
	Flags []string
	// Refs are config entries outside the deploy that may name a deploy of this kind, such as "drift.ignore".
	Refs []string
	// Defaults are project-wide settings that reach a deploy of this kind that sets none of its own, such as "helm.deploy_scripts".
	Defaults []string
	// Why gives the reason a key, flag or ref is refused, for one whose refusal is surprising.
	Why map[string]string
}

// ArgsFlag stands for the arguments after `--`, passed through to the executor.
const ArgsFlag = "--"

// NoWaitFlag stands for --wait=false: a kind can take --wait and still refuse turning it off.
const NoWaitFlag = "wait=false"

// TuningFlags adjust a deploy that would run anyway. In a multi-deploy run each applies to the deploys whose kind accepts it.
var TuningFlags = []string{"wait", NoWaitFlag, "wait-timeout", "wait-all", "force-conflicts", "snapshot", "snapshot-timeout", "snapshot-keep", ArgsFlag}

// SingleDeployModes change what a deploy does, and need one named deploy.
var SingleDeployModes = []string{"only", "take-over", "rollback", "boot", "save", "saved"}

// ExecutorFlags are TuningFlags and SingleDeployModes: the flags a kind's Accepts is checked against.
func ExecutorFlags() []string {
	return append(slices.Clone(TuningFlags), SingleDeployModes...)
}

// Target kinds: a cluster target resolves a kube context, a host target names a NixOS host to reach over SSH.
const (
	TargetCluster = "cluster"
	TargetHost    = "host"
)

// Shared by the cluster deploy kinds.
var commonDeployKeys = []string{
	"target", "namespace", "deploy_scripts", "post_deploy_scripts", "records",
	"snapshot_class", "snapshot_skip", "snapshot_keep", "snapshot_on_deploy",
}

// The helm deploy keys besides chart: a manifest deploy refuses them.
var helmChartKeys = []string{"repo", "version", "release_name", "set", "values"}

// Why a cluster deploy refuses the host-only single-deploy modes.
const (
	rollbackWhy = "helm has helm rollback, and a manifest deploy is rolled back by a revert in git"
	bootWhy     = "it installs a host's system for its next boot"
	saveWhy     = "it keeps the system a host's diff built, for deploy --saved; a cluster deploy's diff builds nothing to keep"
	savedWhy    = "it switches a host to the system a diff --save kept"
)

// takeOverWhy is why a cluster deploy refuses --take-over.
const takeOverWhy = "it replaces the owner a host's record names, and a cluster deploy's record is its own"

// Tuning flags only the kubectl apply path reads: a helm deploy refuses them.
var kubectlOnlyFlags = []string{"wait-timeout", "wait-all", "force-conflicts"}

// Project-wide defaults for the cluster deploy kinds: helm.deploy_scripts holds cluster work such as kubectl migrations.
var clusterDefaults = []string{"helm.deploy_scripts", "snapshot"}

// hostDeployWhy is why a nixos deploy refuses what a cluster deploy takes.
var hostDeployWhy = func() map[string]string {
	why := map[string]string{
		"wait-timeout":    "the checks and their timeout are the host's (kest.checks in its config)",
		NoWaitFlag:        "the checks and any rollback are the host's (kest.checks in its config)",
		"only":            "a system can't be partly switched",
		"repo":            "pinning NixOS inputs is flake.lock's job",
		"version":         "pinning NixOS inputs is flake.lock's job",
		ArgsFlag:          "kest runs several commands for it, so there is no single one to pass them to; Nix settings belong in your Nix config",
		"removed":         "removing a host's config deletes nothing on the host; take an appliance out of service with a terraform change to its root",
		"drift.ignore":    "a host's system is one store path, with no objects or fields to leave out",
		"namespace":       "a host has no namespaces",
		"server_side":     "a host has no API server",
		"force-conflicts": "a host has no API server",
	}
	for _, key := range []string{"snapshot", "snapshot-timeout", "snapshot-keep", "snapshot_class", "snapshot_skip", "snapshot_keep", "snapshot_on_deploy"} {
		why[key] = "a host backs up or snapshots with a unit on kest-pre-switch.target"
	}
	return why
}()

var deployKinds = map[string]Accepts{
	DeployHelm: {
		Keys:     append([]string{"chart"}, append(slices.Clone(helmChartKeys), commonDeployKeys...)...),
		Flags:    slices.DeleteFunc(slices.Clone(TuningFlags), func(f string) bool { return slices.Contains(kubectlOnlyFlags, f) }),
		Refs:     []string{"drift.ignore", "removed"},
		Defaults: clusterDefaults,
		Why: map[string]string{
			"wait-timeout":     "helm waits on the release itself (--atomic --timeout 5m0s); pass -- --timeout <duration> to change it",
			"wait-all":         "helm waits on every resource in the release (--atomic)",
			"force-conflicts":  "it is for kubectl's server-side apply (server_side: true on a manifest deploy)",
			"record_namespace": "a helm deploy's record is its release",
			"inventory":        "a helm release already lists its objects",
			"prune":            "helm deletes what a chart stops rendering",
			"prune_protected":  "helm deletes what a chart stops rendering",
			"prune_limit":      "helm deletes what a chart stops rendering",
			"only":             "a chart renders as a whole",
			"take-over":        takeOverWhy,
			"rollback":         rollbackWhy,
			"boot":             bootWhy,
			"save":             saveWhy,
			"saved":            savedWhy,
		},
	},
	DeployManifest: {
		Keys: append([]string{
			"manifests", "server_side", "record_namespace", "inventory", "prune", "prune_protected", "prune_limit",
		}, commonDeployKeys...),
		Flags:    append(slices.Clone(TuningFlags), "only"),
		Refs:     []string{"removed"},
		Defaults: clusterDefaults,
		Why: func() map[string]string {
			why := map[string]string{"drift.ignore": "a manifest deploy's objects are in git", "take-over": takeOverWhy, "rollback": rollbackWhy, "boot": bootWhy, "save": saveWhy, "saved": savedWhy}
			for _, key := range helmChartKeys {
				why[key] = "it is a helm chart key, and kubectl applies the manifests as they are"
			}
			return why
		}(),
	},
	// Its own deploy_scripts only: helm.deploy_scripts and snapshot: are cluster defaults.
	DeployNixos: {
		Keys:  []string{"nixos", "target", "records", "deploy_scripts", "post_deploy_scripts"},
		Flags: []string{"wait", "take-over", "rollback", "boot", "save", "saved"},
		Why:   hostDeployWhy,
	},
}

var targetKinds = map[string]Accepts{
	TargetCluster: {
		Keys: []string{"cluster", "aws_account", "region", "kubeconfig", "snapshot", "records", "record_namespace"},
	},
	TargetHost: {
		Keys: []string{"host", "aws_account", "region", "records"},
		Why: map[string]string{
			"kubeconfig":       "a host is reached over SSH",
			"snapshot":         "a host backs up or snapshots with a unit on kest-pre-switch.target",
			"record_namespace": "a host keeps its record in /var/lib/kest",
		},
	},
}

// TakesTarget reports whether a deploy of this kind deploys to a target of the given kind.
func TakesTarget(deployKind, targetKind string) bool {
	return (deployKind == DeployNixos) == (targetKind == TargetHost)
}

// DeployAccepts is what a deploy kind takes; ok is false for an unknown kind, such as an invalid deploy's "".
func DeployAccepts(kind string) (Accepts, bool) {
	a, ok := deployKinds[kind]
	return a, ok
}

// Kind reports the target's kind: TargetHost when it sets host:, else TargetCluster.
func (t TargetConfig) Kind() string {
	if t.Host != "" {
		return TargetHost
	}
	return TargetCluster
}

// IsHost reports a target that names a NixOS host instead of a cluster.
func (t TargetConfig) IsHost() bool { return t.Kind() == TargetHost }

// TakesDefault reports whether a project-wide default such as "helm.deploy_scripts" reaches a deploy of this kind.
func (a Accepts) TakesDefault(key string) bool { return slices.Contains(a.Defaults, key) }

// TargetAccepts is what a target kind takes.
func TargetAccepts(kind string) (Accepts, bool) {
	a, ok := targetKinds[kind]
	return a, ok
}

// TakesFlag reports whether the kind accepts the executor flag.
func (a Accepts) TakesFlag(flag string) bool { return slices.Contains(a.Flags, flag) }

// TakesRef reports whether a config entry such as "drift.ignore" may name a deploy of this kind.
func (a Accepts) TakesRef(ref string) bool { return slices.Contains(a.Refs, ref) }

// FlagRefusal is the message for an executor flag the named deploy's kind doesn't accept.
func (a Accepts) FlagRefusal(name, flag, kind string) error {
	spelled := func(f string) string {
		if f == ArgsFlag {
			return "-- <args>"
		}
		return "--" + f
	}
	msg := fmt.Sprintf("%s: %s does not apply to a %s deploy", name, spelled(flag), kind)
	if why := a.Why[flag]; why != "" {
		msg += "; " + why
	}
	var accepted []string
	for _, f := range a.Flags {
		accepted = append(accepted, spelled(f))
	}
	if len(accepted) > 0 {
		msg += " (accepted: " + strings.Join(accepted, ", ") + ")"
	}
	return errors.New(msg)
}

// RefRefusal is the message for a config entry such as "drift.ignore" naming a deploy whose kind it doesn't apply to.
func (a Accepts) RefRefusal(ref, name, kind string) error {
	msg := fmt.Sprintf("%s %q: does not apply to a %s deploy", ref, name, kind)
	if why := a.Why[ref]; why != "" {
		msg += "; " + why
	}
	return errors.New(msg)
}

// checkKeys refuses a key set on entry that the kind doesn't accept. what names the entry and noun its sort, for the message.
func (a Accepts) checkKeys(what, kind, noun string, entry any) error {
	for _, key := range setKeys(entry) {
		if slices.Contains(a.Keys, key) {
			continue
		}
		msg := fmt.Sprintf("%s: %s does not apply to a %s %s", what, key, kind, noun)
		if why := a.Why[key]; why != "" {
			msg += "; " + why
		}
		return errors.New(msg)
	}
	return nil
}

// setKeys lists the yaml keys of a struct whose values are set, in field order.
// A *bool set to false counts as unset: turning off what a kind doesn't have asks for nothing.
func setKeys(entry any) []string {
	v := reflect.ValueOf(entry)
	var keys []string
	for i := range v.NumField() {
		f := v.Field(i)
		name, _, _ := strings.Cut(v.Type().Field(i).Tag.Get("yaml"), ",")
		if name == "" || name == "-" || f.IsZero() {
			continue
		}
		if f.Kind() == reflect.Pointer && f.Elem().Kind() == reflect.Bool && !f.Elem().Bool() {
			continue
		}
		keys = append(keys, name)
	}
	return keys
}

// validateDeployTargets checks what needs the deploys and the targets together: a deploy's kind and its target's kind agree,
// a host target has one nixos deploy at most, and a removed: entry names no host or nixos deploy.
// A deploy whose target isn't configured is left to the command that resolves it.
func (c *Config) validateDeployTargets() error {
	nixosOn := map[string]string{}
	for _, name := range sortedKeys(c.Deploys) {
		d := c.Deploys[name]
		t, ok := c.Targets[d.Target]
		kind := d.Kind()
		if !ok || kind == "" {
			continue
		}
		if !TakesTarget(kind, t.Kind()) {
			want := "a host: target"
			if kind != DeployNixos {
				want = "a cluster target"
			}
			return fmt.Errorf("deploy %q: a %s deploy needs %s, and %s is a %s target", name, kind, want, d.Target, t.Kind())
		}
		if kind == DeployNixos {
			if other, taken := nixosOn[d.Target]; taken {
				return fmt.Errorf("deploy %q: host target %s already has nixos deploy %q; a host has one system, so one nixos deploy", name, d.Target, other)
			}
			nixosOn[d.Target] = name
		}
	}
	nixos, _ := DeployAccepts(DeployNixos)
	for i, r := range c.Removed {
		if d, ok := c.Deploys[r.Deploy]; ok {
			if a, known := DeployAccepts(d.Kind()); known && !a.TakesRef("removed") {
				return fmt.Errorf("removed[%d]: %w", i, a.RefRefusal("removed", r.Deploy, d.Kind()))
			}
		}
		if c.Targets[r.Target].IsHost() {
			return fmt.Errorf("removed[%d]: target %s is a host: target; %s", i, r.Target, nixos.Why["removed"])
		}
	}
	return nil
}

// HostTargetErr refuses a host: target to a command that needs a cluster.
type HostTargetErr struct{ Target string }

func (e *HostTargetErr) Error() string {
	return fmt.Sprintf("target %s is a host: target, and this needs a cluster", e.Target)
}

// HostTargetError is a HostTargetErr for the named target.
func HostTargetError(target string) error { return &HostTargetErr{Target: target} }

// IsHostTarget reports whether err refuses a host: target.
func IsHostTarget(err error) bool {
	var h *HostTargetErr
	return errors.As(err, &h)
}
