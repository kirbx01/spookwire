package report

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"regexp"
	"sort"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/kirbx01/spookwire/internal/compare"
	"github.com/kirbx01/spookwire/internal/storage"
)

const (
	maxSamples  = 50000
	maxFindings = 200
)

type Latency struct {
	Count int     `json:"count"`
	P50   float64 `json:"p50_ms"`
	P95   float64 `json:"p95_ms"`
	P99   float64 `json:"p99_ms"`
}

type Summary struct {
	Total              int     `json:"total"`
	Succeeded          int     `json:"succeeded"`
	Failed             int     `json:"failed"`
	Skipped            int     `json:"skipped"`
	StatusMismatches   int     `json:"status_mismatches"`
	ResponseDiffs      int     `json:"response_diffs"`
	FormattingOnly     int     `json:"formatting_only"`
	LatencyRegressions int     `json:"latency_regressions"`
	Baseline           Latency `json:"baseline_latency"`
	Candidate          Latency `json:"candidate_latency"`
}

type Endpoint struct {
	Endpoint           string  `json:"endpoint"`
	Method             string  `json:"method"`
	Path               string  `json:"path"`
	Total              int     `json:"total"`
	Failed             int     `json:"failed"`
	StatusMismatches   int     `json:"status_mismatches"`
	ResponseDiffs      int     `json:"response_diffs"`
	FormattingOnly     int     `json:"formatting_only"`
	LatencyRegressions int     `json:"latency_regressions"`
	Baseline           Latency `json:"baseline_latency"`
	Candidate          Latency `json:"candidate_latency"`
}

type Finding struct {
	CaptureID       int64                `json:"capture_id"`
	Method          string               `json:"method"`
	Path            string               `json:"path"`
	BaselineStatus  int                  `json:"baseline_status"`
	CandidateStatus int                  `json:"candidate_status"`
	Error           string               `json:"error,omitempty"`
	Differences     []compare.Difference `json:"differences,omitempty"`
}

type Report struct {
	RunID             int64      `json:"run_id"`
	Kind              string     `json:"kind"`
	Target            string     `json:"target"`
	GeneratedAt       time.Time  `json:"generated_at"`
	Summary           Summary    `json:"summary"`
	Endpoints         []Endpoint `json:"endpoints"`
	Findings          []Finding  `json:"findings"`
	FindingsTruncated bool       `json:"findings_truncated,omitempty"`
}

func (r Report) HasRegressions() bool {
	s := r.Summary
	return s.Failed > 0 || s.StatusMismatches > 0 || s.ResponseDiffs > 0 || s.LatencyRegressions > 0
}

type Meta struct {
	RunID  int64
	Kind   string
	Target string
}

type counters struct {
	total              int
	failed             int
	statusMismatches   int
	responseDiffs      int
	formattingOnly     int
	latencyRegressions int
}

func (c *counters) record(r storage.Result) {
	c.total++
	if r.Error != "" {
		c.failed++
		return
	}
	if r.Diff.StatusMismatch() {
		c.statusMismatches++
	}
	if r.Diff.ResponseDiff() {
		c.responseDiffs++
	}
	if r.Diff.FormattingOnly() {
		c.formattingOnly++
	}
	if r.Diff.LatencyRegression() {
		c.latencyRegressions++
	}
}

type series struct {
	seen    int64
	samples []time.Duration
}

func (s *series) add(d time.Duration) {
	s.seen++
	if len(s.samples) < maxSamples {
		s.samples = append(s.samples, d)
		return
	}
	if j := rand.Int64N(s.seen); j < maxSamples {
		s.samples[j] = d
	}
}

func (s *series) latency() Latency {
	if len(s.samples) == 0 {
		return Latency{}
	}
	ms := make([]float64, len(s.samples))
	for i, d := range s.samples {
		ms[i] = float64(d) / float64(time.Millisecond)
	}
	sort.Float64s(ms)
	return Latency{
		Count: int(s.seen),
		P50:   round3(percentile(ms, 50)),
		P95:   round3(percentile(ms, 95)),
		P99:   round3(percentile(ms, 99)),
	}
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	rank := int(math.Ceil(p/100*float64(len(sorted)))) - 1
	if rank < 0 {
		rank = 0
	}
	if rank >= len(sorted) {
		rank = len(sorted) - 1
	}
	return sorted[rank]
}

