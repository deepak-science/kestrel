package deploy

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/nixhost"
	"github.com/deepak-science/kestrel/internal/runner"
)

// RecordStatus is one deploy's record as its cluster holds it, set against the working tree.
type RecordStatus struct {
	Name string
	// Off is records: false. Nothing is read, so nothing is known.
	Off bool
	// Record is what the cluster holds for the deploy, believed or not. Nil when there is none, or it isn't this deploy's.
	Record *Record
	// Reason is why the deploy counts as changed since it was last applied.
	// Empty means a good record matches the tree. No record, an unreadable one and an unreachable cluster are all reasons, never "unchanged".
	Reason string
}

func (s RecordStatus) Changed() bool { return s.Reason != "" }

// recordReadTimeout bounds each read, so an unreachable cluster costs one wait and not one per namespace.
const recordReadTimeout = "15s"

// ReadRecords reads the named deploys' records from their clusters. It doesn't fail: what can't be read is that deploy's Reason.
func ReadRecords(cfg *config.Config, names []string, pol Policy) []RecordStatus {
	clusters := map[string]targetCluster{}
	r := newRecordReader(cfg, func(target string) (targetCluster, error) {
		if c, ok := clusters[target]; ok {
			return c, nil
		}
		res, err := Resolve(cfg, target)
		if err != nil {
			return targetCluster{}, err
		}
		c := targetCluster{kubectl: runnerKubectl(runner.Options{Dir: projectRoot(cfg), Env: deployEnv(res, pol)}), args: clusterArgs(res)}
		clusters[target] = c
		return c, nil
	})
	out := make([]RecordStatus, 0, len(names))
	for _, name := range names {
		out = append(out, r.status(name))
	}
	return out
}

// targetCluster is kubectl pointed at one target.
type targetCluster struct {
	kubectl kubectlFunc
	args    []string
}

type recordReader struct {
	cfg     *config.Config
	project string
	cluster func(target string) (targetCluster, error)
	fp      *Fingerprinter
	fpErr   error
	// lists caches the records of one namespace on one target: one kubectl get serves every deploy recorded there.
	lists map[string]recordList
	// down holds why a target can't be asked anything more.
	down map[string]string
}

type recordList struct {
	byName map[string]recordConfigMap
	reason string
}

func newRecordReader(cfg *config.Config, cluster func(string) (targetCluster, error)) *recordReader {
	r := &recordReader{cfg: cfg, project: cfg.Project, cluster: cluster, lists: map[string]recordList{}, down: map[string]string{}}
	if r.project == "" {
		r.project = readGit(cfg.ProjectDir()).repo
	}
	r.fp, r.fpErr = NewFingerprinter(cfg)
	return r
}

// run asks a target's cluster. The string is a reason the answer is missing, or "".
func (r *recordReader) run(target string, args []string) (string, string) {
	if why := r.down[target]; why != "" {
		return "", why
	}
	c, err := r.cluster(target)
	if err != nil {
		r.down[target] = firstLine(err.Error())
		return "", r.down[target]
	}
	args = append(append(args, "--request-timeout="+recordReadTimeout), c.args...)
	stdout, stderr, err := c.kubectl(args, nil)
	if err == nil {
		return stdout, ""
	}
	// kubectl's own error is the last line; client-go's log lines come before it.
	msg := strings.TrimSpace(stderr)
	msg = msg[strings.LastIndex(msg, "\n")+1:]
	if msg == "" {
		msg = err.Error()
	}
	if strings.Contains(strings.ToLower(msg), "forbidden") {
		return "", "not allowed to read it: " + msg
	}
	// Anything else is taken for the cluster, not the one object: the rest of its deploys aren't asked.
	r.down[target] = fmt.Sprintf("can't read target %s: %s", target, msg)
	return "", r.down[target]
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return line
}

func (r *recordReader) status(name string) RecordStatus {
	st := RecordStatus{Name: name}
	d := r.cfg.Deploys[name]
	place, err := PlaceRecord(r.cfg, name)
	switch {
	case err != nil:
		st.Reason = "can't place its record: " + firstLine(err.Error())
		return st
	case place.Off:
		st.Off, st.Reason = true, "records off"
		return st
	case place.Unplaced():
		st.Reason = "no record (unplaced)"
		return st
	case place.Host:
		return r.host(name, d)
	}
	if place.Helm {
		st.Record, st.Reason = r.helm(name, d)
	} else {
		st.Record, st.Reason = r.manifest(name, d, place.Namespace)
	}
	if st.Reason == "" {
		st.Reason = r.judge(name, *st.Record)
	}
	return st
}

func (r *recordReader) sameProject(project string) bool {
	return project == r.project || project == "" || r.project == ""
}

