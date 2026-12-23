package deploy

import (
	"crypto/sha256"
	"fmt"
	"hash"

	"gopkg.in/yaml.v3"

	"github.com/deepak-science/kestrel/internal/config"
)

// fingerprintScheme prefixes every fingerprint. It changes only when what is hashed does, so a kest upgrade doesn't make every deploy read as changed.
const fingerprintScheme = "v1"

// Unpinned stands in for the fingerprint of a remote chart with no version: what it installs isn't decided by anything in the repo.
const Unpinned = "unpinned"

// Fingerprinter hashes what deploys apply, so "changed since last deploy" needs no git history and works from a dirty tree.
type Fingerprinter struct {
	cfg *config.Config
	// project is the project file alone: entries are hashed from it so a machine's global config doesn't change a fingerprint.
	project *config.Config
}

func NewFingerprinter(cfg *config.Config) (*Fingerprinter, error) {
	switch {
	case cfg.Sources.Project != "":
		project, err := config.LoadFromPath(cfg.Sources.Project)
		if err != nil {
			return nil, err
		}
		return &Fingerprinter{cfg: cfg, project: project}, nil
	case cfg.Sources.Global != "":
		// Global config alone: every script path is this machine's.
		return &Fingerprinter{cfg: cfg, project: &config.Config{}}, nil
	}
	return &Fingerprinter{cfg: cfg, project: cfg}, nil
}

// fingerprintEntry is the config half of a fingerprint. Fields marshal with omitempty, so a setting kest gains later leaves old fingerprints alone until it is used.
type fingerprintEntry struct {
	Deploy config.Deploy `yaml:"deploy"`
	// Scripts are the paths the project names. Scripts inherited from global config count by content only: their paths differ between machines.
	Scripts []string            `yaml:"scripts,omitempty"`
	Target  config.TargetConfig `yaml:"target,omitempty"`
}

// Of returns the deploy's fingerprint, or Unpinned.
// It covers the same inputs --changed=<ref> counts: files by content and by their place in the deploy, never by absolute path, mode or mtime.
func (f *Fingerprinter) Of(name string) (string, error) {
	d, ok := f.cfg.Deploys[name]
	if !ok {
		return "", fmt.Errorf("unknown deploy %q", name)
	}
	if d.Chart != "" && !localChart(d) && d.Version == "" {
		return Unpinned, nil
	}

	// A deploy the project file doesn't define came from global config, and so did any script paths it names.
	entry, scripts := d, []string(nil)
	if e, ok := f.project.Deploys[name]; ok {
		entry, scripts = e, f.project.EffectiveDeployScriptsForDeploy(e)
	}
	conf, err := yaml.Marshal(fingerprintEntry{Deploy: applied(entry), Scripts: scripts, Target: appliedTarget(f.project.Targets[entry.Target])})
	if err != nil {
		return "", err
	}

	in, err := deployInputs(f.cfg, d)
	if err != nil {
		return "", fmt.Errorf("%s: %w", name, err)
	}
	files, err := in.files()
	if err != nil {
		return "", fmt.Errorf("%s: %w", name, err)
	}
	h := sha256.New()
	writeField(h, "config", conf)
	for _, file := range files {
		data, err := file.read()
		if err != nil {
			return "", fmt.Errorf("%s: %w", name, err)
		}
		writeField(h, file.label, data)
	}
	return fmt.Sprintf("%s-%x", fingerprintScheme, h.Sum(nil)), nil
}

// writeField length-prefixes both parts, so no two different sets of fields hash the same bytes.
func writeField(h hash.Hash, label string, data []byte) {
	_, _ = fmt.Fprintf(h, "%d:%s%d:", len(label), label, len(data))
	_, _ = h.Write(data)
}
