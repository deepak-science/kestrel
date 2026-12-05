package deploy

import (
	"fmt"
	"io"
	"slices"
	"text/tabwriter"

	"github.com/deepak-science/kestrel/internal/config"
)

// Row is one deploy as `kest deploy list` shows it. Everything comes from config and git; no cluster is asked.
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
}

// Rows describes the named deploys. Outside a git repo, or before the first commit, nothing is dirty.
func Rows(cfg *config.Config, names []string) []Row {
	// Dirty is --changed against HEAD, so an uncommitted edit to a deploy's .kestconfig entry counts like one to its files.
	dirty, _ := changedSince(cfg, names, "HEAD")
	linked := symlinkedInputs(cfg, names)
	rows := make([]Row, 0, len(names))
	for _, name := range names {
		d := cfg.Deploys[name]
		r := Row{Name: name, Kind: d.Kind(), Target: d.Target, Namespace: d.Namespace, Source: d.Manifests, Version: d.Version, Dirty: slices.Contains(dirty.Names, name)}
		r.DirtyUnknown = !r.Dirty && len(linked[name]) > 0
		r.Record = "?"
		if place, err := PlaceRecord(cfg, name); err == nil {
			r.Record = place.String()
		}
		if d.Chart != "" {
			r.Source = d.Chart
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
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "NAME\tKIND\tTARGET\tNAMESPACE\tSOURCE\tVERSION\tRECORD\tDIRTY")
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
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.Name, dash(r.Kind), r.Target, dash(r.Namespace), r.Source, dash(r.Version), r.Record, dirty)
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