// manifest reads a manifest deploy's record from its namespace's list.
func (r *recordReader) manifest(name string, d config.Deploy, namespace string) (*Record, string) {
	key := d.Target + "\x00" + namespace
	list, ok := r.lists[key]
	if !ok {
		list = r.list(d.Target, namespace)
		r.lists[key] = list
	}
	if list.reason != "" {
		return nil, list.reason
	}
	cm, ok := list.byName[recordName(name)]
	if !ok {
		return nil, "no record"
	}
	var rec Record
	if err := json.Unmarshal([]byte(cm.Data[recordKey]), &rec); err != nil {
		return nil, "record unreadable"
	}
	switch {
	case rec.Deploy != name:
		return nil, fmt.Sprintf("record belongs to deploy %q", rec.Deploy)
	case !r.sameProject(rec.Project):
		return nil, fmt.Sprintf("record written by project %q", rec.Project)
	}
	return &rec, ""
}

func (r *recordReader) list(target, namespace string) recordList {
	stdout, why := r.run(target, []string{"get", "configmaps", "-l", recordLabel + "=true", "--namespace", namespace, "-o", "json"})
	if why != "" {
		return recordList{reason: why}
	}
	var got struct {
		Items []recordConfigMap `json:"items"`
	}
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		return recordList{reason: "records unreadable: " + err.Error()}
	}
	list := recordList{byName: map[string]recordConfigMap{}}
	for _, cm := range got.Items {
		list.byName[cm.Metadata.Name] = cm
	}
	return list
}

// helm reads a helm deploy's record: the labels of the release's newest revision, believed only when kest made that revision.
func (r *recordReader) helm(name string, d config.Deploy) (*Record, string) {
	release := d.ReleaseName
	if release == "" {
		release = name
	}
	c, err := r.cluster(d.Target)
	if err != nil {
		return nil, firstLine(err.Error())
	}
	if env := helmElsewhere(c.args); env != "" {
		return nil, env + " sends helm to a cluster .kestconfig doesn't name"
	}
	kind, err := helmStore()
	if err != nil {
		return nil, err.Error()
	}
	stdout, why := r.run(d.Target, helmRevisionsArgs(kind, release, d))
	if why != "" {
		return nil, why
	}
	labels := newestRevision(stdout)
	switch {
	case labels == nil:
		return nil, "no record"
	case labels["kest/deploy-id"] == "":
		return nil, "release wasn't deployed by kest"
	case labels["kest/deploy-id"] != shortHash(name, 16):
		return nil, fmt.Sprintf("release belongs to deploy %q", labels["kest/deploy"])
	case labels["kest/project"] != "" && r.project != "" && labels["kest/project"] != shortHash(r.project, 16):
		return nil, "release deployed by another project"
	}

	rec := &Record{
		Schema:      RecordSchema,
		Deploy:      name,
		Target:      d.Target,
		Result:      ResultOK,
		Commit:      labels["kest/commit"],
		Dirty:       labels["kest/dirty"] == "true",
		Fingerprint: labels["kest/fingerprint"],
		By:          labels["kest/by"],
		Version:     labels["kest/version"],
		Flags:       RecordFlags{ExtraArgs: labels["kest/extra-args"] == "true"},
	}
	if at, err := strconv.ParseInt(labels["kest/at"], 10, 64); err == nil {
		rec.At = time.Unix(at, 0).UTC().Format(time.RFC3339)
	}
	switch status := labels["status"]; status {
	case "deployed":
	case "failed":
		rec.Result = ResultFailed
		return rec, ""
	case "uninstalled":
		// helm uninstall --keep-history leaves the revisions behind.
		return rec, "release was uninstalled"
	default:
		// pending-upgrade and its kin: an upgrade that was interrupted, or is running now.
		rec.Result = ResultAttempting
		return rec, ""
	}

	// A `helm upgrade` run outside kest carries the labels forward and not the description, so the labels alone would lie.
	// A rollback restores the labels of the revision it names, and is believed when that revision is.
	revision := labels["version"]
	for hops := 0; ; hops++ {
		description, why := r.releaseDescription(kind, release, revision, d)
		if why != "" {
			return rec, why
		}
		// With no commit and no project the description is the bare marker.
		if strings.HasPrefix(description, helmDescriptionPrefix) || description == strings.TrimSpace(helmDescriptionPrefix) {
			return rec, ""
		}
		to, ok := strings.CutPrefix(description, "Rollback to ")
		if _, err := strconv.Atoi(to); !ok || err != nil || hops == 5 {
			return rec, "release was upgraded outside kest"
		}
		revision = to
	}
}

// releaseDescription reads one revision's description, which only the release itself holds.
func (r *recordReader) releaseDescription(kind, release, revision string, d config.Deploy) (string, string) {
	args := []string{"get", kind, "sh.helm.release.v1." + release + ".v" + revision, "--ignore-not-found", "-o", "jsonpath={.data.release}"}
	if ns := helmNamespace(d); ns != "" {
		args = append(args, "--namespace", ns)
	}
	stdout, why := r.run(d.Target, args)
	if why != "" {
		return "", why
	}
	if strings.TrimSpace(stdout) == "" {
		// A rollback's source can be past helm's history limit.
		return "", fmt.Sprintf("release revision %s is gone, so who made it can't be told", revision)
	}
	description, err := decodeReleaseDescription(stdout)
	if err != nil {
		return "", "release unreadable: " + err.Error()
	}
	return description, ""
}

