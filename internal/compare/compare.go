package compare

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

type Kind string

const (
	KindStatus     Kind = "status"
	KindHeader     Kind = "header"
	KindBody       Kind = "body"
	KindFormatting Kind = "formatting"
	KindLatency    Kind = "latency"
	KindError      Kind = "error"
)

type Change string

const (
	Added   Change = "added"
	Removed Change = "removed"
	Changed Change = "changed"
)

type Response struct {
	Status        int
	Header        http.Header
	Body          []byte
	BodyTruncated bool
	Latency       time.Duration
}

type Options struct {
	IgnorePaths    []string
	CompareHeaders []string
	LatencyRatio   float64
	LatencyFloor   time.Duration
}

type Difference struct {
	Kind      Kind   `json:"kind"`
	Change    Change `json:"change"`
	Path      string `json:"path,omitempty"`
	Baseline  string `json:"baseline,omitempty"`
	Candidate string `json:"candidate,omitempty"`
	Note      string `json:"note,omitempty"`
	Semantic  bool   `json:"semantic"`
}

type Diff struct {
	Differences []Difference `json:"differences,omitempty"`
}

func (d Diff) has(kind Kind) bool {
	for _, diff := range d.Differences {
		if diff.Kind == kind {
			return true
		}
	}
	return false
}

func (d Diff) StatusMismatch() bool {
	return d.has(KindStatus)
}

func (d Diff) ResponseDiff() bool {
	return d.has(KindHeader) || d.has(KindBody) || d.has(KindError)
}

func (d Diff) Semantic() bool {
	return d.StatusMismatch() || d.ResponseDiff()
}

func (d Diff) FormattingOnly() bool {
	return d.has(KindFormatting) && !d.Semantic()
}

func (d Diff) LatencyRegression() bool {
	return d.has(KindLatency)
}

func (d Diff) Empty() bool {
	return len(d.Differences) == 0
}

func Compare(base, cand Response, opts Options) Diff {
	var diffs []Difference
	if base.Status != cand.Status {
		diffs = append(diffs, Difference{
			Kind:      KindStatus,
			Change:    Changed,
			Baseline:  strconv.Itoa(base.Status),
			Candidate: strconv.Itoa(cand.Status),
			Semantic:  true,
		})
	}
	diffs = append(diffs, compareHeaders(base.Header, cand.Header, opts.CompareHeaders)...)
	diffs = append(diffs, compareBodies(base, cand, newMatcher(opts.IgnorePaths))...)
	if d, ok := latencyDifference(base.Latency, cand.Latency, opts); ok {
		diffs = append(diffs, d)
	}
	return Diff{Differences: diffs}
}

func compareHeaders(a, b http.Header, names []string) []Difference {
	var out []Difference
	for _, name := range names {
		name = http.CanonicalHeaderKey(strings.TrimSpace(name))
		if name == "" {
			continue
		}
		av, inA := a[name]
		bv, inB := b[name]
		aj := strings.Join(av, ", ")
		bj := strings.Join(bv, ", ")
		switch {
		case inA && !inB:
			out = append(out, Difference{Kind: KindHeader, Change: Removed, Path: name, Baseline: aj, Semantic: true})
		case !inA && inB:
			out = append(out, Difference{Kind: KindHeader, Change: Added, Path: name, Candidate: bj, Semantic: true})
		case inA && inB && aj != bj:
			out = append(out, Difference{Kind: KindHeader, Change: Changed, Path: name, Baseline: aj, Candidate: bj, Semantic: true})
		}
	}
	return out
}

func compareBodies(base, cand Response, m matcher) []Difference {
	if base.BodyTruncated || cand.BodyTruncated {
		return nil
	}
	if bytes.Equal(base.Body, cand.Body) {
		return nil
	}
	av, aerr := decodeJSON(base.Body)
	bv, berr := decodeJSON(cand.Body)
	if aerr != nil || berr != nil {
		aj := bytes.TrimSpace(base.Body)
		bj := bytes.TrimSpace(cand.Body)
		looksA := len(aj) > 0 && (aj[0] == '{' || aj[0] == '[')
		looksB := len(bj) > 0 && (bj[0] == '{' || bj[0] == '[')
		if looksA || looksB {
			return []Difference{{Kind: KindError, Change: Changed, Note: "body mismatch: one or both responses are not valid JSON", Semantic: true}}
		}
		return []Difference{{Kind: KindBody, Change: Changed, Baseline: preview(base.Body), Candidate: preview(cand.Body), Semantic: true}}
	}
	var out []Difference
	walk("", "", av, bv, m, &out)
	if len(out) > 0 {
		return out
	}
	var unfiltered []Difference
	walk("", "", av, bv, matcher{}, &unfiltered)
	if len(unfiltered) == 0 {
		return nil
	}
	return nil
}

