package deploy

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/runner"
)

// RecordSchema versions the record's JSON.
const RecordSchema = 1

// Results a record can hold. Only ResultOK says the cluster matches the record.
const (
	ResultOK         = "ok"
	ResultFailed     = "failed"
	ResultAttempting = "attempting"
	ResultOff        = "off"
	// ResultRolledBack is a nixos deploy whose host went back to the system it ran before.
	ResultRolledBack = "rolled back"
)

const (
	recordLabel        = "kest/record"
	recordFieldManager = "kest-record"
	recordKey          = "record"
	recordDocs         = "docs/records.md"
)

// Record is what kest writes next to a deploy: what was applied, from where, by whom.
type Record struct {
	Schema  int    `json:"schema"`
	Project string `json:"project"`
	// Repo and Path lead back to the source from outside the project's checkout.
	Repo        string      `json:"repo,omitempty"`
	Path        string      `json:"path,omitempty"`
	Deploy      string      `json:"deploy"`
	Target      string      `json:"target"`
	Result      string      `json:"result"`
	Commit      string      `json:"commit"`
	Dirty       bool        `json:"dirty"`
	Fingerprint string      `json:"fingerprint"`
	At          string      `json:"at"`
	By          string      `json:"by"`
	Version     string      `json:"version"`
	Flags       RecordFlags `json:"flags"`
	// StorePath, Generation and Activation are a host record's: the system the host is on after the deploy, its profile generation (0 when unknown), and "switch" or "boot".
	StorePath  string `json:"store_path,omitempty"`
	Generation int    `json:"generation,omitempty"`
	Activation string `json:"activation,omitempty"`
	// PreviousOwner is the deploy a --take-over replaced as the host's owner.
	PreviousOwner *RecordOwner `json:"previous_owner,omitempty"`
	// LastOK is the last good record, kept while this one is an attempt or a failure.
	LastOK *Record `json:"last_ok"`
}

// RecordOwner names a deploy that owned a host.
type RecordOwner struct {
	Project string `json:"project"`
	Deploy  string `json:"deploy"`
}

type RecordFlags struct {
	ForceConflicts bool `json:"force_conflicts"`
	// ExtraArgs says passthrough arguments were given. They can hold secrets and aren't stored; a record with them set describes a deploy the fingerprint doesn't cover.
	ExtraArgs bool `json:"extra_args"`
	// Only lists the manifest files a `deploy --only` applied; the rest of the deploy wasn't.
	Only []string `json:"only,omitempty"`
	// Rollback is the system profile generation a `deploy --rollback` switched a host to.
	Rollback int `json:"rollback,omitempty"`
}

func (f RecordFlags) partialReason() string {
	if len(f.Only) > 0 {
		return "--only applied part of it"
	}
	return "passthrough arguments can change what is applied"
}

// partial says the deploy may have applied less than its whole source: it describes a deploy the fingerprint doesn't cover.
func (f RecordFlags) partial() bool {
	return f.ExtraArgs || len(f.Only) > 0
}

// RecordWriter names the binary writing a record.
type RecordWriter struct {
	By      string
	Version string
}

var recordNow = time.Now

// newRecord describes the deploy about to run. Git details are best effort: a project outside a repo still records.
func newRecord(cfg *config.Config, name string, d config.Deploy, pol Policy, extra []string, who RecordWriter, out io.Writer) Record {
	git := readGit(cfg.ProjectDir())
	rec := Record{
		Schema:  RecordSchema,
		Project: cfg.Project,
		Repo:    git.repo,
		Path:    git.path,
		Deploy:  name,
		Target:  d.Target,
		Commit:  git.commit,
		At:      recordNow().UTC().Format(time.RFC3339),
		By:      who.By,
		Version: who.Version,
		// --only sets extra_args too, so readers that predate only still see a partial deploy.
		Flags: RecordFlags{ForceConflicts: pol.ForceConflicts, ExtraArgs: len(extra) > 0 || len(pol.Only) > 0, Only: pol.Only},
	}
	if rec.Project == "" {
		rec.Project = git.repo
	}
	if dirty, err := changedSince(cfg, []string{name}, "HEAD"); err == nil {
		rec.Dirty = slices.Contains(dirty.Names, name)
	}
	f, err := NewFingerprinter(cfg)
	if err == nil {
		rec.Fingerprint, err = f.Of(name)
	}
	if err != nil {
		_, _ = fmt.Fprintf(out, "warning: %s has no fingerprint, so its record will read as unknown: %v\n", name, err)
	}
	return rec
}

