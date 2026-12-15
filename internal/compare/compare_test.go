package compare_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kirbx01/spookwire/internal/compare"
)

func jsonResp(status int, body string) compare.Response {
	return compare.Response{
		Status: status,
		Header: http.Header{"Content-Type": {"application/json"}},
		Body:   []byte(body),
	}
}

func findDiff(d compare.Diff, kind compare.Kind, path string) (compare.Difference, bool) {
	for _, diff := range d.Differences {
		if diff.Kind == kind && diff.Path == path {
			return diff, true
		}
	}
	return compare.Difference{}, false
}

func TestIdenticalResponsesHaveNoDifferences(t *testing.T) {
	d := compare.Compare(jsonResp(200, `{"a":1}`), jsonResp(200, `{"a":1}`), compare.Options{})
	if !d.Empty() {
		t.Fatalf("unexpected differences: %+v", d.Differences)
	}
}

func TestKeyOrderAndWhitespaceAreEquivalent(t *testing.T) {
	a := jsonResp(200, `{"a":1,"b":[1,2],"c":{"x":true,"y":null}}`)
	b := jsonResp(200, "{\n  \"c\": {\"y\": null, \"x\": true},\n  \"b\": [1, 2],\n  \"a\": 1.0\n}")
	d := compare.Compare(a, b, compare.Options{})
	if !d.Empty() {
		t.Fatalf("structurally equivalent JSON should not differ: %+v", d.Differences)
	}
}

func TestSemanticDifferencesAreClassified(t *testing.T) {
	a := jsonResp(200, `{"id":1,"name":"ada","email":"a@x","tags":["a","b"],"meta":{"v":1}}`)
	b := jsonResp(200, `{"id":1,"name":"grace","display":"G","tags":["a","c","d"],"meta":{"v":2}}`)
	d := compare.Compare(a, b, compare.Options{})
	if !d.ResponseDiff() || !d.Semantic() || d.FormattingOnly() {
		t.Fatalf("unexpected classification: %+v", d.Differences)
	}
	cases := []struct {
		path   string
		change compare.Change
	}{
		{"name", compare.Changed},
		{"email", compare.Removed},
		{"display", compare.Added},
		{"tags[1]", compare.Changed},
		{"tags[2]", compare.Added},
		{"meta.v", compare.Changed},
	}
	for _, tc := range cases {
		got, ok := findDiff(d, compare.KindBody, tc.path)
		if !ok {
			t.Fatalf("missing difference at %s: %+v", tc.path, d.Differences)
		}
		if got.Change != tc.change || !got.Semantic {
			t.Fatalf("%s: got %+v, want change %s", tc.path, got, tc.change)
		}
	}
	if _, ok := findDiff(d, compare.KindBody, "id"); ok {
		t.Fatal("id should not differ")
	}
}

func TestArrayElementRemoved(t *testing.T) {
	d := compare.Compare(jsonResp(200, `{"a":[1,2,3]}`), jsonResp(200, `{"a":[1,2]}`), compare.Options{})
	got, ok := findDiff(d, compare.KindBody, "a[2]")
	if !ok || got.Change != compare.Removed {
		t.Fatalf("unexpected differences: %+v", d.Differences)
	}
}

func TestTypeChangeIsSemantic(t *testing.T) {
	d := compare.Compare(jsonResp(200, `{"a":"1"}`), jsonResp(200, `{"a":1}`), compare.Options{})
	if _, ok := findDiff(d, compare.KindBody, "a"); !ok {
		t.Fatalf("expected a type change: %+v", d.Differences)
	}
}

func TestNumbersCompareByValue(t *testing.T) {
	d := compare.Compare(jsonResp(200, `{"a":19.90,"b":1e2}`), jsonResp(200, `{"a":19.9,"b":100}`), compare.Options{})
	if d.Semantic() {
		t.Fatalf("numbers should be equal: %+v", d.Differences)
	}
}

func TestIgnoredPaths(t *testing.T) {
	a := jsonResp(200, `{"id":1,"meta":{"ts":"a"},"items":[{"id":1,"v":1},{"id":2,"v":2}]}`)
	b := jsonResp(200, `{"id":1,"meta":{"ts":"b"},"items":[{"id":9,"v":1},{"id":8,"v":2}]}`)

	d := compare.Compare(a, b, compare.Options{IgnorePaths: []string{"meta.ts", "$.items[*].id"}})
	if !d.Empty() {
		t.Fatalf("ignored paths still reported: %+v", d.Differences)
	}

	d = compare.Compare(a, b, compare.Options{IgnorePaths: []string{"meta.ts"}})
	if _, ok := findDiff(d, compare.KindBody, "items[0].id"); !ok {
		t.Fatalf("items[0].id should differ when not ignored: %+v", d.Differences)
	}
	if _, ok := findDiff(d, compare.KindBody, "meta.ts"); ok {
		t.Fatal("meta.ts should be ignored")
	}
}

func TestIgnoredAddedAndRemovedFields(t *testing.T) {
	a := jsonResp(200, `{"id":1,"old":true}`)
	b := jsonResp(200, `{"id":1,"new":true}`)
	d := compare.Compare(a, b, compare.Options{IgnorePaths: []string{"old", "new"}})
	if !d.Empty() {
		t.Fatalf("unexpected differences: %+v", d.Differences)
	}
}

func TestStatusMismatch(t *testing.T) {
	d := compare.Compare(jsonResp(200, `{}`), jsonResp(500, `{}`), compare.Options{})
	if !d.StatusMismatch() || !d.Semantic() {
		t.Fatalf("expected status mismatch: %+v", d.Differences)
	}
}

