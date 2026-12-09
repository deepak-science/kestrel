package status

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/deepak-science/kestrel/internal/deploy"
	"github.com/deepak-science/kestrel/internal/drift"
	"github.com/deepak-science/kestrel/internal/swoop"
)

var (
	t0  = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	t1  = t0.Add(time.Hour)
	age = func(t time.Time) string { return t.Format("15:04") }
)

func byName(rows []Row) map[string]Row {
	m := map[string]Row{}
	for _, r := range rows {
		m[r.Kind+"|"+r.Name] = r
	}
	return m
}

func TestBuild_UnknownByDefault(t *testing.T) {
	rows := Build(Input{
		Roots:   []swoop.Root{{Path: "dev/vpc"}},
		Deploys: []deploy.Row{{Name: "web", Target: "dev"}},
	})
	if len(rows) != 2 || rows[0].Kind != "root" || rows[1].Kind != "deploy" {
		t.Fatalf("rows = %+v", rows)
	}
	for _, r := range rows {
		for name, c := range map[string]Cell{"last apply": r.LastApply, "changed": r.Changed, "drift": r.Drift} {
			if c.Value != Unknown {
				t.Errorf("%s %s: %s = %+v, want unknown", r.Kind, r.Name, name, c)
			}
		}
	}
}

func TestBuild_RootState(t *testing.T) {
	state := &swoop.State{Entries: map[string]*swoop.StateEntry{
		"ok":     {LastApply: &t0},
		"failed": {LastApply: &t0, LastApplyFailed: &t1},
		"plan":   {LastPlan: &t1, PlanResult: "no changes"},
	}}
	rows := byName(Build(Input{
		Roots: []swoop.Root{{Path: "ok"}, {Path: "failed"}, {Path: "plan"}, {Path: "none", GitDirty: true}},
		State: state,
	}))
	if c := rows["root|ok"].LastApply; c.Value != "ok" || c.Source != SourceLocal || c.At == nil || !c.At.Equal(t0) {
		t.Errorf("ok: %+v", c)
	}
	// No fingerprint recorded, so whether it changed since is unknown, not "no".
	if c := rows["root|ok"].Changed; c.Value != Unknown {
		t.Errorf("ok changed: %+v", c)
	}
	if c := rows["root|failed"].LastApply; c.Value != "failed" || !c.At.Equal(t1) {
		t.Errorf("failed: %+v", c)
	}
	// A plan isn't an apply.
	if c := rows["root|plan"].LastApply; c.Value != Unknown {
		t.Errorf("plan: %+v", c)
	}
	if c := rows["root|none"].Dirty; c.Value != "yes" {
		t.Errorf("dirty: %+v", c)
	}
}

func TestBuild_DeployRecords(t *testing.T) {
	rows := byName(Build(Input{
		Records: true,
		Deploys: []deploy.Row{
			{Name: "same", Status: &deploy.RecordStatus{Name: "same", Record: &deploy.Record{Result: deploy.ResultOK, At: t0.Format(time.RFC3339), Commit: "0123456789abcdef"}}},
			{Name: "changed", Status: &deploy.RecordStatus{Name: "changed", Record: &deploy.Record{Result: deploy.ResultOK, At: t0.Format(time.RFC3339)}, Reason: "inputs changed"}},
			{Name: "none", Status: &deploy.RecordStatus{Name: "none", Reason: "no record"}},
			{Name: "off", Status: &deploy.RecordStatus{Name: "off", Off: true}},
			{Name: "link", DirtyUnknown: true},
		},
	}))
	if c := rows["deploy|same"].LastApply; c.Value != "ok" || c.Source != SourceRecord || !c.At.Equal(t0) || c.Detail != "0123456789ab" {
		t.Errorf("same last: %+v", c)
	}
	if c := rows["deploy|same"].Changed; c.Value != "no" {
		t.Errorf("same changed: %+v", c)
	}
	if c := rows["deploy|changed"].Changed; c.Value != "yes" || c.Detail != "inputs changed" {
		t.Errorf("changed: %+v", c)
	}
	if r := rows["deploy|none"]; r.LastApply.Value != Unknown || r.Changed.Value != "yes" {
		t.Errorf("none: %+v", r)
	}
	if r := rows["deploy|off"]; r.LastApply.Value != Unknown || r.Changed.Value != Unknown {
		t.Errorf("off: %+v", r)
	}
	if c := rows["deploy|link"].Dirty; c.Value != Unknown {
		t.Errorf("symlinked dirty: %+v", c)
	}
}

