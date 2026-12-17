package deploy

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/deepak-science/kestrel/internal/config"
)

// Row is one deploy as `kest deploy list` shows it. Everything but Status comes from config and git, with no cluster asked.
type Row struct {
	Name      string
	Kind      string
	Target    string
	Namespace string
	// Source is the manifest path or the chart.
	Source string
	// Version is a helm deploy's pinned chart version.
	Version string
	// Dirty is whether one of the deploy's inputs has uncommitted changes.
	Dirty bool
	// DirtyUnknown is set for a deploy with a symlinked input, where a change behind the link can't be seen.
	DirtyUnknown bool
	// Record is where the deploy's record is expected: a namespace, "release" for helm, "off", "unplaced", or "?" when the manifests can't be read.
	Record string
	// Status is the record read back from the cluster, for --records. Nil keeps the table offline.
	Status *RecordStatus
}

// Rows describes the named deploys. Outside a git repo, or before the first commit, nothing is dirty.
// records, when given, are those deploys' records as read from their clusters.
func Rows(cfg *config.Config, names []string, records []RecordStatus) []Row {
	status := map[string]*RecordStatus{}
	for i := range records {
		status[records[i].Name] = &records[i]
	}
	// Dirty is --changed against HEAD, so an uncommitted edit to a deploy's .kestconfig entry counts like one to its files.
	dirty, _ := changedSince(cfg, names, "HEAD")
	linked := symlinkedInputs(cfg, names)
	rows := make([]Row, 0, len(names))
	for _, name := range names {
		d := cfg.Deploys[name]
		r := Row{Name: name, Kind: d.Kind(), Target: d.Target, Namespace: d.Namespace, Source: d.Manifests, Version: d.Version, Dirty: slices.Contains(dirty.Names, name)}
		r.DirtyUnknown = !r.Dirty && len(linked[name]) > 0
		r.Status = status[name]
		r.Record = "?"
		if place, err := PlaceRecord(cfg, name); err == nil {
			r.Record = place.String()
		}
		switch {
		case d.Chart != "":
			r.Source = d.Chart
		case d.Nixos != "":
			r.Source = d.Nixos
		}
		rows = append(rows, r)
	}
	return rows
}

// PrintRows writes the deploy table.
func PrintRows(w io.Writer, rows []Row) {
	dash := func(s string) string {
		if s == "" {
			return "-"
		}
		return s
	}
	unknown, unplaced := false, false
	records := slices.ContainsFunc(rows, func(r Row) bool { return r.Status != nil })
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	header := "NAME\tKIND\tTARGET\tNAMESPACE\tSOURCE\tVERSION\tRECORD\tDIRTY"
	if records {
		header += "\tLAST DEPLOY\tCOMMIT\tBY\tCHANGED"
	}
	_, _ = fmt.Fprintln(tw, header)
	for _, r := range rows {
		unplaced = unplaced || r.Record == "unplaced"
		dirty := ""
		switch {
		case r.Dirty:
			dirty = "*"
		case r.DirtyUnknown:
			unknown = true
			dirty = "?"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s", r.Name, dash(r.Kind), r.Target, dash(r.Namespace), r.Source, dash(r.Version), r.Record, dirty)
		if records {
			at, commit, by, changed := "", "", "", ""
			if st := r.Status; st != nil {
				if rec := st.Record; rec != nil {
					at, commit, by = rec.At, rec.Commit, strings.TrimSpace(rec.By+" "+rec.Version)
					if len(commit) > 12 {
						commit = commit[:12]
					}
					if rec.Dirty {
						commit += "*"
					}
				}
				if changed = st.Reason; changed == "" {
					changed = "no"
				}
			}
			_, _ = fmt.Fprintf(tw, "\t%s\t%s\t%s\t%s", dash(at), dash(commit), dash(by), dash(changed))
		}
		_, _ = fmt.Fprintln(tw)
	}
	_ = tw.Flush()
	_, _ = fmt.Fprintf(w, "\n%d deploy(s)\n", len(rows))
	if unplaced {
		_, _ = fmt.Fprintln(w, "unplaced = no record: the manifests don't settle on one namespace. Set record_namespace: on the deploy, its target, or the project.")
	}
	if unknown {
		_, _ = fmt.Fprintln(w, "? = an input is a symlink, so changes behind it can't be seen. DON'T USE SYMLINKS for deploy inputs.")
	}
}
