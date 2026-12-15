package swoop

import (
	"fmt"
	"io"
	"os"
	"sort"
	"text/tabwriter"
	"time"

	"github.com/deepak-science/kestrel/internal/config"
)

// lastActivity returns the most recent timestamp from any action on a root.
func lastActivity(state *State, rootPath string) time.Time {
	if state == nil {
		return time.Time{}
	}
	e, ok := state.Entries[rootPath]
	if !ok {
		return time.Time{}
	}
	var latest time.Time
	for _, t := range []*time.Time{e.LastInit, e.LastPlan, e.LastApply, e.LastApplyFailed} {
		if t != nil && t.After(latest) {
			latest = *t
		}
	}
	return latest
}

// LastActivity describes the most recent action on a root, e.g. "plan (no changes) 2h ago", or "-".
func LastActivity(state *State, rootPath string) string {
	if state == nil {
		return "-"
	}
	e, ok := state.Entries[rootPath]
	if !ok {
		return "-"
	}

	var latest time.Time
	var action string

	if e.LastApply != nil && e.LastApply.After(latest) {
		latest = *e.LastApply
		action = "apply"
	}
	if e.LastApplyFailed != nil && e.LastApplyFailed.After(latest) {
		latest = *e.LastApplyFailed
		action = "apply (failed)"
	}
	if e.LastPlan != nil && e.LastPlan.After(latest) {
		latest = *e.LastPlan
		action = "plan"
		if e.PlanResult != "" {
			action = fmt.Sprintf("plan (%s)", e.PlanResult)
		}
	}
	if e.LastInit != nil && e.LastInit.After(latest) {
		latest = *e.LastInit
		action = "init"
	}

	if latest.IsZero() {
		return "-"
	}
	return fmt.Sprintf("%s %s", action, RelativeTime(latest))
}

// RelativeTime returns a human-friendly relative time string.
func RelativeTime(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		m := int(d.Minutes())
		if m == 1 {
			return "1m ago"
		}
		return fmt.Sprintf("%dm ago", m)
	case d < 24*time.Hour:
		h := int(d.Hours())
		if h == 1 {
			return "1h ago"
		}
		return fmt.Sprintf("%dh ago", h)
	default:
		days := int(d.Hours() / 24)
		if days == 1 {
			return "1d ago"
		}
		return fmt.Sprintf("%dd ago", days)
	}
}

// SortRoots orders roots for a listing: order is sort_order ("alpha", "recent", or "" / "git" for dirty first).
func SortRoots(roots []Root, state *State, order string) {

	switch order {
	case "alpha":
		sort.Slice(roots, func(i, j int) bool {
			return roots[i].Path < roots[j].Path
		})
	case "recent":
		sort.Slice(roots, func(i, j int) bool {
			return compareRecent(roots[i], roots[j], state)
		})
	default: // "" or "git" — git-first is the default.
		sort.Slice(roots, func(i, j int) bool {
			return compareGitFirst(roots[i], roots[j], state)
		})
	}
}

// compareGitFirst sorts: dirty first (by tf mtime), then by activity, then by tf mtime, then alpha.
func compareGitFirst(a, b Root, state *State) bool {
	// Dirty roots sort before clean roots.
	if a.GitDirty != b.GitDirty {
		return a.GitDirty
	}

	// Among same dirty status: prefer roots with recent terraform activity.
	ta := lastActivity(state, a.Path)
	tb := lastActivity(state, b.Path)
	if !ta.IsZero() && tb.IsZero() {
		return true
	}
	if ta.IsZero() && !tb.IsZero() {
		return false
	}
	if !ta.IsZero() && !tb.IsZero() && !ta.Equal(tb) {
		return ta.After(tb)
	}

	// Then by .tf file modification time.
	if !a.TFModified.IsZero() && !b.TFModified.IsZero() && !a.TFModified.Equal(b.TFModified) {
		return a.TFModified.After(b.TFModified)
	}
	if !a.TFModified.IsZero() && b.TFModified.IsZero() {
		return true
	}
	if a.TFModified.IsZero() && !b.TFModified.IsZero() {
		return false
	}

	return a.Path < b.Path
}

// compareRecent sorts by terraform activity recency, then alphabetical.
func compareRecent(a, b Root, state *State) bool {
	ta := lastActivity(state, a.Path)
	tb := lastActivity(state, b.Path)

	if !ta.IsZero() && tb.IsZero() {
		return true
	}
	if ta.IsZero() && !tb.IsZero() {
		return false
	}
	if !ta.IsZero() && !tb.IsZero() && !ta.Equal(tb) {
		return ta.After(tb)
	}
	return a.Path < b.Path
}

// ProfileLabel renders res.Effective for display, suffixed " (state)" when it came only from the S3 backend, so it isn't mistaken for a provider profile.
func ProfileLabel(res Resolution) string {
	if res.ProviderProfile == "" && res.BackendProfile != "" {
		return res.Effective + " (state)"
	}
	return res.Effective
}

// PrintRootTable writes the `swoop list` table, then a count to stderr. environment is the -e value profiles resolve with.
func PrintRootTable(out io.Writer, cfg *config.Config, roots []Root, state *State, environment string) {
	w := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "ROOT\tDIR\tTARGET\tAWS\tTF VERSION\tINIT\tDIRTY\tLAST ACTIVITY\tSINCE APPLY\tMODIFIED")

	for _, r := range roots {
		init := "-"
		if r.Initialized {
			init = "yes"
		}

		ver := r.TFVersion
		if ver == "" {
			ver = "-"
		}

		dirty := ""
		if r.GitDirty {
			dirty = "*"
		}

		target := cfg.RootTarget(r.Path)
		if target == "" {
			target = "-"
		}

		activity := LastActivity(state, r.Path)

		aws := ProfileLabel(EffectiveProfiles(cfg, r, environment))
		if aws == "" {
			aws = "-"
		}

		modified := "-"
		if !r.TFModified.IsZero() {
			modified = RelativeTime(r.TFModified)
		}

		// From this machine's own applies only; "-" when it has none to go by.
		since := "-"
		if state != nil {
			if s := state.Entries[r.Path].SinceApply(r); s != SinceApplyUnknown {
				since = s
			}
		}

		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.Path, r.Dir, target, aws, ver, init, dirty, activity, since, modified)
	}
	_ = w.Flush()

	fmt.Fprintf(os.Stderr, "\n%d root(s) found\n", len(roots))
}
