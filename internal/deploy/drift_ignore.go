package deploy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path"
	"strings"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/fieldpath"
	"github.com/deepak-science/kestrel/internal/runner"
	"gopkg.in/yaml.v3"
)

// ignoreRule is a drift.ignore entry with its fields parsed.
type ignoreRule struct {
	config.DriftIgnore
	fields []fieldpath.Path
	// releaseNS stands in for the namespace of a live object that has none, as docNamespace does for the render.
	releaseNS string
}

func parseIgnores(entries []config.DriftIgnore, releaseNS string) ([]ignoreRule, error) {
	rules := make([]ignoreRule, 0, len(entries))
	for _, e := range entries {
		r := ignoreRule{DriftIgnore: e, releaseNS: releaseNS}
		for _, f := range e.Fields {
			p, err := fieldpath.Parse(f)
			if err != nil {
				return nil, fmt.Errorf("drift.ignore %q: %w", e.Subject(), err)
			}
			r.fields = append(r.fields, p)
		}
		rules = append(rules, r)
	}
	return rules, nil
}

// matches reports whether the rule selects an object; namespace is the object's own, or the release namespace when it sets none.
func (r ignoreRule) matches(kind, name, namespace string) bool {
	if r.Kind != "" && !strings.EqualFold(r.Kind, kind) {
		return false
	}
	if r.Name != "" {
		if ok, _ := path.Match(r.Name, name); !ok {
			return false
		}
	}
	return r.Namespace == "" || r.Namespace == namespace
}

func docNamespace(m manifestDoc, releaseNS string) string {
	if m.Metadata.Namespace != "" {
		return m.Metadata.Namespace
	}
	return releaseNS
}

// ignoreResult is what the rules did to a render.
type ignoreResult struct {
	// docs is the render with whole-object ignores dropped and ignored fields set to their live values.
	docs []manifestDoc
	// applied describes each object a rule matched, for the report.
	applied []string
	// unmatched lists the rules that matched no rendered object.
	unmatched []string
}

// liveGetter reads the live objects a kubectl source names, skipping any that don't exist.
type liveGetter func(src manifestSource) ([]map[string]any, error)

// applyIgnores drops the objects rules ignore whole, and sets the ignored fields of the others to what the cluster has, so neither diff nor dry-run sees a difference there.
// A field the live object doesn't set is removed from the render.
func applyIgnores(docs []manifestDoc, rules []ignoreRule, releaseNS string, live liveGetter) (ignoreResult, error) {
	var res ignoreResult
	if len(rules) == 0 {
		res.docs = docs
		return res, nil
	}
	used := make([]bool, len(rules))
	fields := map[int][]fieldpath.Path{}
	var patch []manifestDoc
	for _, m := range docs {
		ns := docNamespace(m, releaseNS)
		whole := false
		var paths []fieldpath.Path
		var names []string
		for j, r := range rules {
			if !r.matches(m.Kind, m.Metadata.Name, ns) {
				continue
			}
			used[j] = true
			if len(r.fields) == 0 {
				whole = true
				continue
			}
			paths = append(paths, r.fields...)
			names = append(names, r.Fields...)
		}
		ref := m.Kind + "/" + m.Metadata.Name
		switch {
		case whole:
			res.applied = append(res.applied, ref)
			continue
		case len(paths) > 0:
			res.applied = append(res.applied, ref+": "+strings.Join(names, ", "))
			fields[len(res.docs)] = paths
			patch = append(patch, m)
		}
		res.docs = append(res.docs, m)
	}
	for j, r := range rules {
		if !used[j] {
			res.unmatched = append(res.unmatched, r.Subject())
		}
	}
	if len(patch) == 0 {
		return res, nil
	}

	liveObjs := map[string]map[string]any{}
	for _, src := range helmSources(patch, releaseNS) {
		objs, err := live(src)
		if err != nil {
			return res, err
		}
		for _, o := range objs {
			liveObjs[liveObjectKey(o)] = o
		}
	}
	for i, paths := range fields {
		m := res.docs[i]
		lo := lookupLive(liveObjs, m, releaseNS)
		if lo == nil {
			// Not on the cluster: the diff reports the whole object, which no field rule should hide.
			continue
		}
		var rendered map[string]any
		if err := yaml.Unmarshal([]byte(m.raw), &rendered); err != nil {
			return res, fmt.Errorf("drift.ignore: parse rendered %s/%s: %w", m.Kind, m.Metadata.Name, err)
		}
		fieldpath.CopyAll(paths, rendered, lo)
		out, err := yaml.Marshal(rendered)
		if err != nil {
			return res, fmt.Errorf("drift.ignore: render %s/%s: %w", m.Kind, m.Metadata.Name, err)
		}
		res.docs[i].raw = string(out)
	}
	return res, nil
}

