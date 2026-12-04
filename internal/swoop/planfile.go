package swoop

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// PlanPath is where `swoop plan --out` writes a root's planfile.
// .terraform/ is conventionally gitignored, which matters: planfiles hold sensitive values in plaintext.
func PlanPath(root Root) string {
	return filepath.Join(root.AbsPath, ".terraform", "kest.tfplan")
}

func planMetaPath(root Root) string { return PlanPath(root) + ".json" }

// planMeta records what a planfile was made from.
// Terraform already rejects a saved plan once state has moved; this catches config edits after the plan, which terraform would silently leave out of the apply.
type planMeta struct {
	Fingerprint string    `json:"fingerprint"`
	GitHead     string    `json:"git_head,omitempty"`
	AWSProfile  string    `json:"aws_profile,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	// KubeEnv is the KUBE_* env terraform ran with, whether kest set it or the caller did.
	KubeEnv map[string]string `json:"kube_env,omitempty"`
}

// fingerprintFiles reports whether a root-dir file is part of the plan's input.
func fingerprintFiles(name string) bool {
	switch {
	case name == ".terraform.lock.hcl":
		return true
	case strings.HasSuffix(name, ".tf"), strings.HasSuffix(name, ".tf.json"),
		strings.HasSuffix(name, ".tfvars"), strings.HasSuffix(name, ".tfvars.json"):
		return true
	}
	return false
}

// rootFingerprint hashes the names and contents of the config files in the root and in every local module it calls.
func rootFingerprint(dir string) (string, error) {
	h := sha256.New()
	if err := hashConfigDir(h, dir, "."); err != nil {
		return "", err
	}
	for _, mod := range LocalModuleDirs(dir) {
		rel, err := filepath.Rel(dir, mod)
		if err != nil {
			return "", err
		}
		err = hashConfigDir(h, mod, rel)
		if errors.Is(err, os.ErrNotExist) {
			// A referenced module that's gone still counts: its appearing or vanishing changes the plan.
			_, _ = fmt.Fprintf(h, "%s\x00missing\x00", filepath.ToSlash(rel))
			continue
		}
		if err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

// hashConfigDir writes dir's config files to h, each named by its path under label.
func hashConfigDir(h io.Writer, dir, label string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var names []string
	for _, e := range entries {
		if e.Type().IsRegular() && fingerprintFiles(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)

	for _, n := range names {
		f, err := os.Open(filepath.Join(dir, n))
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(h, "%s\x00", filepath.ToSlash(filepath.Join(label, n)))
		_, err = io.Copy(h, f)
		_ = f.Close()
		if err != nil {
			return err
		}
		_, _ = h.Write([]byte{0})
	}
	return nil
}

// GitHead is the commit checked out in dir's repo; empty outside one.
func GitHead(dir string) string {
	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func currentPlanMeta(root Root, res Resolution, kubeEnv map[string]string, now time.Time) (planMeta, error) {
	fp, err := rootFingerprint(root.AbsPath)
	if err != nil {
		return planMeta{}, fmt.Errorf("fingerprint %s: %w", root.Path, err)
	}
	return planMeta{
		Fingerprint: fp,
		GitHead:     GitHead(root.AbsPath),
		AWSProfile:  res.Effective,
		CreatedAt:   now,
		KubeEnv:     kubeEnv,
	}, nil
}

// clearPlan removes a saved plan so a failed re-plan can't leave an older one behind.
func clearPlan(root Root) {
	_ = os.Remove(PlanPath(root))
	_ = os.Remove(planMetaPath(root))
}

func writePlanMeta(root Root, res Resolution, kubeEnv map[string]string) error {
	_ = os.Chmod(PlanPath(root), 0o600)
	m, err := currentPlanMeta(root, res, kubeEnv, time.Now())
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(planMetaPath(root), append(data, '\n'), 0o600)
}

// CheckPlan returns the saved plan's metadata, or an error if the planfile is missing or was made from different inputs.
func CheckPlan(root Root, res Resolution, kubeEnv map[string]string) (planMeta, error) {
	replan := fmt.Sprintf("re-run: kest swoop plan %s --out", root.Path)
	if _, err := os.Stat(PlanPath(root)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return planMeta{}, fmt.Errorf("no saved plan for %s — run: kest swoop plan %s --out", root.Path, root.Path)
		}
		return planMeta{}, err
	}
	data, err := os.ReadFile(planMetaPath(root))
	if err != nil {
		return planMeta{}, fmt.Errorf("saved plan for %s has no kest metadata — %s", root.Path, replan)
	}
	var saved planMeta
	if err := json.Unmarshal(data, &saved); err != nil {
		return planMeta{}, fmt.Errorf("read plan metadata: %w — %s", err, replan)
	}
	now, err := currentPlanMeta(root, res, kubeEnv, time.Now())
	if err != nil {
		return planMeta{}, err
	}
	if err := comparePlanMeta(saved, now); err != nil {
		return planMeta{}, fmt.Errorf("saved plan for %s is stale: %w — %s", root.Path, err, replan)
	}
	return saved, nil
}

func comparePlanMeta(saved, now planMeta) error {
	switch {
	case saved.GitHead != now.GitHead:
		return fmt.Errorf("HEAD moved from %s to %s", short(saved.GitHead), short(now.GitHead))
	case saved.Fingerprint != now.Fingerprint:
		return errors.New("root or local module config changed since the plan")
	case saved.AWSProfile != now.AWSProfile:
		return fmt.Errorf("planned with AWS profile %q, now %q", saved.AWSProfile, now.AWSProfile)
	}
	for _, name := range []string{envKubeCtx, envKubeConfigPath, envKubeConfigPaths} {
		if saved.KubeEnv[name] != now.KubeEnv[name] {
			return fmt.Errorf("planned with %s=%q, now %q", name, saved.KubeEnv[name], now.KubeEnv[name])
		}
	}
	return nil
}

func short(sha string) string {
	if sha == "" {
		return "(none)"
	}
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
