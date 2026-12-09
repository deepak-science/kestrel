package swoop

import "time"

// Root represents a discovered terraform root directory.
type Root struct {
	// Path is the root's path relative to the discovery base directory.
	Path string

	// AbsPath is the absolute filesystem path.
	AbsPath string

	// Dir is the top-level directory name (e.g. "dev", "prd").
	// For centralized IaC repos this typically maps to an AWS account.
	Dir string

	// AccountID is the AWS account ID discovered from terraform files.
	// Set by EnrichWithAccountIDs after discovery + inspection.
	AccountID string

	// TFVersion is the version from the version-pin file
	// (.opentofu-version or .terraform-version) in the root, if present.
	TFVersion string

	// Initialized is true when a .terraform/ directory exists in the root.
	Initialized bool

	// GitDirty is true when the root contains uncommitted changes.
	// Set by EnrichGitStatus after discovery.
	GitDirty bool

	// TFModified is the most recent modification time of any .tf file in the root.
	// Set by EnrichTFMtimes after discovery.
	TFModified time.Time
}

// StateEntry records when terraform actions were last run against a root, on this machine.
type StateEntry struct {
	LastInit   *time.Time `yaml:"last_init,omitempty"`
	LastPlan   *time.Time `yaml:"last_plan,omitempty"`
	LastApply  *time.Time `yaml:"last_apply,omitempty"`
	PlanResult string     `yaml:"plan_result,omitempty"`
	// PlanResources is the last plan's per-resource summary, kept when the planfile was rendered (swoop plan --summary, drift).
	PlanResources []string `yaml:"plan_resources,omitempty"`
	// ApplyCommit and ApplyFingerprint describe the last apply that succeeded: HEAD, and the hash a saved plan is checked against.
	ApplyCommit      string `yaml:"apply_commit,omitempty"`
	ApplyFingerprint string `yaml:"apply_fingerprint,omitempty"`
	// LastApplyFailed is the last apply that didn't succeed: it failed, or was declined at terraform's prompt.
	// It leaves the fields above alone, so they still describe the last good apply.
	LastApplyFailed *time.Time `yaml:"last_apply_failed,omitempty"`
}

// Readings of SinceApply.
const (
	SinceApplyUnknown = ""
	SinceApplySame    = "no"
	SinceApplyChanged = "changed"
	SinceApplyFailed  = "apply failed"
)

// SinceApply says whether the root's config differs from what this machine last applied.
// It knows nothing of applies made anywhere else, CI included, and is unknown without an apply recorded here.
func (e *StateEntry) SinceApply(root Root) string {
	switch {
	case e == nil:
		return SinceApplyUnknown
	case e.LastApplyFailed != nil && (e.LastApply == nil || e.LastApplyFailed.After(*e.LastApply)):
		return SinceApplyFailed
	case e.LastApply == nil || e.ApplyFingerprint == "":
		return SinceApplyUnknown
	}
	now, err := rootFingerprint(root.AbsPath)
	switch {
	case err != nil:
		return SinceApplyUnknown
	case now != e.ApplyFingerprint:
		return SinceApplyChanged
	}
	return SinceApplySame
}