type gitInfo struct{ repo, path, commit string }

func readGit(dir string) gitInfo {
	git := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}
	return gitInfo{
		repo:   normalizeRemote(git("remote", "get-url", "origin")),
		path:   strings.Trim(git("rev-parse", "--show-prefix"), "/"),
		commit: git("rev-parse", "HEAD"),
	}
}

// normalizeRemote reduces a git remote to host/owner/repo: no scheme, no credentials, no port. A remote that is a local path gives "".
func normalizeRemote(remote string) string {
	var host, path string
	switch {
	case strings.Contains(remote, "://"):
		u, err := url.Parse(remote)
		if err != nil {
			return ""
		}
		host, path = u.Hostname(), u.Path
	case strings.Contains(remote, ":") && !strings.HasPrefix(remote, "/"):
		host, path, _ = strings.Cut(remote, ":")
		if _, after, ok := strings.Cut(host, "@"); ok {
			host = after
		}
	}
	path = strings.Trim(strings.TrimSuffix(strings.TrimSuffix(path, "/"), ".git"), "/")
	if host == "" || path == "" {
		return ""
	}
	return host + "/" + path
}

// recordName is the record ConfigMap's name. Deploy keys aren't restricted to what an object name allows, so one that isn't a short DNS label is reduced and given a hash of the original.
func recordName(key string) string { return "kest-record-" + nameSafe(key) }

func nameSafe(key string) string {
	if len(key) <= 51 && config.IsDNSLabel(key) {
		return key
	}
	var b strings.Builder
	for _, r := range strings.ToLower(key) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		}
	}
	s := b.String()
	if len(s) > 42 {
		s = s[:42]
	}
	return strings.Trim(s+"-"+shortHash(key, 8), "-")
}

func shortHash(s string, n int) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(s)))[:n]
}

// kubectlFunc runs kubectl quietly and returns what it printed.
type kubectlFunc func(args []string, stdin []byte) (stdout, stderr string, err error)

func runnerKubectl(opts runner.Options) kubectlFunc {
	return func(args []string, stdin []byte) (string, string, error) {
		o := opts
		o.CaptureStdout, o.Silent, o.SilentStderr = true, true, true
		// Never the terminal: a record write must not sit waiting on input.
		o.Stdin = bytes.NewReader(stdin)
		res, err := runner.RunWithOpts("kubectl", args, o)
		if res == nil {
			return "", "", err
		}
		return res.Stdout, res.Stderr, err
	}
}

// Recorder carries one deploy's record from before the deploy changes anything to after it finishes.
// A nil Recorder does nothing, which is what a deploy that isn't a real apply gets.
type Recorder struct {
	out     io.Writer
	kubectl kubectlFunc
	cluster []string
	rec     Record
	// namespace is where the record ConfigMap goes. Empty for helm, for records off, and for an unplaced deploy.
	namespace string
	// resourceVersion is the record's, once it is known to exist, so a deploy that was overtaken loses its final write.
	resourceVersion string
	lastOK          *Record
	helmArgs        []string
	// inventory is that the record lists the objects this deploy applies.
	inventory bool
	// priorObjects is the inventory as the last good deploy left it, carried through every write that isn't a new one.
	priorObjects string
	// retired are records left where the placement used to be that still hold an inventory.
	retired []retiredRecord
	// prune is that the deploy deletes what it stopped applying, going by the inventory.
	prune bool
}

type retiredRecord struct {
	namespace       string
	rec             Record
	resourceVersion string
}

// recordProject is the project name records carry: the configured one, else the origin remote.
func recordProject(cfg *config.Config) string {
	return cmp.Or(cfg.Project, readGit(cfg.ProjectDir()).repo)
}

// Inventory reports whether this deploy's applied objects are wanted for its record.
func (r *Recorder) Inventory() bool {
	return r != nil && r.inventory && r.namespace != "" && !r.rec.Flags.partial()
}

