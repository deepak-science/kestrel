// Package fieldpath parses and applies the field paths drift.ignore names, in the form drift reports them:
// spec.template.spec.containers[name=web].image, metadata.annotations["checksum/config"], spec.ports[0].
package fieldpath

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// Segment is one step of a path. Exactly one of Key, Match or Index applies, as Kind says.
type Segment struct {
	Kind SegmentKind
	// Key is a map key.
	Key string
	// Match selects the list item whose fields equal these values, e.g. [name=web].
	Match map[string]string
	// Index selects a list item by position.
	Index int
}

type SegmentKind int

const (
	KeySeg SegmentKind = iota
	MatchSeg
	IndexSeg
)

// Path is a parsed field path.
type Path []Segment

// Parse reads a dotted path. A key with dots or brackets in it is quoted: annotations["app.kubernetes.io/name"].
func Parse(s string) (Path, error) {
	if strings.TrimSpace(s) == "" {
		return nil, errors.New("empty field path")
	}
	var p Path
	i := 0
	expectKey := true
	for i < len(s) {
		switch s[i] {
		case '.':
			if expectKey {
				return nil, fmt.Errorf("field path %q: empty segment at %d", s, i)
			}
			expectKey = true
			i++
		case '[':
			end, seg, err := parseBracket(s, i)
			if err != nil {
				return nil, err
			}
			if expectKey && len(p) > 0 && s[i-1] == '.' {
				return nil, fmt.Errorf("field path %q: '.' before '[' at %d", s, i)
			}
			p = append(p, seg)
			expectKey = false
			i = end
		default:
			if !expectKey {
				return nil, fmt.Errorf("field path %q: expected '.' or '[' at %d", s, i)
			}
			j := i
			for j < len(s) && s[j] != '.' && s[j] != '[' {
				if s[j] == ']' || s[j] == '"' {
					return nil, fmt.Errorf("field path %q: unexpected %q at %d", s, s[j], j)
				}
				j++
			}
			p = append(p, Segment{Kind: KeySeg, Key: s[i:j]})
			expectKey = false
			i = j
		}
	}
	if expectKey {
		return nil, fmt.Errorf("field path %q: ends with '.'", s)
	}
	return p, nil
}

// parseBracket reads [N], [k=v,k2=v2] or ["key"] starting at s[i] == '['; it returns the index after ']'.
func parseBracket(s string, i int) (int, Segment, error) {
	if strings.HasPrefix(s[i:], `["`) {
		end := strings.Index(s[i+2:], `"]`)
		if end < 0 {
			return 0, Segment{}, fmt.Errorf("field path %q: unterminated [\" at %d", s, i)
		}
		key := s[i+2 : i+2+end]
		if key == "" {
			return 0, Segment{}, fmt.Errorf("field path %q: empty quoted key at %d", s, i)
		}
		return i + 2 + end + 2, Segment{Kind: KeySeg, Key: key}, nil
	}
	end := strings.IndexByte(s[i:], ']')
	if end < 0 {
		return 0, Segment{}, fmt.Errorf("field path %q: unterminated [ at %d", s, i)
	}
	body := s[i+1 : i+end]
	next := i + end + 1
	if n, err := strconv.Atoi(body); err == nil {
		if n < 0 {
			return 0, Segment{}, fmt.Errorf("field path %q: negative index", s)
		}
		return next, Segment{Kind: IndexSeg, Index: n}, nil
	}
	m := map[string]string{}
	for _, part := range strings.Split(body, ",") {
		k, v, ok := strings.Cut(part, "=")
		if !ok || k == "" {
			return 0, Segment{}, fmt.Errorf("field path %q: [%s] is not an index or a key=value match", s, body)
		}
		m[k] = v
	}
	return next, Segment{Kind: MatchSeg, Match: m}, nil
}

// Equal compares two segments.
func (s Segment) Equal(o Segment) bool {
	if s.Kind != o.Kind {
		return false
	}
	switch s.Kind {
	case KeySeg:
		return s.Key == o.Key
	case IndexSeg:
		return s.Index == o.Index
	}
	return maps.Equal(s.Match, o.Match)
}

// Covers reports whether p is other or an ancestor of it.
func (p Path) Covers(other Path) bool {
	if len(p) > len(other) {
		return false
	}
	for i := range p {
		if !p[i].Equal(other[i]) {
			return false
		}
	}
	return true
}