var gzipMagic = []byte{0x1f, 0x8b, 0x08}

// decodeReleaseDescription opens a stored helm release: base64 of gzipped JSON, and base64 once more when it sits in a Secret.
func decodeReleaseDescription(data string) (string, error) {
	b := []byte(strings.TrimSpace(data))
	for i := 0; i < 2 && !bytes.HasPrefix(b, gzipMagic) && !bytes.HasPrefix(b, []byte("{")); i++ {
		dec, err := base64.StdEncoding.DecodeString(string(b))
		if err != nil {
			return "", err
		}
		b = dec
	}
	if bytes.HasPrefix(b, gzipMagic) {
		zr, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return "", err
		}
		if b, err = io.ReadAll(zr); err != nil {
			return "", err
		}
	}
	var rel struct {
		Info struct {
			Description string `json:"description"`
		} `json:"info"`
	}
	if err := json.Unmarshal(b, &rel); err != nil {
		return "", err
	}
	return rel.Info.Description, nil
}

// host reads a nixos deploy's record from its host, and believes a good one only while the system profile is still the store path it names.
func (r *recordReader) host(name string, d config.Deploy) RecordStatus {
	st := RecordStatus{Name: name}
	t, ok := r.cfg.Targets[d.Target]
	if !ok {
		st.Reason = fmt.Sprintf("target %q not configured", d.Target)
		return st
	}
	ctx := context.Background()
	h := nixhost.New(t.Host)
	h.Run = NixosRunner
	if err := checkActivator(ctx, h); err != nil {
		st.Reason = fmt.Sprintf("can't read host %s: %s", d.Target, firstLine(err.Error()))
		return st
	}
	read, err := h.ReadRecord(ctx)
	switch {
	case err != nil:
		st.Reason = fmt.Sprintf("can't read host %s's record: %s", d.Target, firstLine(err.Error()))
		return st
	case read.Hash == "":
		st.Reason = "no record"
		return st
	}
	rec, mine, err := HostOwner(r.cfg, name, read.Content)
	switch {
	case err != nil:
		st.Reason = "record unreadable"
		return st
	case rec.Deploy != name:
		st.Reason = fmt.Sprintf("record belongs to deploy %q", rec.Deploy)
		return st
	case !mine:
		st.Reason = fmt.Sprintf("record written by project %q", rec.Project)
		return st
	}
	st.Record = &rec
	if st.Reason = r.judge(name, rec); st.Reason != "" {
		return st
	}
	// A nixos-rebuild outside kest moves the profile and leaves the record as it was.
	sys, err := h.System(ctx)
	switch {
	case err != nil:
		st.Reason = fmt.Sprintf("can't read host %s's system: %s", d.Target, firstLine(err.Error()))
	case sys.Profile != rec.StorePath:
		st.Reason = "the host's system profile isn't the one the record names (deployed outside kest?)"
	}
	return st
}

// judge sets a record that is this deploy's against the tree. Only an ok record of exactly these inputs gives "".
func (r *recordReader) judge(name string, rec Record) string {
	switch {
	case rec.Schema > RecordSchema:
		return "record was written by a newer kest"
	case rec.Result == ResultFailed:
		return "last deploy failed"
	case rec.Result == ResultAttempting:
		return "last deploy didn't finish"
	case rec.Result == ResultRolledBack:
		return "last deploy was rolled back"
	case rec.Result == ResultOff:
		return "deployed since with records off"
	case rec.Result != ResultOK:
		return "record unreadable"
	case len(rec.Flags.Only) > 0:
		return "last deployed with --only"
	case rec.Flags.ExtraArgs:
		// Passthrough arguments change what is applied and aren't in the fingerprint.
		return "last deployed with passthrough arguments"
	case rec.Flags.Rollback > 0:
		return fmt.Sprintf("last deploy rolled back to generation %d, not what git builds", rec.Flags.Rollback)
	case r.fpErr != nil:
		return "can't fingerprint: " + firstLine(r.fpErr.Error())
	}
	now, err := r.fp.Of(name)
	switch {
	case err != nil:
		return "can't fingerprint: " + firstLine(err.Error())
	case now == Unpinned || rec.Fingerprint == Unpinned:
		return "chart version isn't pinned"
	case rec.Fingerprint == "":
		return "record has no fingerprint"
	// A helm label holds a fingerprint cut short.
	case rec.Fingerprint != now && rec.Fingerprint != labelFingerprint(now):
		return "inputs changed"
	}
	return ""
}