// StartRecord does the record's work that has to come before the deploy changes the cluster: before deploy scripts and the pre-deploy snapshot, not just before the apply.
// An error means the deploy must not run: a record exists that this run can't keep honest, or one that belongs to something else.
func StartRecord(cfg *config.Config, name string, d config.Deploy, res Resolution, pol Policy, extra []string, who RecordWriter) (*Recorder, error) {
	if isDryRun(extra) {
		return nil, nil
	}
	place, err := PlaceRecord(cfg, name)
	if err != nil {
		return nil, err
	}
	if flag := destinationFlag(extra); flag != "" && !place.Off {
		return nil, fmt.Errorf("%s: %s after -- sends this deploy somewhere .kestconfig doesn't say, and its record couldn't follow; set the target or namespace in config, or records: false", name, flag)
	}
	opts := runner.Options{Dir: projectRoot(cfg), Env: deployEnv(res, pol)}
	r := &Recorder{out: pol.out(), kubectl: runnerKubectl(opts), cluster: clusterArgs(res)}
	if d.Kind() == config.DeployHelm {
		if place.Off {
			return nil, nil
		}
		r.rec = newRecord(cfg, name, d, pol, extra, who, r.out)
		return r, r.startHelm(name, d, extra)
	}
	r.rec = newRecord(cfg, name, d, pol, extra, who, r.out)
	r.inventory, r.prune = cfg.InventoryOn(d), cfg.PruneOn(d)
	if r.prune && place.Unplaced() {
		return nil, fmt.Errorf("%s has prune: true and nowhere to keep the inventory it goes by: its record is unplaced (set record_namespace:)", name)
	}
	return r, r.startManifest(cfg, name, d, place)
}

// isDryRun reports whether passthrough arguments make the apply a dry run. The last --dry-run wins, and `none` or `false` is a real apply.
func isDryRun(extra []string) bool {
	dry := false
	for _, a := range extra {
		if a == "--dry-run" {
			dry = true
		} else if v, ok := strings.CutPrefix(a, "--dry-run="); ok {
			dry = v != "none" && v != "false"
		}
	}
	return dry
}

// destinationFlag returns the first passthrough argument that sends the deploy to another cluster or namespace than config says, or "".
// The record and the ownership checks follow config, so they would describe a place the deploy didn't go.
func destinationFlag(extra []string) string {
	for _, a := range extra {
		name, _, _ := strings.Cut(a, "=")
		switch name {
		case "--context", "--kube-context", "--kubeconfig", "--cluster", "--server", "-s", "--kube-apiserver", "--namespace", "-n":
			return name
		}
		// -nweb and -shttps://…, a short flag with its value attached.
		for _, short := range []string{"-n", "-s"} {
			if strings.HasPrefix(a, short) && len(a) > 2 {
				return short
			}
		}
	}
	return ""
}

func hasFlag(extra []string, flag string) bool {
	for _, a := range extra {
		if a == flag || strings.HasPrefix(a, flag+"=") {
			return true
		}
	}
	return false
}

// HelmArgs are the flags that write the record onto the release the upgrade creates.
func (r *Recorder) HelmArgs() []string {
	if r == nil {
		return nil
	}
	return r.helmArgs
}

func (r *Recorder) startHelm(name string, d config.Deploy, extra []string) error {
	release := d.ReleaseName
	if release == "" {
		release = name
	}
	deployID, project := shortHash(name, 16), shortHash(r.rec.Project, 16)

	// helm upgrade --install would take over another deploy's or another project's release and replace its labels without complaint.
	if env := helmElsewhere(r.cluster); env != "" {
		return fmt.Errorf("%s: %s sends helm to a cluster .kestconfig doesn't name, and the record's checks couldn't follow; unset it, or set records: false on this deploy", name, env)
	}
	kind, err := helmStore()
	if err != nil {
		return fmt.Errorf("%s: %w; set records: false on this deploy", name, err)
	}
	stdout, stderr, err := r.kubectl(append(helmRevisionsArgs(kind, release, d), r.cluster...), nil)
	if err != nil {
		return fmt.Errorf("checking whose release %s is: %w\n%s", release, err, strings.TrimSpace(stderr))
	}
	if labels := newestRevision(stdout); labels != nil {
		if id := labels["kest/deploy-id"]; id != "" && id != deployID {
			return fmt.Errorf("release %s belongs to another kest deploy (%s); two deploys can't share a release", release, labels["kest/deploy"])
		}
		if p := labels["kest/project"]; p != "" && r.rec.Project != "" && p != project {
			return fmt.Errorf("release %s was deployed by another project; set a different release_name:, or a matching project: if this is the same project", release)
		}
	}

	if hasFlag(extra, "--labels") || hasFlag(extra, "--description") {
		_, _ = fmt.Fprintf(r.out, "warning: %s isn't recorded: --labels or --description was passed through, and the record uses both\n", name)
		return nil
	}
	labels := []string{
		"kest/commit=" + labelValue(r.rec.Commit),
		"kest/fingerprint=" + labelFingerprint(r.rec.Fingerprint),
		"kest/at=" + strconv.FormatInt(recordNow().Unix(), 10),
		"kest/by=" + labelValue(r.rec.By),
		"kest/version=" + labelValue(r.rec.Version),
		"kest/dirty=" + strconv.FormatBool(r.rec.Dirty),
		"kest/deploy=" + nameSafe(name),
		"kest/deploy-id=" + deployID,
		"kest/extra-args=" + strconv.FormatBool(r.rec.Flags.ExtraArgs),
	}
	// No label for a project with no name yet, so naming it later doesn't read as another project's release.
	if r.rec.Project != "" {
		labels = append(labels, "kest/project="+project)
	}
	r.helmArgs = []string{"--labels", strings.Join(labels, ","), "--description", helmDescription(r.rec)}
	return nil
}

