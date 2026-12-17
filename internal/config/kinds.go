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
	// Why gives the reason a key, flag or ref is refused, for one whose refusal is surprising.
	Why map[string]string
}

// ArgsFlag stands for the arguments after `--`, passed through to the executor.
const ArgsFlag = "--"

// TuningFlags adjust a deploy that would run anyway. In a multi-deploy run each applies to the deploys whose kind accepts it.
var TuningFlags = []string{"wait", "wait-timeout", "wait-all", "force-conflicts", "snapshot", "snapshot-timeout", "snapshot-keep", ArgsFlag}

// SingleDeployModes change what a deploy does, and need one named deploy.
var SingleDeployModes = []string{"only"}

// ExecutorFlags are TuningFlags and SingleDeployModes: the flags a kind's Accepts is checked against.
func ExecutorFlags() []string {
	return append(slices.Clone(TuningFlags), SingleDeployModes...)
}

// TargetCluster is the kind of every target today: one that resolves a kube context.
const TargetCluster = "cluster"

// Shared by both deploy kinds.
var commonDeployKeys = []string{
	"target", "namespace", "deploy_scripts", "post_deploy_scripts", "records",
	"snapshot_class", "snapshot_skip", "snapshot_keep", "snapshot_on_deploy",
}

var deployKinds = map[string]Accepts{
	DeployHelm: {
		Keys:  append([]string{"chart", "repo", "version", "release_name", "set", "values"}, commonDeployKeys...),
		Flags: slices.Clone(TuningFlags),
		Refs:  []string{"drift.ignore", "drift.exclude_deploys"},
		Why: map[string]string{
			"record_namespace": "a helm deploy's record is its release",
			"inventory":        "a helm release already lists its objects",
			"prune":            "helm deletes what a chart stops rendering",
			"prune_protected":  "helm deletes what a chart stops rendering",
			"prune_limit":      "helm deletes what a chart stops rendering",
			"only":             "a chart renders as a whole",
		},
	},
	DeployManifest: {
		// repo, version, release_name, set and values do nothing on a manifest deploy, and were accepted before this list existed.
		Keys: append([]string{
			"manifests", "server_side", "record_namespace", "inventory", "prune", "prune_protected", "prune_limit",
			"repo", "version", "release_name", "set", "values",
		}, commonDeployKeys...),
		Flags: append(slices.Clone(TuningFlags), SingleDeployModes...),
		Refs:  []string{"drift.exclude_deploys"},
		Why: map[string]string{
			"drift.ignore": "a manifest deploy's objects are in git",
		},
	},
}

var targetKinds = map[string]Accepts{
	TargetCluster: {
		Keys: []string{"cluster", "aws_account", "region", "kubeconfig", "snapshot", "records", "record_namespace"},
	},
}

// DeployAccepts is what a deploy kind takes; ok is false for an unknown kind, such as an invalid deploy's "".
func DeployAccepts(kind string) (Accepts, bool) {
	a, ok := deployKinds[kind]
	return a, ok
}

// Kind reports the target's kind. Every target is a cluster target today.
func (t TargetConfig) Kind() string {
	return TargetCluster
}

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
