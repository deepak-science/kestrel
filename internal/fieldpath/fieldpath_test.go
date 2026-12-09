package fieldpath

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"testing"
)

func TestParse(t *testing.T) {
	for in, want := range map[string]Path{
		"data.password": {{Kind: KeySeg, Key: "data"}, {Kind: KeySeg, Key: "password"}},
		`metadata.annotations["checksum/config"]`: {
			{Kind: KeySeg, Key: "metadata"}, {Kind: KeySeg, Key: "annotations"}, {Kind: KeySeg, Key: "checksum/config"},
		},
		`metadata.labels["app.kubernetes.io/name"]`: {
			{Kind: KeySeg, Key: "metadata"}, {Kind: KeySeg, Key: "labels"}, {Kind: KeySeg, Key: "app.kubernetes.io/name"},
		},
		"spec.containers[name=web].image": {
			{Kind: KeySeg, Key: "spec"}, {Kind: KeySeg, Key: "containers"}, {Kind: MatchSeg, Match: map[string]string{"name": "web"}}, {Kind: KeySeg, Key: "image"},
		},
		"spec.ports[0]":             {{Kind: KeySeg, Key: "spec"}, {Kind: KeySeg, Key: "ports"}, {Kind: IndexSeg, Index: 0}},
		"webhooks[name=a,port=1].x": {{Kind: KeySeg, Key: "webhooks"}, {Kind: MatchSeg, Match: map[string]string{"name": "a", "port": "1"}}, {Kind: KeySeg, Key: "x"}},
	} {
		got, err := Parse(in)
		if err != nil {
			t.Errorf("Parse(%q): %v", in, err)
			continue
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("Parse(%q) = %+v, want %+v", in, got, want)
		}
	}
}

func TestParseErrors(t *testing.T) {
	for _, in := range []string{"", "a..b", "a.", ".a", "a.[0]", "a[", `a["b`, "a[x]", "a[-1]", `a[""]`, "a]b", "a[0]b"} {
		if _, err := Parse(in); err == nil {
			t.Errorf("Parse(%q): want an error", in)
		}
	}
}

func TestCovers(t *testing.T) {
	parent, _ := Parse("spec.template")
	child, _ := Parse("spec.template.metadata.annotations")
	other, _ := Parse("spec.replicas")
	if !parent.Covers(child) || !parent.Covers(parent) || child.Covers(parent) || parent.Covers(other) {
		t.Error("Covers is wrong")
	}
}