// helmElsewhere names an environment variable that sends helm to a cluster other than the one kubectl is asked about, or "".
// Helm reads these and kubectl doesn't.
func helmElsewhere(cluster []string) string {
	for _, env := range []string{"HELM_KUBEAPISERVER", "HELM_KUBECONTEXT"} {
		if os.Getenv(env) != "" && (env == "HELM_KUBEAPISERVER" || !slices.Contains(cluster, "--context")) {
			return env
		}
	}
	return ""
}

// helmStore is the kind helm keeps releases in, which HELM_DRIVER decides.
func helmStore() (string, error) {
	switch driver := os.Getenv("HELM_DRIVER"); driver {
	case "", "secret", "secrets":
		return "secrets", nil
	case "configmap", "configmaps":
		return "configmaps", nil
	default:
		return "", fmt.Errorf("HELM_DRIVER=%s keeps releases where kest can't check whose they are", driver)
	}
}

// helmNamespace is where helm puts the release: with no --namespace it goes where HELM_NAMESPACE says.
func helmNamespace(d config.Deploy) string { return cmp.Or(d.Namespace, os.Getenv("HELM_NAMESPACE")) }

// helmRevisionsArgs lists the labels of every revision of a release, one JSON map per line.
func helmRevisionsArgs(kind, release string, d config.Deploy) []string {
	args := []string{"get", kind, "-l", "owner=helm,name=" + release, "-o", `jsonpath={range .items[*]}{.metadata.labels}{"\n"}{end}`}
	if ns := helmNamespace(d); ns != "" {
		args = append(args, "--namespace", ns)
	}
	return args
}

// helmDescriptionPrefix marks a revision as kest's. A `helm upgrade` run outside kest carries the labels forward but not this.
const helmDescriptionPrefix = "kest "

func helmDescription(rec Record) string {
	commit := rec.Commit
	if len(commit) > 12 {
		commit = commit[:12]
	}
	parts := []string{strings.TrimSpace(helmDescriptionPrefix), commit, rec.Project}
	source := rec.Repo
	if rec.Path != "" {
		source += "/" + rec.Path
	}
	if source != rec.Project {
		parts = append(parts, source)
	}
	return strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), " ")
}

// newestRevision picks the labels of the highest revision from one JSON label map per line.
func newestRevision(lines string) map[string]string {
	var newest map[string]string
	best := -1
	for _, line := range strings.Split(lines, "\n") {
		var labels map[string]string
		if json.Unmarshal([]byte(line), &labels) != nil {
			continue
		}
		if v, err := strconv.Atoi(labels["version"]); err == nil && v > best {
			best, newest = v, labels
		}
	}
	return newest
}

// labelFingerprint is a fingerprint cut to what a label holds, which is shorter than a full one.
func labelFingerprint(fingerprint string) string {
	if len(fingerprint) > 63 {
		fingerprint = fingerprint[:63]
	}
	return labelValue(fingerprint)
}

// labelValue fits s into what a label value allows: 63 of [A-Za-z0-9_.-], alphanumeric at both ends.
func labelValue(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '.' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}
	out := b.String()
	if len(out) > 63 {
		out = out[:63]
	}
	return strings.Trim(out, "_.-")
}

