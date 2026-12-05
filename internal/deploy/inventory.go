package deploy

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"
)

// inventoryKey is the record ConfigMap key holding the objects the deploy last applied.
const inventoryKey = "objects"

// ObjectRef names one object a deploy applied.
type ObjectRef struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Namespace  string `json:"namespace,omitempty"`
	Name       string `json:"name"`
	// UID is the object as applied: one of the same name made later by something else has another.
	UID string `json:"uid,omitempty"`
}

// id identifies the object by API group and kind, not version: an object served at v1beta1 and v1 is one object.
func (o ObjectRef) id() string {
	group := ""
	if g, _, ok := strings.Cut(o.APIVersion, "/"); ok {
		group = g
	}
	return group + "|" + o.Kind + "|" + o.Namespace + "|" + o.Name
}

func objectRefs(objects []kubeObject) []ObjectRef {
	var out []ObjectRef
	for _, o := range objects {
		out = append(out, ObjectRef{APIVersion: o.APIVersion, Kind: o.Kind, Namespace: o.Metadata.Namespace, Name: o.Metadata.Name, UID: o.Metadata.UID})
	}
	return out
}

// encodeInventory renders the applied set for the record, sorted and without repeats so the same set always writes the same value.
func encodeInventory(objects []ObjectRef) (string, error) {
	sorted := slices.Clone(objects)
	slices.SortFunc(sorted, func(a, b ObjectRef) int { return cmp.Compare(a.id(), b.id()) })
	sorted = slices.CompactFunc(sorted, func(a, b ObjectRef) bool { return a.id() == b.id() })
	body, err := json.Marshal(sorted)
	return string(body), err
}

func decodeInventory(value string) ([]ObjectRef, error) {
	if value == "" {
		return nil, nil
	}
	var objects []ObjectRef
	err := json.Unmarshal([]byte(value), &objects)
	return objects, err
}