func round3(v float64) float64 {
	return math.Round(v*1000) / 1000
}

type endpointStats struct {
	method    string
	path      string
	counters  counters
	baseline  series
	candidate series
}

type Aggregator struct {
	mu        sync.Mutex
	totals    counters
	skipped   int
	baseline  series
	candidate series
	endpoints map[string]*endpointStats
	findings  []Finding
	truncated bool
}

func NewAggregator() *Aggregator {
	return &Aggregator{endpoints: make(map[string]*endpointStats)}
}

var idPattern = regexp.MustCompile(`^(?:[0-9]+|[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}|[0-9a-fA-F]{16,})$`)

func NormalizePath(p string) string {
	if p == "" {
		return "/"
	}
	segments := strings.Split(p, "/")
	for i, s := range segments {
		if s != "" && idPattern.MatchString(s) {
			segments[i] = "{id}"
		}
	}
	return strings.Join(segments, "/")
}

func isFinding(r storage.Result) bool {
	return r.Error != "" || r.Diff.Semantic() || r.Diff.LatencyRegression()
}

func (a *Aggregator) Add(r storage.Result) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.totals.record(r)
	path := NormalizePath(r.Path)
	key := r.Method + " " + path
	ep, ok := a.endpoints[key]
	if !ok {
		ep = &endpointStats{method: r.Method, path: path}
		a.endpoints[key] = ep
	}
	ep.counters.record(r)
	if r.Error == "" {
		a.baseline.add(r.BaselineLatency)
		a.candidate.add(r.CandidateLatency)
		ep.baseline.add(r.BaselineLatency)
		ep.candidate.add(r.CandidateLatency)
	}
	if isFinding(r) {
		if len(a.findings) < maxFindings {
			a.findings = append(a.findings, Finding{
				CaptureID:       r.CaptureID,
				Method:          r.Method,
				Path:            r.Path,
				BaselineStatus:  r.BaselineStatus,
				CandidateStatus: r.CandidateStatus,
				Error:           r.Error,
				Differences:     r.Diff.Differences,
			})
		} else {
			a.truncated = true
		}
	}
}

func (a *Aggregator) AddSkipped(n int) {
	a.mu.Lock()
	a.skipped += n
	a.mu.Unlock()
}

func (a *Aggregator) Report(m Meta) Report {
	a.mu.Lock()
	defer a.mu.Unlock()
	t := a.totals
	rep := Report{
		RunID:       m.RunID,
		Kind:        m.Kind,
		Target:      m.Target,
		GeneratedAt: time.Now().UTC(),
		Summary: Summary{
			Total:              t.total,
			Succeeded:          t.total - t.failed,
			Failed:             t.failed,
			Skipped:            a.skipped,
			StatusMismatches:   t.statusMismatches,
			ResponseDiffs:      t.responseDiffs,
			FormattingOnly:     t.formattingOnly,
			LatencyRegressions: t.latencyRegressions,
			Baseline:           a.baseline.latency(),
			Candidate:          a.candidate.latency(),
		},
		Endpoints:         make([]Endpoint, 0, len(a.endpoints)),
		Findings:          append([]Finding(nil), a.findings...),
		FindingsTruncated: a.truncated,
	}
	for key, ep := range a.endpoints {
		c := ep.counters
		rep.Endpoints = append(rep.Endpoints, Endpoint{
			Endpoint:           key,
			Method:             ep.method,
			Path:               ep.path,
			Total:              c.total,
			Failed:             c.failed,
			StatusMismatches:   c.statusMismatches,
			ResponseDiffs:      c.responseDiffs,
			FormattingOnly:     c.formattingOnly,
			LatencyRegressions: c.latencyRegressions,
			Baseline:           ep.baseline.latency(),
			Candidate:          ep.candidate.latency(),
		})
	}
	sort.Slice(rep.Endpoints, func(i, j int) bool {
		return rep.Endpoints[i].Endpoint < rep.Endpoints[j].Endpoint
	})
	return rep
}