func apiGroup(apiVersion string) string {
	if g, _, ok := strings.Cut(apiVersion, "/"); ok {
		return g
	}
	return ""
}

func liveObjectKey(o map[string]any) string {
	md, _ := o["metadata"].(map[string]any)
	apiVersion, _ := o["apiVersion"].(string)
	kind, _ := o["kind"].(string)
	name, _ := md["name"].(string)
	ns, _ := md["namespace"].(string)
	return apiGroup(apiVersion) + "|" + kind + "|" + ns + "|" + name
}

// lookupLive finds a rendered object's live copy: in its namespace, or cluster-scoped.
// With no namespace in the object or the deploy, kubectl used the context's, so any namespace holding the one object of that group, kind and name will do.
func lookupLive(objs map[string]map[string]any, m manifestDoc, releaseNS string) map[string]any {
	prefix := apiGroup(m.APIVersion) + "|" + m.Kind + "|"
	ns := docNamespace(m, releaseNS)
	if o, ok := objs[prefix+ns+"|"+m.Metadata.Name]; ok {
		return o
	}
	if o, ok := objs[prefix+"|"+m.Metadata.Name]; ok || ns != "" {
		return o
	}
	var found map[string]any
	for k, o := range objs {
		if strings.HasPrefix(k, prefix) && strings.HasSuffix(k, "|"+m.Metadata.Name) && strings.Count(k[len(prefix):], "|") == 1 {
			if found != nil {
				return nil
			}
			found = o
		}
	}
	return found
}

// kubectlLive reads a source's live objects with kubectl get.
func kubectlLive(res Resolution, opts runner.Options) liveGetter {
	return func(src manifestSource) ([]map[string]any, error) {
		o := opts
		o.Stdin = bytes.NewReader(src.stdin)
		args := append(getWorkloadsArgs(src.path, res, src.namespace), "--ignore-not-found")
		r, err := runner.RunWithOpts("kubectl", args, o)
		if err != nil {
			return nil, fmt.Errorf("drift.ignore: kubectl get: %s", runner.ErrorExcerpt(r.Stderr, err))
		}
		return parseLiveList([]byte(r.Stdout))
	}
}

func parseLiveList(data []byte) ([]map[string]any, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	var top map[string]any
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, fmt.Errorf("drift.ignore: parse kubectl get: %w", err)
	}
	if top["kind"] != "List" {
		return []map[string]any{top}, nil
	}
	items, _ := top["items"].([]any)
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		if m, ok := it.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out, nil
}

// ignoredField reports whether a rule leaves out a live-edited field of an object.
func ignoredField(rules []ignoreRule, kind, name, namespace string, p fieldPath) bool {
	fp := p.parsed()
	for _, r := range rules {
		ns := namespace
		if ns == "" {
			ns = r.releaseNS
		}
		if !r.matches(kind, name, ns) {
			continue
		}
		for _, f := range r.fields {
			if f.Covers(fp) {
				return true
			}
		}
	}
	return false
}

// parsed converts fieldsV1 keys to a fieldpath.Path; a set value (v:) becomes a key that no rule can spell.
func (p fieldPath) parsed() fieldpath.Path {
	out := make(fieldpath.Path, 0, len(p))
	for _, k := range p {
		prefix, rest, _ := strings.Cut(k, ":")
		switch prefix {
		case "f":
			out = append(out, fieldpath.Segment{Kind: fieldpath.KeySeg, Key: rest})
		case "k":
			var kv map[string]any
			if json.Unmarshal([]byte(rest), &kv) == nil {
				m := map[string]string{}
				for key, v := range kv {
					m[key] = fmt.Sprint(v)
				}
				out = append(out, fieldpath.Segment{Kind: fieldpath.MatchSeg, Match: m})
				continue
			}
			out = append(out, fieldpath.Segment{Kind: fieldpath.KeySeg, Key: k})
		case "i":
			var n int
			if _, err := fmt.Sscanf(rest, "%d", &n); err == nil {
				out = append(out, fieldpath.Segment{Kind: fieldpath.IndexSeg, Index: n})
				continue
			}
			out = append(out, fieldpath.Segment{Kind: fieldpath.KeySeg, Key: k})
		default:
			out = append(out, fieldpath.Segment{Kind: fieldpath.KeySeg, Key: k})
		}
	}
	return out
}

// withoutIgnored drops the objects a rule ignores whole.
func withoutIgnored(docs []manifestDoc, rules []ignoreRule, releaseNS string) []manifestDoc {
	var out []manifestDoc
	for _, m := range docs {
		whole := false
		for _, r := range rules {
			if len(r.fields) == 0 && r.matches(m.Kind, m.Metadata.Name, docNamespace(m, releaseNS)) {
				whole = true
				break
			}
		}
		if !whole {
			out = append(out, m)
		}
	}
	return out
}
