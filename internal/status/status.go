// Package status is the table behind `kest status` / `kestci status`: every root and deploy with what is known of it, where that came from and how old it is.
// It only reads what it is given. Unknown is a value of its own and never renders as clean.
package status

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/deploy"
	"github.com/deepak-science/kestrel/internal/drift"
	"github.com/deepak-science/kestrel/internal/swoop"
)

// SchemaVersion is the version of the --json document. It moves when a field is renamed, removed or changes meaning; added fields don't move it.
const SchemaVersion = 1

// Unknown is the value of any cell nothing available can fill.
const Unknown = "unknown"

// Sources of a cell.
const (
	// SourceLocal is this machine's swoop state: applies and plans run from this checkout only.
	SourceLocal = "local"
	// SourceRecord is the deploy record read from the cluster.
	SourceRecord = "record"
	// SourceSweep is an imported drift --json document.
	SourceSweep = "sweep"
	// SourceLive is a drift sweep run by this command.
	SourceLive = "live"
	// SourceGit is the working tree.
	SourceGit = "git"
)

// Cell is one fact with where it came from and when it was true. At is nil when the source has no time, or the value is Unknown.
type Cell struct {
	Value  string     `json:"value"`
	Detail string     `json:"detail,omitempty"`
	At     *time.Time `json:"at,omitempty"`
	Source string     `json:"source,omitempty"`
}

func unknown() Cell { return Cell{Value: Unknown} }

// Row is one root or deploy.
type Row struct {
	Kind   string `json:"kind"` // "root" or "deploy"
	Name   string `json:"name"`
	Target string `json:"target,omitempty"`
	// Dirty is "yes", "no", or Unknown for a deploy whose inputs include a symlink.
	Dirty Cell `json:"dirty"`
	// LastApply is the last apply this source knows of: "ok" or "failed", or for a deploy record also "attempting".
	LastApply Cell `json:"last_apply"`
	// Changed is "yes" or "no": whether the inputs differ from that apply.
	Changed Cell `json:"changed"`
	// Drift is a drift status: clean, drift, error or skipped.
	Drift Cell `json:"drift"`
	// Excluded is the reason a sweep by this binary skips the row's check, from drift exclusions.
	Excluded string `json:"excluded,omitempty"`
}

// Sweep is a drift result to fill the drift column from.
type Sweep struct {
	Doc drift.Document
	// Source is SourceSweep or SourceLive.
	Source string
	// From names the imported file, for the report.
	From string
}

// Input is everything a status table is built from.
type Input struct {
	Cfg   *config.Config
	Roots []swoop.Root
	// State is this machine's swoop state; nil when there is none.
	State *swoop.State
	// Deploys are the deploy rows; with records read, their Status is set.
	Deploys []deploy.Row
	// Records says the deploys' records were read, so a deploy without one is known to have none.
	Records bool
	// Excluded are the checks drift exclusions skip for this binary.
	Excluded []drift.Item
	Sweep    *Sweep
}