func TestOnlyConfiguredHeadersAreCompared(t *testing.T) {
	a := compare.Response{Status: 200, Header: http.Header{"Content-Type": {"application/json"}, "X-Version": {"1"}, "Etag": {"a"}}}
	b := compare.Response{Status: 200, Header: http.Header{"Content-Type": {"text/plain"}, "X-Version": {"2"}, "Etag": {"b"}}}

	d := compare.Compare(a, b, compare.Options{CompareHeaders: []string{"content-type", "X-Missing"}})
	if got, ok := findDiff(d, compare.KindHeader, "Content-Type"); !ok || got.Change != compare.Changed {
		t.Fatalf("expected Content-Type change: %+v", d.Differences)
	}
	if _, ok := findDiff(d, compare.KindHeader, "X-Version"); ok {
		t.Fatal("X-Version is not configured and must not be compared")
	}
	if _, ok := findDiff(d, compare.KindHeader, "X-Missing"); ok {
		t.Fatal("header absent on both sides must not differ")
	}

	d = compare.Compare(a, b, compare.Options{CompareHeaders: []string{"X-Version"}})
	if _, ok := findDiff(d, compare.KindHeader, "X-Version"); !ok {
		t.Fatalf("expected X-Version change: %+v", d.Differences)
	}
}

func TestHeaderAddedAndRemoved(t *testing.T) {
	a := compare.Response{Status: 200, Header: http.Header{"X-A": {"1"}}}
	b := compare.Response{Status: 200, Header: http.Header{"X-B": {"1"}}}
	d := compare.Compare(a, b, compare.Options{CompareHeaders: []string{"X-A", "X-B"}})
	if got, ok := findDiff(d, compare.KindHeader, "X-A"); !ok || got.Change != compare.Removed {
		t.Fatalf("expected X-A removed: %+v", d.Differences)
	}
	if got, ok := findDiff(d, compare.KindHeader, "X-B"); !ok || got.Change != compare.Added {
		t.Fatalf("expected X-B added: %+v", d.Differences)
	}
}

func TestNonJSONBodiesCompareByBytes(t *testing.T) {
	a := compare.Response{Status: 200, Body: []byte("hello")}
	b := compare.Response{Status: 200, Body: []byte("hello!")}
	d := compare.Compare(a, b, compare.Options{})
	if !d.ResponseDiff() {
		t.Fatalf("expected body difference: %+v", d.Differences)
	}
	if d := compare.Compare(a, a, compare.Options{}); !d.Empty() {
		t.Fatalf("identical bodies differ: %+v", d.Differences)
	}
}

func TestTruncatedBodiesAreNotCompared(t *testing.T) {
	a := compare.Response{Status: 200, Body: []byte(`{"a":`), BodyTruncated: true}
	b := compare.Response{Status: 200, Body: []byte(`{"a":1}`)}
	d := compare.Compare(a, b, compare.Options{})
	if !d.Empty() {
		t.Fatalf("truncated baseline should skip body comparison: %+v", d.Differences)
	}
}

func TestLatencyRegression(t *testing.T) {
	opts := compare.Options{LatencyRatio: 2, LatencyFloor: 20 * time.Millisecond}
	base := compare.Response{Status: 200, Latency: 10 * time.Millisecond}

	slow := compare.Response{Status: 200, Latency: 100 * time.Millisecond}
	if d := compare.Compare(base, slow, opts); !d.LatencyRegression() || d.Semantic() {
		t.Fatalf("expected non-semantic latency regression: %+v", d.Differences)
	}

	belowRatio := compare.Response{Status: 200, Latency: 15 * time.Millisecond}
	if d := compare.Compare(base, belowRatio, opts); d.LatencyRegression() {
		t.Fatal("slowdown below ratio must not regress")
	}

	belowFloor := compare.Response{Status: 200, Latency: 25 * time.Millisecond}
	if d := compare.Compare(base, belowFloor, opts); d.LatencyRegression() {
		t.Fatal("slowdown below floor must not regress")
	}

	if d := compare.Compare(base, slow, compare.Options{}); d.LatencyRegression() {
		t.Fatal("latency comparison must be disabled when ratio is zero")
	}
}

func TestJSONStructuralDifferences(t *testing.T) {
	cases := []struct {
		name      string
		a, b      string
		wantEmpty bool
	}{
		{name: "key order", a: `{"a":1,"b":{"x":true}}`, b: `{"b":{"x":true},"a":1}`, wantEmpty: true},
		{name: "nested array null", a: `{"a":[1,null,false,"x"]}`, b: `{"a":[1,null,false,"x"]}`, wantEmpty: true},
		{name: "empty structures", a: `{"a":{},"b":[]}`, b: `{"b":[],"a":{}}`, wantEmpty: true},
		{name: "number notation", a: `{"n":1}`, b: `{"n":1.0}`, wantEmpty: true},
		{name: "array difference", a: `{"a":[1,2]}`, b: `{"a":[1,3]}`, wantEmpty: false},
	}
	for _, tc := range cases {
		d := compare.Compare(jsonResp(200, tc.a), jsonResp(200, tc.b), compare.Options{})
		if tc.wantEmpty != d.Empty() {
			t.Fatalf("%s: differences=%+v", tc.name, d.Differences)
		}
	}
}

func TestInvalidJSONComparisonDoesNotLeakBody(t *testing.T) {
	secret := "super-secret-value"
	d := compare.Compare(jsonResp(200, `{"token":"`+secret+`"`), jsonResp(200, `not json`), compare.Options{})
	for _, diff := range d.Differences {
		if diff.Baseline != "" || diff.Candidate != "" || strings.Contains(diff.Note, secret) {
			t.Fatalf("invalid JSON diff leaked body or used unsafe preview: %+v", diff)
		}
	}
	found := false
	for _, diff := range d.Differences {
		if diff.Kind == compare.KindError {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected comparison error: %+v", d.Differences)
	}
}
