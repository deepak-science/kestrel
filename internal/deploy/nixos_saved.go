package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/deepak-science/kestrel/internal/activator"
	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/nixhost"
)

// SavedDefault is the value --save and --saved take when given no file: the project's .kest/saved/<deploy>.json.
const SavedDefault = ".kest/saved/<deploy>.json"

// SavedDiff is the file diff --save writes and deploy --saved reads: the system a diff built, and what a deploy of it must still match.
type SavedDiff struct {
	Deploy    string `json:"deploy"`
	Target    string `json:"target"`
	StorePath string `json:"store_path"`
	// Commit is the project's HEAD at the diff, for the reader; the fingerprint is what deploy --saved checks.
	Commit      string `json:"commit"`
	Fingerprint string `json:"fingerprint"`
	// MachineID is the host's /etc/machine-id, so a saved diff is never switched to on another host behind the same name.
	MachineID string `json:"machine_id"`
	SavedAt   string `json:"saved_at"`
}

// SavedFile is the file --save or --saved names: file, or for SavedDefault the deploy's own under the project.
func SavedFile(cfg *config.Config, name, file string) string {
	if file == "" || file == SavedDefault {
		return filepath.Join(cfg.ProjectDir(), ".kest", "saved", name+".json")
	}
	return file
}

// NixosDiffSave is NixosDiff, then diff --save: it roots the built system on the host, replacing the root an earlier save made,
// and writes the saved diff to file.
func NixosDiffSave(cfg *config.Config, name string, d config.Deploy, pol Policy, file string) (*ExecResult, error) {
	if err := d.Validate(name); err != nil {
		return nil, err
	}
	t, ok := cfg.Targets[d.Target]
	if !ok {
		return nil, fmt.Errorf("target %q not configured (check your .kestconfig targets)", d.Target)
	}
	ctx := context.Background()
	h := nixhost.New(t.Host)
	h.Run = NixosRunner
	// Before the build, so a host that can't keep the root refuses while nothing has been built or copied.
	v, err := h.ActivatorVersion(ctx, "")
	if err == nil && !slices.Contains(v.Features, activator.FeatureSave) {
		err = errors.New("its kest-activate is from before diff --save; deploy a system built with a newer kest flake input first")
	}
	if err != nil {
		return nil, fmt.Errorf("host %s: %w", d.Target, err)
	}

	res, err := NixosDiff(cfg, name, d, pol)
	if err != nil {
		return nil, err
	}
	if res.Fingerprint == "" {
		return nil, fmt.Errorf("%s: can't fingerprint its inputs, so deploy --saved couldn't check them; nothing was saved", name)
	}
	id, err := h.MachineID(ctx)
	if err != nil {
		return nil, fmt.Errorf("host %s: %w", d.Target, err)
	}
	saved := SavedDiff{
		Deploy:      name,
		Target:      d.Target,
		StorePath:   res.StorePath,
		Commit:      readGit(cfg.ProjectDir()).commit,
		Fingerprint: res.Fingerprint,
		MachineID:   id,
		SavedAt:     recordNow().UTC().Format(time.RFC3339),
	}
	body, err := json.MarshalIndent(saved, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := h.SaveRoot(ctx, res.StorePath); err != nil {
		return nil, fmt.Errorf("host %s: rooting %s: %w", d.Target, res.StorePath, err)
	}
	path := SavedFile(cfg, name, file)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("%s: writing the saved diff: %w", name, err)
	}
	if err := os.WriteFile(path, append(body, '\n'), 0o644); err != nil {
		return nil, fmt.Errorf("%s: writing the saved diff: %w", name, err)
	}
	_, _ = fmt.Fprintf(pol.out(), "%s: saved %s to %s, and rooted it on %s at %s; kest deploy %s %s switches to it\n",
		name, res.StorePath, path, d.Target, nixhost.SavedRoot, name, savedFlag(file))
	return res, nil
}

// savedFlag is the --saved spelling that reads what --save=file wrote.
func savedFlag(file string) string {
	if file == "" || file == SavedDefault {
		return "--saved"
	}
	return "--saved=" + file
}

// LoadSaved reads the saved diff deploy --saved switches to, and refuses one written for another deploy or target.
func LoadSaved(cfg *config.Config, name string, d config.Deploy, file string) (*SavedDiff, error) {
	path := SavedFile(cfg, name, file)
	body, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%s: no saved diff at %s; run kest diff %s --save first", name, path, name)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: reading the saved diff: %w", name, err)
	}
	var s SavedDiff
	if err := json.Unmarshal(body, &s); err != nil {
		return nil, fmt.Errorf("%s: %s is not a saved diff: %w", name, path, err)
	}
	switch {
	case !nixhost.IsStorePath(s.StorePath) || s.Fingerprint == "" || s.MachineID == "":
		return nil, fmt.Errorf("%s: %s is not a saved diff: it lacks a store path, fingerprint or machine-id", name, path)
	case s.Deploy != name:
		return nil, fmt.Errorf("%s: %s is the saved diff of deploy %s", name, path, s.Deploy)
	case s.Target != d.Target:
		return nil, fmt.Errorf("%s: %s was saved for target %s, and the deploy's target is %s; run kest diff %s --save again", name, path, s.Target, d.Target, name)
	}
	return &s, nil
}

// checkSaved refuses a saved diff for another host, or whose system is gone from this one.
func checkSaved(ctx context.Context, h nixhost.Host, s SavedDiff) error {
	id, err := h.MachineID(ctx)
	if err != nil {
		return err
	}
	if id != s.MachineID {
		return fmt.Errorf("the saved diff is for the host with machine-id %s, and this one's is %s; run diff --save again", s.MachineID, id)
	}
	has, err := h.HasPath(ctx, s.StorePath)
	if err != nil {
		return err
	}
	if !has {
		return fmt.Errorf("saved path is gone from the host, run diff --save again (%s)", s.StorePath)
	}
	return nil
}

// savedCommitNote is a note when HEAD moved since the diff --save, or "".
func savedCommitNote(cfg *config.Config, name string, s SavedDiff) string {
	head := readGit(cfg.ProjectDir()).commit
	if s.Commit == "" || head == "" || head == s.Commit {
		return ""
	}
	return fmt.Sprintf("note: %s was saved at commit %s and HEAD is %s; its inputs are checked by fingerprint, not commit\n", name, short(s.Commit), short(head))
}

func short(commit string) string {
	if len(commit) > 12 {
		return commit[:12]
	}
	return strings.TrimSpace(commit)
}