// Build makes one row per root, then per deploy.
func Build(in Input) []Row {
	excluded := map[string]string{}
	for _, it := range in.Excluded {
		excluded[it.Kind+"|"+it.Name] = it.Summary
	}
	swept := map[string]drift.Item{}
	if in.Sweep != nil {
		for _, it := range in.Sweep.Doc.Items {
			swept[sweepKey(it.Kind, it.Name, it.Target)] = it
		}
	}
	rows := make([]Row, 0, len(in.Roots)+len(in.Deploys))
	for _, r := range in.Roots {
		row := Row{Kind: "root", Name: r.Path, Dirty: yesNo(r.GitDirty, SourceGit), LastApply: unknown(), Changed: unknown()}
		if in.Cfg != nil {
			row.Target = in.Cfg.RootTarget(r.Path)
		}
		if in.State != nil {
			if e := in.State.Entries[r.Path]; e != nil {
				row.LastApply, row.Changed = rootApply(e, r)
			}
		}
		rows = append(rows, row)
	}
	for _, d := range in.Deploys {
		row := Row{Kind: "deploy", Name: d.Name, Target: d.Target, Dirty: yesNo(d.Dirty, SourceGit), LastApply: unknown(), Changed: unknown()}
		if d.DirtyUnknown {
			row.Dirty = Cell{Value: Unknown, Detail: "an input is a symlink"}
		}
		if d.Status != nil {
			row.LastApply, row.Changed = deployApply(*d.Status)
		}
		rows = append(rows, row)
	}
	for i := range rows {
		key := rows[i].Kind + "|" + rows[i].Name
		rows[i].Excluded = excluded[key]
		rows[i].Drift = unknown()
		if it, ok := swept[sweepKey(rows[i].Kind, rows[i].Name, rows[i].Target)]; ok && in.Sweep != nil {
			at := in.Sweep.Doc.GeneratedAt
			detail := it.Summary
			if it.Error != "" {
				detail = it.Error
			}
			rows[i].Drift = Cell{Value: it.Status, Detail: detail, At: &at, Source: in.Sweep.Source}
		}
	}
	return rows
}

// sweepKey includes the target, so a result for a deploy since moved to another target, or a same-name orphan elsewhere, doesn't fill the row.
func sweepKey(kind, name, target string) string { return kind + "|" + name + "|" + target }

func yesNo(b bool, source string) Cell {
	if b {
		return Cell{Value: "yes", Source: source}
	}
	return Cell{Value: "no", Source: source}
}

// rootApply reads this machine's last apply of a root and whether the root changed since.
func rootApply(e *swoop.StateEntry, r swoop.Root) (last, changed Cell) {
	last, changed = unknown(), unknown()
	switch {
	case e.LastApplyFailed != nil && (e.LastApply == nil || e.LastApplyFailed.After(*e.LastApply)):
		last = Cell{Value: "failed", At: e.LastApplyFailed, Source: SourceLocal}
	case e.LastApply != nil:
		last = Cell{Value: "ok", At: e.LastApply, Source: SourceLocal}
	}
	switch e.SinceApply(r) {
	case swoop.SinceApplySame:
		changed = Cell{Value: "no", Source: SourceLocal}
	case swoop.SinceApplyChanged:
		changed = Cell{Value: "yes", Source: SourceLocal}
	}
	return last, changed
}

// deployApply reads a deploy's record. A missing or unreadable record leaves the last apply unknown and the deploy changed, as deploy --changed=applied treats it.
func deployApply(st deploy.RecordStatus) (last, changed Cell) {
	last, changed = unknown(), unknown()
	if st.Off {
		last.Detail = "records: false"
		return last, changed
	}
	if rec := st.Record; rec != nil {
		last = Cell{Value: rec.Result, Source: SourceRecord}
		if t, err := time.Parse(time.RFC3339, rec.At); err == nil {
			last.At = &t
		}
		if rec.Commit != "" {
			last.Detail = shortCommit(rec.Commit)
		}
	}
	if st.Reason == "" {
		changed = Cell{Value: "no", Source: SourceRecord}
	} else {
		changed = Cell{Value: "yes", Detail: st.Reason, Source: SourceRecord}
	}
	return last, changed
}

func shortCommit(c string) string {
	if len(c) > 12 {
		return c[:12]
	}
	return c
}

// Age renders how long ago t was, e.g. "3h ago".
type Age func(time.Time) string