func decodeJSON(body []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing data after JSON value")
	}
	return v, nil
}

type matcher map[string]struct{}

func newMatcher(paths []string) matcher {
	m := make(matcher, len(paths))
	for _, p := range paths {
		p = strings.TrimSpace(p)
		p = strings.TrimPrefix(p, "$")
		p = strings.TrimPrefix(p, ".")
		p = strings.ReplaceAll(p, "[*]", "[]")
		if p != "" {
			m[p] = struct{}{}
		}
	}
	return m
}

func (m matcher) ignored(display, pattern string) bool {
	if len(m) == 0 {
		return false
	}
	if _, ok := m[display]; ok {
		return true
	}
	_, ok := m[pattern]
	return ok
}

func join(parent, key string) string {
	if parent == "" {
		return key
	}
	return parent + "." + key
}

func unionKeys(a, b map[string]any) []string {
	keys := make([]string, 0, len(a)+len(b))
	for k := range a {
		keys = append(keys, k)
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

func walk(display, pattern string, a, b any, m matcher, out *[]Difference) {
	if m.ignored(display, pattern) {
		return
	}
	switch av := a.(type) {
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok {
			*out = append(*out, changedDiff(display, a, b))
			return
		}
		for _, key := range unionKeys(av, bv) {
			child := join(display, key)
			childPattern := join(pattern, key)
			x, inA := av[key]
			y, inB := bv[key]
			switch {
			case inA && !inB:
				if !m.ignored(child, childPattern) {
					*out = append(*out, removedDiff(child, x))
				}
			case !inA && inB:
				if !m.ignored(child, childPattern) {
					*out = append(*out, addedDiff(child, y))
				}
			default:
				walk(child, childPattern, x, y, m, out)
			}
		}
	case []any:
		bv, ok := b.([]any)
		if !ok {
			*out = append(*out, changedDiff(display, a, b))
			return
		}
		n := len(av)
		if len(bv) > n {
			n = len(bv)
		}
		for i := 0; i < n; i++ {
			child := fmt.Sprintf("%s[%d]", display, i)
			childPattern := pattern + "[]"
			switch {
			case i >= len(bv):
				if !m.ignored(child, childPattern) {
					*out = append(*out, removedDiff(child, av[i]))
				}
			case i >= len(av):
				if !m.ignored(child, childPattern) {
					*out = append(*out, addedDiff(child, bv[i]))
				}
			default:
				walk(child, childPattern, av[i], bv[i], m, out)
			}
		}
	case json.Number:
		bv, ok := b.(json.Number)
		if !ok || !numbersEqual(av, bv) {
			*out = append(*out, changedDiff(display, a, b))
		}
	default:
		if a != b {
			*out = append(*out, changedDiff(display, a, b))
		}
	}
}

func numbersEqual(a, b json.Number) bool {
	if a == b {
		return true
	}
	ra, okA := new(big.Rat).SetString(a.String())
	rb, okB := new(big.Rat).SetString(b.String())
	if !okA || !okB {
		return false
	}
	return ra.Cmp(rb) == 0
}

func changedDiff(path string, a, b any) Difference {
	return Difference{Kind: KindBody, Change: Changed, Path: path, Baseline: render(a), Candidate: render(b), Semantic: true}
}

func removedDiff(path string, a any) Difference {
	return Difference{Kind: KindBody, Change: Removed, Path: path, Baseline: render(a), Semantic: true}
}

func addedDiff(path string, b any) Difference {
	return Difference{Kind: KindBody, Change: Added, Path: path, Candidate: render(b), Semantic: true}
}

func render(v any) string {
	out, err := json.Marshal(v)
	if err != nil {
		return truncate(fmt.Sprint(v))
	}
	return truncate(string(out))
}

func preview(body []byte) string {
	return truncate(strconv.QuoteToASCII(string(body)))
}

func truncate(s string) string {
	r := []rune(s)
	if len(r) > 120 {
		return string(r[:117]) + "..."
	}
	return s
}

func latencyDifference(base, cand time.Duration, opts Options) (Difference, bool) {
	if opts.LatencyRatio <= 0 || base <= 0 || cand <= 0 {
		return Difference{}, false
	}
	if float64(cand) <= float64(base)*opts.LatencyRatio {
		return Difference{}, false
	}
	if cand-base < opts.LatencyFloor {
		return Difference{}, false
	}
	return Difference{
		Kind:      KindLatency,
		Change:    Changed,
		Baseline:  base.Round(time.Microsecond).String(),
		Candidate: cand.Round(time.Microsecond).String(),
	}, true
}