func TestBuild_SweepAndExclusions(t *testing.T) {
	sweep := &Sweep{Source: SourceSweep, From: "sweep.json", Doc: drift.Document{Schema: 1, GeneratedAt: t1, Items: []drift.Item{
		{Kind: "root", Name: "dev/vpc", Status: drift.Drift, Summary: "1 to change"},
		{Kind: "deploy", Name: "web", Target: "dev", Status: drift.Error, Error: "kubectl diff: boom"},
		// A same-name orphan on another target must not overwrite it.
		{Kind: "deploy", Name: "web", Target: "old", Status: drift.Drift},
		// api moved from dev to prod since this sweep.
		{Kind: "deploy", Name: "api", Target: "dev", Status: drift.Clean},
		// Same name, other kind: must not fill the root.
		{Kind: "deploy", Name: "dev/dns", Status: drift.Clean},
	}}}
	rows := byName(Build(Input{
		Roots:    []swoop.Root{{Path: "dev/vpc"}, {Path: "dev/dns"}, {Path: "prd/rds"}},
		Deploys:  []deploy.Row{{Name: "web", Target: "dev"}, {Name: "api", Target: "prod"}},
		Excluded: []drift.Item{{Kind: "root", Name: "prd/rds", Status: drift.Skipped, Summary: "no prd access"}},
		Sweep:    sweep,
	}))
	if c := rows["root|dev/vpc"].Drift; c.Value != drift.Drift || c.Source != SourceSweep || !c.At.Equal(t1) || c.Detail != "1 to change" {
		t.Errorf("vpc: %+v", c)
	}
	if c := rows["deploy|web"].Drift; c.Value != drift.Error || c.Detail != "kubectl diff: boom" {
		t.Errorf("web: %+v", c)
	}
	if c := rows["deploy|api"].Drift; c.Value != Unknown {
		t.Errorf("api moved to prod, so dev's result doesn't count: %+v", c)
	}
	if c := rows["root|dev/dns"].Drift; c.Value != Unknown {
		t.Errorf("dns: %+v", c)
	}
	if r := rows["root|prd/rds"]; r.Excluded != "no prd access" || r.Drift.Value != Unknown {
		t.Errorf("rds: %+v", r)
	}
}

func TestPrintTable(t *testing.T) {
	in := Input{
		Roots:    []swoop.Root{{Path: "dev/vpc", GitDirty: true}, {Path: "prd/rds"}},
		State:    &swoop.State{Entries: map[string]*swoop.StateEntry{"dev/vpc": {LastApply: &t0}}},
		Deploys:  []deploy.Row{{Name: "web", Target: "dev"}},
		Excluded: []drift.Item{{Kind: "root", Name: "prd/rds", Summary: "no prd access"}},
		Sweep:    &Sweep{Source: SourceSweep, From: "sweep.json", Doc: drift.Document{GeneratedAt: t1, Commit: "abcdef0123456789", Items: []drift.Item{{Kind: "deploy", Name: "web", Target: "dev", Status: drift.Clean}}}},
	}
	var buf bytes.Buffer
	PrintTable(&buf, Build(in), in, age)
	out := buf.String()
	for _, want := range []string{
		"root    dev/vpc  -       *      ok 03:04 · local  ?        ?",
		"excluded: no prd access",
		"deploy  web      dev            ?",
		"clean 04:04 · sweep",
		"? = unknown, never clean.",
		"need each deploy's record from its cluster: --records",
		"DRIFT is from sweep.json, generated 04:04 at commit abcdef012345",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "clean") && !strings.HasPrefix(line, "deploy  web") && !strings.HasPrefix(line, "?") {
			t.Errorf("only the swept deploy may read clean: %q", line)
		}
	}
}

func TestPrintJSON(t *testing.T) {
	in := Input{Deploys: []deploy.Row{{Name: "web"}}, Sweep: &Sweep{Source: SourceLive, Doc: drift.Document{GeneratedAt: t1}}}
	var buf bytes.Buffer
	if err := PrintJSON(&buf, Build(in), in, t1, "abc"); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Schema int `json:"schema"`
		Sweep  struct {
			Source string `json:"source"`
		} `json:"sweep"`
		Rows []map[string]any `json:"rows"`
	}
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Schema != SchemaVersion || doc.Sweep.Source != SourceLive || len(doc.Rows) != 1 {
		t.Fatalf("doc = %s", buf.String())
	}
	if d := doc.Rows[0]["drift"].(map[string]any); d["value"] != Unknown {
		t.Errorf("drift = %v", d)
	}
}

func TestReadSweep(t *testing.T) {
	good := `{"schema":1,"generated_at":"2026-01-02T03:04:05Z","items":[{"kind":"root","name":"a","status":"clean"}]}`
	s, err := ReadSweep(strings.NewReader(good), "f.json")
	if err != nil || len(s.Doc.Items) != 1 || s.Source != SourceSweep || s.From != "f.json" {
		t.Fatalf("ReadSweep = %+v, %v", s, err)
	}
	for name, in := range map[string]string{
		"bare array": `[{"kind":"root","name":"a","status":"clean"}]`,
		"schema":     `{"schema":2,"generated_at":"2026-01-02T03:04:05Z","items":[]}`,
		"no time":    `{"schema":1,"items":[]}`,
		"not json":   `KIND NAME STATUS`,
	} {
		if _, err := ReadSweep(strings.NewReader(in), "f.json"); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
