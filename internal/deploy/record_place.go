package deploy

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/deepak-science/kestrel/internal/config"
)

// RecordPlace is where a deploy's record lives. It is worked out from config and the manifest files, so it needs no cluster.
type RecordPlace struct {
	// Off means records: false applies and nothing is written.
	Off bool
	// Helm means the record is the release's own labels, wherever the release is.
	Helm bool
	// Namespace holds a manifest deploy's record. Empty means no rule placed it, and it has no record.
	Namespace string
}

// Unplaced reports a manifest deploy with records on and nowhere to put one.
func (p RecordPlace) Unplaced() bool { return !p.Off && !p.Helm && p.Namespace == "" }

func (p RecordPlace) String() string {
	switch {
	case p.Off:
		return "off"
	case p.Helm:
		return "release"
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
	if !cfg.RecordsOn(d) {
		return RecordPlace{Off: true}, nil
	}
	if d.Kind() == config.DeployHelm {
		return RecordPlace{Helm: true}, nil
	}
	if d.RecordNamespace != "" {
		return RecordPlace{Namespace: d.RecordNamespace}, nil
	}
	namespaces, settled, err := manifestNamespaces(cfg, d)
	if err != nil {
		return RecordPlace{}, fmt.Errorf("%s: %w", name, err)
	}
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
func manifestNamespaces(cfg *config.Config, d config.Deploy) (namespaces []string, settled bool, err error) {
	files, err := deployInputs(cfg, d).files()
	if err != nil {
		return nil, false, err
	}
	seen := map[string]bool{}
	settled = true
	for _, f := range files {
		if !strings.HasPrefix(f.label, "manifests") {
			continue
		}
		data, err := os.ReadFile(f.path)
		if err != nil {
			return nil, false, err
		}
		for _, doc := range splitManifest(string(data)) {
			ns := doc.Metadata.Namespace
			switch {
			case strings.HasSuffix(doc.Kind, "List"):
				settled = false
				continue
			case clusterScoped[doc.Kind]:
				continue
			case ns == "":
				ns = d.Namespace
			}
			if ns == "" {
				settled = false
				continue
			}
			seen[ns] = true
		}
	}
	for ns := range seen {
		namespaces = append(namespaces, ns)
	}
	sort.Strings(namespaces)
	return namespaces, settled, nil
}