func obj(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestCopyFrom(t *testing.T) {
	live := obj(t, `{"data":{"password":"live"},"spec":{"containers":[{"name":"web","image":"web:2"},{"name":"side","image":"side:1"}]},"metadata":{"annotations":{"checksum/config":"aaa"}}}`)
	for _, tc := range []struct{ path, rendered, want string }{
		{"data.password", `{"data":{"password":"new","user":"u"}}`, `{"data":{"password":"live","user":"u"}}`},
		{"data.token", `{"data":{"token":"t","user":"u"}}`, `{"data":{"user":"u"}}`},
		{`metadata.annotations["checksum/config"]`, `{"metadata":{"annotations":{"checksum/config":"bbb"}}}`, `{"metadata":{"annotations":{"checksum/config":"aaa"}}}`},
		{`metadata.annotations["checksum/config"]`, `{"metadata":{}}`, `{"metadata":{"annotations":{"checksum/config":"aaa"}}}`},
		{"spec.containers[name=web].image", `{"spec":{"containers":[{"name":"web","image":"web:3"}]}}`, `{"spec":{"containers":[{"name":"web","image":"web:2"}]}}`},
		{"spec.containers[name=new]", `{"spec":{"containers":[{"name":"web"},{"name":"new"}]}}`, `{"spec":{"containers":[{"name":"web"}]}}`},
		{"spec.containers[1].image", `{"spec":{"containers":[{"name":"web"},{"name":"side","image":"x"}]}}`, `{"spec":{"containers":[{"name":"web"},{"name":"side","image":"side:1"}]}}`},
		{"spec.missing.deep", `{"spec":{}}`, `{"spec":{}}`},
	} {
		p, err := Parse(tc.path)
		if err != nil {
			t.Fatal(err)
		}
		dst := obj(t, tc.rendered)
		p.CopyFrom(dst, live)
		if want := obj(t, tc.want); !reflect.DeepEqual(dst, want) {
			t.Errorf("%s: got %v, want %v", tc.path, dst, want)
		}
	}
}

func TestCopyAll_RemovesFromTheEnd(t *testing.T) {
	dst := map[string]any{"spec": map[string]any{"items": []any{"a", "b", "c"}}}
	src := map[string]any{"spec": map[string]any{"items": []any{}}}
	var paths []Path
	for _, s := range []string{"spec.items[0]", "spec.items[1]"} {
		p, err := Parse(s)
		if err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}
	CopyAll(paths, dst, src)
	got := dst["spec"].(map[string]any)["items"].([]any)
	if len(got) != 1 || got[0] != "c" {
		t.Errorf("items = %v, want [c]", got)
	}
}

func mustPaths(t *testing.T, ss ...string) []Path {
	t.Helper()
	var out []Path
	for _, s := range ss {
		p, err := Parse(s)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

func TestCopyAll_InterleavedAndDuplicatePaths(t *testing.T) {
	for name, paths := range map[string][]string{
		"interleaved": {"spec.items[0]", "metadata.x", "spec.items[1]"},
		"duplicate":   {"spec.items[0]", "spec.items[0]", "spec.items[1]"},
	} {
		dst := map[string]any{"spec": map[string]any{"items": []any{"a", "b", "c"}}, "metadata": map[string]any{}}
		src := map[string]any{"spec": map[string]any{"items": []any{}}}
		CopyAll(mustPaths(t, paths...), dst, src)
		got := dst["spec"].(map[string]any)["items"].([]any)
		if len(got) != 1 || got[0] != "c" {
			t.Errorf("%s: items = %v, want [c]", name, got)
		}
	}
	// One rule twice removes one item, not two.
	dst := map[string]any{"spec": map[string]any{"items": []any{"a", "b", "c"}}}
	CopyAll(mustPaths(t, "spec.items[0]", "spec.items[0]"), dst, map[string]any{"spec": map[string]any{"items": []any{}}})
	if got := dst["spec"].(map[string]any)["items"].([]any); len(got) != 2 || got[0] != "b" {
		t.Errorf("duplicate: items = %v, want [b c]", got)
	}
}

func TestCopyFrom_MissingListLeavesRenderAlone(t *testing.T) {
	dst := map[string]any{"spec": map[string]any{"containers": []any{}}}
	src := map[string]any{"spec": map[string]any{"initContainers": []any{map[string]any{"name": "init", "image": "x"}}}}
	mustPaths(t, "spec.initContainers[name=init].image")[0].CopyFrom(dst, src)
	if _, ok := dst["spec"].(map[string]any)["initContainers"]; ok {
		t.Errorf("render gained initContainers: %v", dst)
	}
	// Keys alone are still created.
	mustPaths(t, "metadata.annotations.a")[0].CopyFrom(dst, map[string]any{"metadata": map[string]any{"annotations": map[string]any{"a": "1"}}})
	if dst["metadata"].(map[string]any)["annotations"].(map[string]any)["a"] != "1" {
		t.Errorf("annotation not copied: %v", dst)
	}
}

func TestCopyAll_AncestorsAndMixedSelectors(t *testing.T) {
	items := func() map[string]any {
		return map[string]any{"spec": map[string]any{"items": []any{
			map[string]any{"name": "web", "image": "1"},
			map[string]any{"name": "side", "image": "2"},
			map[string]any{"name": "third", "image": "3"},
		}}}
	}
	empty := map[string]any{"spec": map[string]any{"items": []any{}}}
	names := func(dst map[string]any) []string {
		var out []string
		for _, it := range dst["spec"].(map[string]any)["items"].([]any) {
			m := it.(map[string]any)
			out = append(out, m["name"].(string)+":"+fmt.Sprint(m["image"]))
		}
		return out
	}

	// The descendant of a removed item must not land on the item that took its place.
	dst := items()
	CopyAll(mustPaths(t, "spec.items[0]", "spec.items[0].image"), dst, empty)
	if got := names(dst); !slices.Equal(got, []string{"side:2", "third:3"}) {
		t.Errorf("ancestor: %v", got)
	}

	// A keyed and a positional removal both name items of the original list.
	dst = items()
	CopyAll(mustPaths(t, "spec.items[name=web]", "spec.items[1]"), dst, empty)
	if got := names(dst); !slices.Equal(got, []string{"third:3"}) {
		t.Errorf("mixed: %v", got)
	}

	// A keyed path reads the live item by key, wherever it sits in the live list.
	dst = items()
	live := map[string]any{"spec": map[string]any{"items": []any{
		map[string]any{"name": "third", "image": "30"},
		map[string]any{"name": "web", "image": "10"},
	}}}
	CopyAll(mustPaths(t, "spec.items[name=web].image"), dst, live)
	if got := names(dst); !slices.Equal(got, []string{"web:10", "side:2", "third:3"}) {
		t.Errorf("keyed copy: %v", got)
	}
}
