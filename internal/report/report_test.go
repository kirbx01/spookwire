package report_test

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/kirbx01/spookwire/internal/compare"
	"github.com/kirbx01/spookwire/internal/report"
	"github.com/kirbx01/spookwire/internal/storage"
)

func ok(method, path string, base, cand time.Duration) storage.Result {
	return storage.Result{Method: method, Path: path, BaselineStatus: 200, CandidateStatus: 200, BaselineLatency: base, CandidateLatency: cand}
}

func TestNormalizePath(t *testing.T) {
	cases := map[string]string{
		"/users/42":          "/users/{id}",
		"/users/42/orders/7": "/users/{id}/orders/{id}",
		"/users/me":          "/users/me",
		"/items/123e4567-e89b-12d3-a456-426614174000": "/items/{id}",
		"/blobs/0123456789abcdef":                     "/blobs/{id}",
		"":                                            "/",
		"/":                                           "/",
	}
	for in, want := range cases {
		if got := report.NormalizePath(in); got != want {
			t.Fatalf("NormalizePath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPercentilesUseNearestRank(t *testing.T) {
	var results []storage.Result
	for i := 1; i <= 100; i++ {
		d := time.Duration(i) * time.Millisecond
		results = append(results, ok("GET", "/a", d, d))
	}
	rep := report.Build(report.Meta{RunID: 1, Kind: "replay"}, results, 0)
	l := rep.Summary.Baseline
	if l.Count != 100 || l.P50 != 50 || l.P95 != 95 || l.P99 != 99 {
		t.Fatalf("unexpected percentiles: %+v", l)
	}
}

func TestSummaryAndEndpointCounts(t *testing.T) {
	status := compare.Diff{Differences: []compare.Difference{{Kind: compare.KindStatus, Change: compare.Changed, Baseline: "200", Candidate: "500", Semantic: true}}}
	body := compare.Diff{Differences: []compare.Difference{{Kind: compare.KindBody, Change: compare.Changed, Path: "a", Semantic: true}}}
	fmtOnly := compare.Diff{Differences: []compare.Difference{{Kind: compare.KindFormatting, Change: compare.Changed}}}
	slow := compare.Diff{Differences: []compare.Difference{{Kind: compare.KindLatency, Change: compare.Changed}}}

	results := []storage.Result{
		ok("GET", "/users/1", time.Millisecond, time.Millisecond),
		{Method: "GET", Path: "/users/2", BaselineStatus: 200, CandidateStatus: 500, Diff: status},
		{Method: "GET", Path: "/users/3", BaselineStatus: 200, CandidateStatus: 200, Diff: body},
		{Method: "GET", Path: "/health", BaselineStatus: 200, CandidateStatus: 200, Diff: fmtOnly},
		{Method: "GET", Path: "/slow", BaselineStatus: 200, CandidateStatus: 200, Diff: slow},
		{Method: "GET", Path: "/down", Error: "connection refused"},
	}
	rep := report.Build(report.Meta{RunID: 7, Kind: "replay", Target: "http://t"}, results, 3)
	s := rep.Summary
	if s.Total != 6 || s.Succeeded != 5 || s.Failed != 1 || s.Skipped != 3 {
		t.Fatalf("unexpected totals: %+v", s)
	}
	if s.StatusMismatches != 1 || s.ResponseDiffs != 1 || s.FormattingOnly != 1 || s.LatencyRegressions != 1 {
		t.Fatalf("unexpected classification: %+v", s)
	}
	if !rep.HasRegressions() {
		t.Fatal("expected regressions")
	}
	var users *report.Endpoint
	for i := range rep.Endpoints {
		if rep.Endpoints[i].Endpoint == "GET /users/{id}" {
			users = &rep.Endpoints[i]
		}
	}
	if users == nil || users.Total != 3 || users.StatusMismatches != 1 || users.ResponseDiffs != 1 {
		t.Fatalf("unexpected users endpoint: %+v", users)
	}
	if len(rep.Findings) != 4 {
		t.Fatalf("findings = %d, want 4 (formatting-only is not a finding)", len(rep.Findings))
	}
}

func TestCleanReportHasNoRegressions(t *testing.T) {
	fmtOnly := compare.Diff{Differences: []compare.Difference{{Kind: compare.KindFormatting, Change: compare.Changed}}}
	rep := report.Build(report.Meta{}, []storage.Result{
		ok("GET", "/a", time.Millisecond, time.Millisecond),
		{Method: "GET", Path: "/b", BaselineStatus: 200, CandidateStatus: 200, Diff: fmtOnly},
	}, 0)
	if rep.HasRegressions() {
		t.Fatalf("unexpected regressions: %+v", rep.Summary)
	}
}

func TestAggregatorMatchesBuild(t *testing.T) {
	a := report.NewAggregator()
	a.Add(ok("GET", "/a", time.Millisecond, 2*time.Millisecond))
	a.AddSkipped(2)
	rep := a.Report(report.Meta{RunID: 1, Kind: "shadow"})
	if rep.Summary.Total != 1 || rep.Summary.Skipped != 2 || rep.Kind != "shadow" {
		t.Fatalf("unexpected report: %+v", rep)
	}
}

func TestRenderTextAndJSON(t *testing.T) {
	status := compare.Diff{Differences: []compare.Difference{{Kind: compare.KindStatus, Change: compare.Changed, Baseline: "200", Candidate: "500", Semantic: true}}}
	rep := report.Build(report.Meta{RunID: 3, Kind: "replay", Target: "http://t"}, []storage.Result{
		{CaptureID: 5, Method: "GET", Path: "/users/1", BaselineStatus: 200, CandidateStatus: 500, Diff: status},
	}, 0)

	var text bytes.Buffer
	if err := report.RenderText(&text, rep, 10); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Run #3", "GET /users/{id}", "status changed: 200 -> 500", "REGRESSIONS DETECTED"} {
		if !strings.Contains(text.String(), want) {
			t.Fatalf("text report missing %q:\n%s", want, text.String())
		}
	}

	var js bytes.Buffer
	if err := report.WriteJSON(&js, rep); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"status_mismatches": 1`, `"run_id": 3`, `"endpoint": "GET /users/{id}"`} {
		if !strings.Contains(js.String(), want) {
			t.Fatalf("json report missing %q:\n%s", want, js.String())
		}
	}
}