type recordConfigMap struct {
	Metadata struct {
		Name            string            `json:"name,omitempty"`
		Namespace       string            `json:"namespace,omitempty"`
		ResourceVersion string            `json:"resourceVersion"`
		Labels          map[string]string `json:"labels"`
	} `json:"metadata"`
	Data map[string]string `json:"data"`
}

func (r *Recorder) startManifest(cfg *config.Config, name string, d config.Deploy, place RecordPlace) error {
	home := place.Namespace
	namespaces, _, err := manifestNamespaces(cfg, d)
	if err != nil {
		if !place.Off {
			return fmt.Errorf("%s: %w", name, err)
		}
		// Opted out: manifests kest can't read are kubectl's to judge, not a reason to stop.
		_, _ = fmt.Fprintf(r.out, "warning: couldn't look for an old record of %s: %v\n", name, err)
	}
	// With records off, the place a record would be is still looked at: one left there would be believed again if records came back on.
	if place.Off {
		on := true
		recorded := d
		recorded.Records = &on
		was := *cfg
		was.Deploys = map[string]config.Deploy{name: recorded}
		if would, err := PlaceRecord(&was, name); err == nil && would.Namespace != "" {
			namespaces = append(namespaces, would.Namespace)
		}
	} else if home != "" {
		if err := checkReservedName(cfg, name, d, home); err != nil {
			return err
		}
		namespaces = append(namespaces, home)
	}
	sort.Strings(namespaces)
	if r.inventory && home == "" {
		_, _ = fmt.Fprintf(r.out, "warning: %s has inventory: true and nowhere to keep it: its record is unplaced (set record_namespace:)\n", name)
	}

	// The inventories found: live ones from records still in use when read, stale ones from records already retired.
	var live, stale []string
	for _, ns := range slices.Compact(namespaces) {
		cm, err := r.get(ns)
		if err != nil {
			if place.Off {
				_, _ = fmt.Fprintf(r.out, "warning: couldn't check %s for an old record of %s: %v\n", ns, name, err)
				continue
			}
			return fmt.Errorf("%s: can't read its record in namespace %s, so the deploy stops before changing anything: a record that can't be read can't be kept current (%s, or records: false)\n%w", name, ns, recordDocs, err)
		}
		if cm == nil {
			continue
		}
		prior, mine := r.mine(cm)
		if ns != home {
			// A record left behind when the placement moved, or when records were turned off.
			if !mine {
				continue
			}
			// The retired record keeps its list until the new placement holds one: until then it is the only copy.
			// With nowhere to move it to, it stays there.
			left, rv, inUse := "", cm.Metadata.ResourceVersion, prior.Result != ResultOff
			if r.inventory {
				left = cm.Data[inventoryKey]
			}
			if inUse || left != cm.Data[inventoryKey] {
				prior.Result = ResultOff
				if rv, err = r.write(ns, prior, rv, left); err != nil {
					return fmt.Errorf("%s: its old record in namespace %s can't be retired, so the deploy stops before changing anything\n%w", name, ns, err)
				}
			}
			if left != "" {
				if inUse {
					live = append(live, left)
				} else {
					stale = append(stale, left)
				}
				r.retired = append(r.retired, retiredRecord{namespace: ns, rec: prior, resourceVersion: rv})
			}
			continue
		}
		switch {
		case cm.Metadata.Labels[recordLabel] != "true":
			return fmt.Errorf("%s: ConfigMap %s in namespace %s exists and isn't a kest record; that name is reserved for the record", name, recordName(name), ns)
		case prior.Deploy != name:
			return fmt.Errorf("%s: the record %s in namespace %s belongs to deploy %q; the two names are too alike to record in one namespace", name, recordName(name), ns, prior.Deploy)
		case !mine:
			return fmt.Errorf("%s: the record in namespace %s was written by project %q, not %q; give one a record_namespace: to keep them apart, or both the same project: name", name, ns, prior.Project, r.rec.Project)
		}
		r.lastOK = prior.LastOK
		if prior.Result == ResultOK {
			prior.LastOK = nil
			r.lastOK = &prior
		}
		if r.inventory {
			r.priorObjects = cm.Data[inventoryKey]
			// A record retired once and now home again holds a list from before the move away.
			if prior.Result != ResultOff {
				live = append([]string{r.priorObjects}, live...)
			} else {
				stale = append(stale, r.priorObjects)
			}
		}
		attempt := r.rec
		attempt.Result, attempt.LastOK = ResultAttempting, r.lastOK
		rv, err := r.write(ns, attempt, cm.Metadata.ResourceVersion, r.priorObjects)
		if err != nil {
			return fmt.Errorf("%s: its record in namespace %s can't be marked as in progress, so the deploy stops before changing anything: going on would leave a record that no longer matches the cluster (%s, or records: false)\n%w", name, ns, recordDocs, err)
		}
		r.resourceVersion = rv
	}
	r.namespace = home
	// The list follows the record to its new place.
	// A move that was never finished can leave more than one: together they are everything that may still be on the cluster.
	if r.inventory && home != "" {
		r.priorObjects = mergeInventories(append(live, stale...))
		// With one of them unreadable, the copies left behind are all there is of the rest, so none is cleared.
		if _, err := decodeInventory(r.priorObjects); err != nil {
			r.retired = nil
		}
	}
	return nil
}