func Build(m Meta, results []storage.Result, skipped int) Report {
	a := NewAggregator()
	for _, r := range results {
		a.Add(r)
	}
	a.AddSkipped(skipped)
	return a.Report(m)
}

func WriteJSON(w io.Writer, r Report) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}

type printer struct {
	w   io.Writer
	err error
}

func (p *printer) printf(format string, args ...any) {
	if p.err != nil {
		return
	}
	_, p.err = fmt.Fprintf(p.w, format, args...)
}

func describe(d compare.Difference) string {
	var b strings.Builder
	b.WriteString(string(d.Kind))
	b.WriteString(" ")
	b.WriteString(string(d.Change))
	if d.Path != "" {
		b.WriteString(" ")
		b.WriteString(d.Path)
	}
	switch {
	case d.Note != "":
		b.WriteString(": ")
		b.WriteString(d.Note)
	case d.Baseline != "" && d.Candidate != "":
		fmt.Fprintf(&b, ": %s -> %s", d.Baseline, d.Candidate)
	case d.Baseline != "":
		fmt.Fprintf(&b, ": was %s", d.Baseline)
	case d.Candidate != "":
		fmt.Fprintf(&b, ": now %s", d.Candidate)
	}
	return b.String()
}

func RenderText(w io.Writer, r Report, maxFindingsShown int) error {
	p := &printer{w: w}
	s := r.Summary
	p.printf("Run #%d (%s) against %s\n", r.RunID, r.Kind, r.Target)
	p.printf("Generated %s\n\n", r.GeneratedAt.Format(time.RFC3339))
	p.printf("Requests            %d total, %d succeeded, %d failed, %d skipped\n", s.Total, s.Succeeded, s.Failed, s.Skipped)
	p.printf("Status mismatches   %d\n", s.StatusMismatches)
	p.printf("Response diffs      %d\n", s.ResponseDiffs)
	p.printf("Formatting only     %d\n", s.FormattingOnly)
	p.printf("Latency regressions %d\n\n", s.LatencyRegressions)

	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	lat := func(name string, l Latency) {
		if p.err == nil {
			_, p.err = fmt.Fprintf(tw, "%s\t%.1f\t%.1f\t%.1f\n", name, l.P50, l.P95, l.P99)
		}
	}
	if p.err == nil {
		_, p.err = fmt.Fprintln(tw, "LATENCY (ms)\tP50\tP95\tP99")
	}
	lat("baseline", s.Baseline)
	lat("candidate", s.Candidate)
	if p.err == nil {
		p.err = tw.Flush()
	}

	p.printf("\n")
	tw = tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	if p.err == nil {
		_, p.err = fmt.Fprintln(tw, "ENDPOINT\tREQ\tFAIL\tSTATUS\tDIFF\tFMT\tSLOW\tP95 BASE\tP95 CAND")
	}
	for _, e := range r.Endpoints {
		if p.err != nil {
			break
		}
		_, p.err = fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%d\t%d\t%d\t%.1f\t%.1f\n",
			e.Endpoint, e.Total, e.Failed, e.StatusMismatches, e.ResponseDiffs, e.FormattingOnly,
			e.LatencyRegressions, e.Baseline.P95, e.Candidate.P95)
	}
	if p.err == nil {
		p.err = tw.Flush()
	}

	if len(r.Findings) > 0 {
		shown := len(r.Findings)
		if maxFindingsShown > 0 && shown > maxFindingsShown {
			shown = maxFindingsShown
		}
		p.printf("\nFindings (%d of %d recorded)\n", shown, len(r.Findings))
		for _, f := range r.Findings[:shown] {
			p.printf("  #%d %s %s  status %d -> %d\n", f.CaptureID, f.Method, f.Path, f.BaselineStatus, f.CandidateStatus)
			if f.Error != "" {
				p.printf("      error: %s\n", f.Error)
			}
			for _, d := range f.Differences {
				p.printf("      - %s\n", describe(d))
			}
		}
	}
	if r.HasRegressions() {
		p.printf("\nResult: REGRESSIONS DETECTED\n")
	} else {
		p.printf("\nResult: no regressions detected\n")
	}
	return p.err
}
