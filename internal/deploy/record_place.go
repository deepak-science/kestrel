package deploy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/deepak-science/kestrel/internal/config"
)

// RecordPlace is where a deploy's record lives. It is worked out from config and the manifest files, so it needs no cluster.
type RecordPlace struct {
	// Off means records: false applies and nothing is written.
	Off bool
	// Helm means the record is the release's own labels, wherever the release is.
	Helm bool
	// Host means the record is on the nixos deploy's host.
	Host bool
	// Namespace holds a manifest deploy's record. Empty means no rule placed it, and it has no record.
	Namespace string
}

// Unplaced reports a manifest deploy with records on and nowhere to put one.
func (p RecordPlace) Unplaced() bool { return !p.Off && !p.Helm && !p.Host && p.Namespace == "" }

func (p RecordPlace) String() string {
	switch {
	case p.Off:
		return "off"
	case p.Helm:
		return "release"
	case p.Host:
		return "host"
	case p.Namespace == "":
		return "unplaced"
	}
	return p.Namespace
}

// PlaceRecord applies the placement rules, first match winning: the deploy's record_namespace, the one namespace its objects land in, the target's record_namespace, the top-level one.
func PlaceRecord(cfg *config.Config, name string) (RecordPlace, error) {
	d, ok := cfg.Deploys[name]
	if !ok {
		return RecordPlace{}, fmt.Errorf("unknown deploy %q", name)
	}
	place, err := placeRecord(cfg, d, func() ([]manifestObject, error) { return deployObjects(cfg, d) })
	if err != nil {
		return RecordPlace{}, fmt.Errorf("%s: %w", name, err)
	}
	return place, nil
}

// placeRecord is PlaceRecord over any source of the deploy's objects, so a deploy that is gone from the tree can be placed from git.
func placeRecord(cfg *config.Config, d config.Deploy, objects func() ([]manifestObject, error)) (RecordPlace, error) {
	if !cfg.RecordsOn(d) {
		return RecordPlace{Off: true}, nil
	}
	switch d.Kind() {
	case config.DeployHelm:
		return RecordPlace{Helm: true}, nil
	case config.DeployNixos:
		return RecordPlace{Host: true}, nil
	}
	if d.RecordNamespace != "" {
		return RecordPlace{Namespace: d.RecordNamespace}, nil
	}
	found, err := objects()
	if err != nil {
		return RecordPlace{}, err
	}
	namespaces, settled := objectNamespaces(found, d)
	if settled && len(namespaces) == 1 {
		return RecordPlace{Namespace: namespaces[0]}, nil
	}
	if ns := cfg.Targets[d.Target].RecordNamespace; ns != "" {
		return RecordPlace{Namespace: ns}, nil
	}
	return RecordPlace{Namespace: cfg.RecordNamespace}, nil
}

// clusterScoped are the built-in kinds that take no namespace. A kind missing here, a cluster-scoped custom resource say, reads as an object with no namespace and leaves the deploy to the record_namespace rules.
var clusterScoped = map[string]bool{
	"Namespace": true, "Node": true, "PersistentVolume": true,
	"ClusterRole": true, "ClusterRoleBinding": true,
	"CustomResourceDefinition": true, "APIService": true,
	"StorageClass": true, "CSIDriver": true, "CSINode": true, "VolumeAttachment": true, "VolumeSnapshotClass": true,
	"IngressClass": true, "PriorityClass": true, "RuntimeClass": true,
	"MutatingWebhookConfiguration": true, "ValidatingWebhookConfiguration": true,
	"ValidatingAdmissionPolicy": true, "ValidatingAdmissionPolicyBinding": true,
	"CertificateSigningRequest": true, "FlowSchema": true, "PriorityLevelConfiguration": true,
}

// manifestNamespaces lists the namespaces the deploy's objects land in, read from its files.
// settled is false when that can't be told from the files: an object names no namespace and the deploy sets none, so it lands wherever the kube context points, or a file wraps its objects in a List.
// The namespaces are listed either way: an old record is looked for in all of them.
func manifestNamespaces(cfg *config.Config, d config.Deploy) (namespaces []string, settled bool, err error) {
	objects, err := deployObjects(cfg, d)
	if err != nil {
		return nil, false, err
	}
	namespaces, settled = objectNamespaces(objects, d)
	return namespaces, settled, nil
}

func objectNamespaces(objects []manifestObject, d config.Deploy) (namespaces []string, settled bool) {
	seen := map[string]bool{}
	settled = true
	for _, o := range objects {
		if o.inList {
			settled = false
		}
		if clusterScoped[o.kind] {
			continue
		}
		ns := o.namespace
		if ns == "" {
			ns = d.Namespace
		}
		if ns == "" {
			settled = false
			continue
		}
		seen[ns] = true
	}
	for ns := range seen {
		namespaces = append(namespaces, ns)
	}
	sort.Strings(namespaces)
	return namespaces, settled
}

// manifestObject is one object in a deploy's manifest files.
type manifestObject struct {
	file                  string
	kind, name, namespace string
	// inList is set for an object wrapped in a List.
	inList bool
}

type objectHeader struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name      string `yaml:"name"`
		Namespace string `yaml:"namespace"`
	} `yaml:"metadata"`
}

// deployObjects reads every object the deploy's manifest files hold, Lists opened.
func deployObjects(cfg *config.Config, d config.Deploy) ([]manifestObject, error) {
	in, err := deployInputs(cfg, d)
	if err != nil {
		return nil, err
	}
	files, err := in.files()
	if err != nil {
		return nil, err
	}
	var out []manifestObject
	for _, f := range files {
		if !strings.HasPrefix(f.label, "manifests") {
			continue
		}
		data, err := os.ReadFile(f.path)
		if err != nil {
			return nil, err
		}
		objects, err := parseManifestObjects(f.path, data)
		if err != nil {
			return nil, err
		}
		out = append(out, objects...)
	}
	return out, nil
}

// parseManifestObjects reads the objects one manifest file holds.
func parseManifestObjects(file string, data []byte) ([]manifestObject, error) {
	var out []manifestObject
	// A decoder, not a split on `---`: a separator can carry a comment or a document-start tag.
	dec := yaml.NewDecoder(bytes.NewReader(data))
	// A List can hold Lists: each is opened, however deep.
	var add func(d listedDoc, inList bool)
	add = func(d listedDoc, inList bool) {
		if strings.HasSuffix(d.Kind, "List") && len(d.Items) > 0 {
			for _, item := range d.Items {
				// A typed list's items may leave their kind to the list's.
				if item.Kind == "" {
					item.Kind = strings.TrimSuffix(d.Kind, "List")
				}
				add(item, true)
			}
			return
		}
		if d.Kind != "" {
			out = append(out, manifestObject{file: file, kind: d.Kind, name: d.Metadata.Name, namespace: d.Metadata.Namespace, inList: inList})
		}
	}
	for {
		var doc listedDoc
		if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
			return out, nil
		} else if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		add(doc, false)
	}
}

// listedDoc is one object of a manifest file, or a List of them.
type listedDoc struct {
	objectHeader `yaml:",inline"`
	Items        []listedDoc `yaml:"items"`
}