// mine parses a record ConfigMap and reports whether it is this deploy's, in this project. A project left empty on either side matches anything.
func (r *Recorder) mine(cm *recordConfigMap) (Record, bool) {
	var prior Record
	if cm.Metadata.Labels[recordLabel] != "true" || json.Unmarshal([]byte(cm.Data[recordKey]), &prior) != nil {
		return prior, false
	}
	sameProject := prior.Project == r.rec.Project || prior.Project == "" || r.rec.Project == ""
	return prior, prior.Deploy == r.rec.Deploy && sameProject
}

// checkReservedName refuses a deploy whose own manifests define the ConfigMap its record would be.
func checkReservedName(cfg *config.Config, name string, d config.Deploy, namespace string) error {
	objects, err := deployObjects(cfg, d)
	if err != nil {
		return err
	}
	for _, o := range objects {
		ns := o.namespace
		if ns == "" {
			ns = d.Namespace
		}
		// With no namespace anywhere it lands where the kube context points, which may be the record's.
		if o.kind == "ConfigMap" && o.name == recordName(name) && (ns == namespace || ns == "") {
			return fmt.Errorf("%s: %s defines ConfigMap %s, the name kest keeps this deploy's record under; rename it", name, o.file, recordName(name))
		}
	}
	return nil
}

func (r *Recorder) get(namespace string) (*recordConfigMap, error) {
	args := []string{"get", "configmap", recordName(r.rec.Deploy), "--namespace", namespace, "--ignore-not-found", "-o", "json"}
	stdout, stderr, err := r.kubectl(append(args, r.cluster...), nil)
	if err != nil {
		return nil, fmt.Errorf("%w\n%s", err, strings.TrimSpace(stderr))
	}
	if strings.TrimSpace(stdout) == "" {
		return nil, nil
	}
	var cm recordConfigMap
	if err := json.Unmarshal([]byte(stdout), &cm); err != nil {
		return nil, fmt.Errorf("parse kubectl get configmap: %w", err)
	}
	return &cm, nil
}

// write applies the record and returns its new resourceVersion. A resourceVersion makes the write fail if the record changed since it was read.
// objects is the inventory to keep with it; a write without one drops the key, since the apply owns the whole ConfigMap.
func (r *Recorder) write(namespace string, rec Record, resourceVersion, objects string) (string, error) {
	body, err := json.Marshal(rec)
	if err != nil {
		return "", err
	}
	data := map[string]string{recordKey: string(body)}
	if objects != "" {
		data[inventoryKey] = objects
	}
	meta := map[string]any{
		"name":      recordName(rec.Deploy),
		"namespace": namespace,
		"labels":    map[string]string{"app.kubernetes.io/managed-by": "kest", recordLabel: "true"},
	}
	if resourceVersion != "" {
		meta["resourceVersion"] = resourceVersion
	}
	manifest, err := json.Marshal(map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   meta,
		"data":       data,
	})
	if err != nil {
		return "", err
	}
	args := []string{"apply", "--server-side", "--field-manager=" + recordFieldManager, "-f", "-", "-o", "json"}
	stdout, stderr, err := r.kubectl(append(args, r.cluster...), manifest)
	if err != nil {
		return "", fmt.Errorf("%w\n%s", err, strings.TrimSpace(stderr))
	}
	var cm recordConfigMap
	if err := json.Unmarshal([]byte(stdout), &cm); err != nil {
		return "", fmt.Errorf("parse kubectl apply: %w", err)
	}
	return cm.Metadata.ResourceVersion, nil
}