// Get returns the value at p in obj, and whether it is set.
func (p Path) Get(obj any) (any, bool) {
	cur := obj
	for _, seg := range p {
		next, ok := step(cur, seg)
		if !ok {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

// CopyFrom makes p in dst what it is in src: src's value when set there, else absent.
// A list item selected by Match or Index must already exist in dst for anything below it to be copied.
func (p Path) CopyFrom(dst, src map[string]any) { copyPath(p, p, dst, src) }

// copyPath is CopyFrom with the item in dst named by p and the value read from src by srcPath.
func copyPath(p, srcPath Path, dst, src map[string]any) {
	if len(p) == 0 {
		return
	}
	val, ok := srcPath.Get(src)
	parent, ok2 := p[:len(p)-1].Get(dst)
	if !ok2 {
		if !ok {
			return
		}
		parent = ensure(dst, p[:len(p)-1])
		if parent == nil {
			return
		}
	}
	last := p[len(p)-1]
	switch c := parent.(type) {
	case map[string]any:
		if last.Kind != KeySeg {
			return
		}
		if ok {
			c[last.Key] = val
		} else {
			delete(c, last.Key)
		}
	case []any:
		i := index(c, last)
		if i < 0 {
			return
		}
		if ok {
			c[i] = val
		} else {
			// A slice can't shrink in place, so the shorter list replaces it in its parent.
			setIn(dst, p[:len(p)-1], append(c[:i:i], c[i+1:]...))
		}
	}
}

// CopyAll applies CopyFrom for each path as if all ran at once against the original dst.
// Selectors are resolved to positions in dst first, then paths run highest position first, so removing one list item doesn't shift the items later paths name.
// A path an earlier one covers is skipped: its ancestor already took the live value, or removed the item.
func CopyAll(paths []Path, dst, src map[string]any) {
	type edit struct{ at, from Path }
	edits := make([]edit, 0, len(paths))
	for _, p := range paths {
		edits = append(edits, edit{resolve(p, dst), p})
	}
	slices.SortStableFunc(edits, func(a, b edit) int { return comparePaths(a.at, b.at) })
	var done []Path
	for _, e := range edits {
		if slices.ContainsFunc(done, func(d Path) bool { return d.Covers(e.at) }) {
			continue
		}
		done = append(done, e.at)
		copyPath(e.at, e.from, dst, src)
	}
}

// resolve rewrites p's Match segments as the positions they select in obj, as far as obj has the path.
func resolve(p Path, obj any) Path {
	out := slices.Clone(p)
	cur := obj
	for i, seg := range p {
		if list, ok := cur.([]any); ok && seg.Kind == MatchSeg {
			if n := index(list, seg); n >= 0 {
				out[i] = Segment{Kind: IndexSeg, Index: n}
			}
		}
		next, ok := step(cur, seg)
		if !ok {
			break
		}
		cur = next
	}
	return out
}

// comparePaths is a total order on paths that puts higher indices of the same list first.
func comparePaths(a, b Path) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if c := compareSegments(a[i], b[i]); c != 0 {
			return c
		}
	}
	return len(a) - len(b)
}

func compareSegments(a, b Segment) int {
	if a.Kind != b.Kind {
		return int(a.Kind) - int(b.Kind)
	}
	switch a.Kind {
	case KeySeg:
		return strings.Compare(a.Key, b.Key)
	case IndexSeg:
		return b.Index - a.Index
	}
	return strings.Compare(matchString(a.Match), matchString(b.Match))
}

func matchString(m map[string]string) string {
	parts := make([]string, 0, len(m))
	for k, v := range m {
		parts = append(parts, k+"="+v)
	}
	slices.Sort(parts)
	return strings.Join(parts, ",")
}

// ensure creates the maps along p in obj, for keys only, and returns the innermost.
// It returns nil, leaving obj untouched, when a list step is missing.
func ensure(obj map[string]any, p Path) any {
	var cur any = obj
	for i, seg := range p {
		next, ok := step(cur, seg)
		if ok {
			cur = next
			continue
		}
		m, isMap := cur.(map[string]any)
		if !isMap || slices.ContainsFunc(p[i:], func(s Segment) bool { return s.Kind != KeySeg }) {
			return nil
		}
		for _, rest := range p[i:] {
			child := map[string]any{}
			m[rest.Key] = child
			m = child
		}
		return m
	}
	return cur
}

// setIn replaces the value at a non-empty p, whose parent exists.
func setIn(obj map[string]any, p Path, val any) {
	parent, ok := p[:len(p)-1].Get(obj)
	if !ok {
		return
	}
	last := p[len(p)-1]
	switch c := parent.(type) {
	case map[string]any:
		if last.Kind == KeySeg {
			c[last.Key] = val
		}
	case []any:
		if i := index(c, last); i >= 0 {
			c[i] = val
		}
	}
}

func step(cur any, seg Segment) (any, bool) {
	switch c := cur.(type) {
	case map[string]any:
		if seg.Kind != KeySeg {
			return nil, false
		}
		v, ok := c[seg.Key]
		return v, ok
	case []any:
		i := index(c, seg)
		if i < 0 {
			return nil, false
		}
		return c[i], true
	}
	return nil, false
}

func index(list []any, seg Segment) int {
	switch seg.Kind {
	case IndexSeg:
		if seg.Index < len(list) {
			return seg.Index
		}
	case MatchSeg:
		for i, item := range list {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			all := true
			for k, v := range seg.Match {
				if fmt.Sprint(m[k]) != v {
					all = false
					break
				}
			}
			if all {
				return i
			}
		}
	}
	return -1
}