// PrintTable writes the rows, then a legend for what is unknown and where each column came from.
func PrintTable(w io.Writer, rows []Row, in Input, age Age) {
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "KIND\tNAME\tTARGET\tDIRTY\tLAST APPLY\tCHANGED\tDRIFT")
	unknowns := map[string]bool{}
	for _, r := range rows {
		target := r.Target
		if target == "" {
			target = "-"
		}
		dirty := map[string]string{"yes": "*", "no": "", Unknown: "?"}[r.Dirty.Value]
		last := render(r.LastApply, age)
		changed := render(r.Changed, age)
		drift := render(r.Drift, age)
		if r.Excluded != "" && (r.Drift.Value == Unknown || r.Drift.Value == "skipped") {
			drift = "excluded: " + r.Excluded
		}
		for col, c := range map[string]Cell{"apply-" + r.Kind: r.LastApply, "drift": r.Drift} {
			if c.Value == Unknown {
				unknowns[col] = true
			}
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.Kind, r.Name, target, dirty, last, changed, drift)
	}
	_ = tw.Flush()

	var notes []string
	notes = append(notes, "? = unknown, never clean.")
	if unknowns["apply-root"] {
		notes = append(notes, "Roots: LAST APPLY and CHANGED come from applies run from this checkout on this machine (local); CI's applies aren't known here.")
	}
	if unknowns["apply-deploy"] && !in.Records {
		notes = append(notes, "Deploys: LAST APPLY and CHANGED need each deploy's record from its cluster: --records.")
	}
	switch {
	case in.Sweep == nil:
		notes = append(notes, "DRIFT needs a sweep: --live runs one (read-only), --from reads a drift --json document.")
	case in.Sweep.Source == SourceSweep:
		s := fmt.Sprintf("DRIFT is from %s, generated %s", in.Sweep.From, age(in.Sweep.Doc.GeneratedAt))
		if c := in.Sweep.Doc.Commit; c != "" {
			s += " at commit " + shortCommit(c)
		}
		notes = append(notes, s+"; ? = not in that sweep.")
	}
	_, _ = fmt.Fprintf(w, "\n%s\n", strings.Join(notes, "\n"))
}

// render is a cell as the table shows it: value, detail, age and source, or "?" when unknown.
func render(c Cell, age Age) string {
	if c.Value == Unknown {
		return "?"
	}
	s := c.Value
	if c.At != nil {
		s += " " + age(*c.At)
	}
	if c.Detail != "" && c.Value != "clean" {
		s += " (" + truncate(c.Detail, 40) + ")"
	}
	if c.Source != "" && c.Source != SourceGit {
		s += " · " + c.Source
	}
	return s
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// Document is the --json output.
type Document struct {
	Schema      int       `json:"schema"`
	GeneratedAt time.Time `json:"generated_at"`
	Commit      string    `json:"commit,omitempty"`
	// Sweep describes where the drift column came from; absent when nothing filled it.
	Sweep *SweepInfo `json:"sweep,omitempty"`
	Rows  []Row      `json:"rows"`
}

// SweepInfo is the provenance of the drift column.
type SweepInfo struct {
	Source      string    `json:"source"`
	From        string    `json:"from,omitempty"`
	GeneratedAt time.Time `json:"generated_at"`
	Commit      string    `json:"commit,omitempty"`
}

// PrintJSON writes the rows as a Document.
func PrintJSON(w io.Writer, rows []Row, in Input, now time.Time, commit string) error {
	doc := Document{Schema: SchemaVersion, GeneratedAt: now.UTC().Truncate(time.Second), Commit: commit, Rows: rows}
	if doc.Rows == nil {
		doc.Rows = []Row{}
	}
	if s := in.Sweep; s != nil {
		doc.Sweep = &SweepInfo{Source: s.Source, From: s.From, GeneratedAt: s.Doc.GeneratedAt, Commit: s.Doc.Commit}
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(doc)
}

// ReadSweep reads a drift --json document, refusing a schema it doesn't know and the bare items array printed before 1.5.
func ReadSweep(r io.Reader, from string) (*Sweep, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	var doc drift.Document
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("%s: not a drift --json document: %w", from, err)
	}
	if doc.Schema != drift.SchemaVersion {
		return nil, fmt.Errorf("%s: drift --json schema %d, this kest reads %d", from, doc.Schema, drift.SchemaVersion)
	}
	if doc.GeneratedAt.IsZero() {
		return nil, fmt.Errorf("%s: no generated_at, so its results have no age", from)
	}
	return &Sweep{Doc: doc, Source: SourceSweep, From: from}, nil
}