// finalObjects is the inventory the finished deploy's record keeps.
// Only a whole, successful apply of everything in the manifests replaces it: after anything less, the earlier list still names objects that may be on the cluster.
func (r *Recorder) finalObjects(ok bool, applied []ObjectRef) string {
	if !r.inventory {
		return r.priorObjects
	}
	// A list that can't be read is kept as it is, for someone to look at: written over, what it named would be lost for good.
	if _, err := decodeInventory(r.priorObjects); err != nil {
		return r.priorObjects
	}
	if !ok {
		// The apply went through and something after it didn't: what it applied is on the cluster and joins the list, which never shrinks here.
		if now, err := encodeInventory(applied); err == nil && len(applied) > 0 && !r.rec.Flags.partial() {
			return mergeInventories([]string{now, r.priorObjects})
		}
		return r.priorObjects
	}
	if r.rec.Flags.partial() {
		// --only, or a passthrough selector or filename, applies part of the deploy.
		_, _ = fmt.Fprintf(r.out, "note: %s: its inventory is left as it was, since %s\n", r.rec.Deploy, r.rec.Flags.partialReason())
		return r.priorObjects
	}
	if len(applied) == 0 {
		_, _ = fmt.Fprintf(r.out, "warning: %s: its inventory is left as it was: what the apply left on the cluster couldn't be read\n", r.rec.Deploy)
		return r.priorObjects
	}
	objects, err := encodeInventory(applied)
	if err != nil {
		_, _ = fmt.Fprintf(r.out, "warning: %s: its inventory is left as it was: %v\n", r.rec.Deploy, err)
		return r.priorObjects
	}
	return objects
}

// Finish writes how the deploy ended. ok is that the whole command succeeded, rollout included, not only the apply.
// applied is what the apply left on the cluster, for a deploy that keeps an inventory; nil when that isn't known.
// A failed write is a warning: the deploy itself is done, and a record still at "attempting", or missing, reads as unknown.
// With prune on it is an error: the next deploy would prune by a list this one didn't bring up to date.
func (r *Recorder) Finish(ok bool, applied []ObjectRef) error {
	if r == nil || r.namespace == "" {
		return nil
	}
	unwritten := func() error {
		if !r.prune {
			return nil
		}
		return fmt.Errorf("%s: its inventory wasn't written, so the next deploy prunes by an old one", r.rec.Deploy)
	}
	rec := r.rec
	rec.At = recordNow().UTC().Format(time.RFC3339)
	rec.Result = ResultOK
	if !ok {
		rec.Result, rec.LastOK = ResultFailed, r.lastOK
	}
	// There was no record when the deploy started. One written since is checked like any other before it is written over.
	if r.resourceVersion == "" {
		cm, err := r.get(r.namespace)
		if err != nil {
			_, _ = fmt.Fprintf(r.out, "warning: %s: its record in namespace %s wasn't written: it couldn't be read back first\n%v\n", rec.Deploy, r.namespace, err)
			return unwritten()
		}
		if cm != nil {
			if _, mine := r.mine(cm); !mine {
				_, _ = fmt.Fprintf(r.out, "warning: %s: its record in namespace %s wasn't written: something else created ConfigMap %s while this deploy ran\n", rec.Deploy, r.namespace, recordName(rec.Deploy))
				return unwritten()
			}
			r.resourceVersion = cm.Metadata.ResourceVersion
			if r.inventory {
				r.priorObjects = cmp.Or(cm.Data[inventoryKey], r.priorObjects)
			}
		}
	}
	objects := r.finalObjects(ok, applied)
	if _, err := r.write(r.namespace, rec, r.resourceVersion, objects); err != nil {
		_, _ = fmt.Fprintf(r.out, "warning: %s: its record in namespace %s wasn't written, so it will read as unknown and be selected by --changed=applied every time (permissions: %s)\n%v\n", rec.Deploy, r.namespace, recordDocs, err)
		return unwritten()
	}
	if objects == "" {
		return nil
	}
	// The list is at the new placement now, so the copies left behind can go.
	for _, old := range r.retired {
		if _, err := r.write(old.namespace, old.rec, old.resourceVersion, ""); err != nil {
			_, _ = fmt.Fprintf(r.out, "warning: %s: the inventory left with its old record in namespace %s wasn't cleared; the next deploy tries again\n%v\n", rec.Deploy, old.namespace, err)
		}
	}
	return nil
}
