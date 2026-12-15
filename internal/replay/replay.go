package replay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kirbx01/spookwire/internal/compare"
	"github.com/kirbx01/spookwire/internal/config"
	"github.com/kirbx01/spookwire/internal/redaction"
	"github.com/kirbx01/spookwire/internal/report"
	"github.com/kirbx01/spookwire/internal/storage"
)

const ReplayHeader = "X-Spookwire-Replay"

var strippedHeaders = map[string]struct{}{
	"connection":          {},
	"keep-alive":          {},
	"proxy-connection":    {},
	"proxy-authenticate":  {},
	"proxy-authorization": {},
	"te":                  {},
	"trailer":             {},
	"transfer-encoding":   {},
	"upgrade":             {},
	"host":                {},
	"content-length":      {},
	"accept-encoding":     {},
	"forwarded":           {},
	"x-forwarded-for":     {},
	"x-forwarded-host":    {},
	"x-forwarded-proto":   {},
	"authorization":       {},
	"cookie":              {},
	"set-cookie":          {},
	"x-api-key":           {},
	"x-auth-token":        {},
}

type Options struct {
	Target       string
	Concurrency  int
	Rate         float64
	Timeout      time.Duration
	AllowUnsafe  bool
	Headers      http.Header
	Compare      compare.Options
	Redactor     *redaction.Redactor
	MaxBodyBytes int64
	SecretLookup func(string) (string, bool)
}

type Replayer struct {
	opts      Options
	base      *url.URL
	client    *http.Client
	transport *http.Transport
}

type Outcome struct {
	Results     []storage.Result
	Skipped     int
	Interrupted bool
}

func New(opts Options) (*Replayer, error) {
	base, err := config.ParseBaseURL(opts.Target)
	if err != nil {
		return nil, err
	}
	if opts.Rate < 0 {
		return nil, errors.New("replay: rate must not be negative")
	}
	if opts.Concurrency < 1 {
		opts.Concurrency = 1
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 10 * time.Second
	}
	if opts.MaxBodyBytes <= 0 {
		opts.MaxBodyBytes = 8 << 20
	}
	if opts.Redactor == nil {
		opts.Redactor = redaction.Default()
	}
	if opts.SecretLookup == nil {
		opts.SecretLookup = os.LookupEnv
	}
	transport := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:        opts.Concurrency * 2,
		MaxIdleConnsPerHost: opts.Concurrency,
		IdleConnTimeout:     60 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return &Replayer{opts: opts, base: base, client: client, transport: transport}, nil
}

func (r *Replayer) Close() {
	r.transport.CloseIdleConnections()
}

func isSafe(method string) bool {
	switch strings.ToUpper(method) {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	return false
}

func (r *Replayer) Skip(c storage.Capture) string {
	if !r.opts.AllowUnsafe && !isSafe(c.Method) {
		return "mutating method requires explicit opt-in"
	}
	if c.RequestTruncated {
		return "request body was truncated at capture time"
	}
	if c.ResponseTruncated {
		return "response body was truncated at capture time"
	}
	return ""
}

func (r *Replayer) skipHeader(name string, values []string) bool {
	if _, ok := strippedHeaders[strings.ToLower(name)]; ok {
		return true
	}
	for _, v := range values {
		if strings.Contains(v, redaction.Mask) {
			return true
		}
	}
	return false
}

func (r *Replayer) buildRequest(ctx context.Context, c storage.Capture) (*http.Request, error) {
	path := c.Path
	if path == "" {
		path = "/"
	}
	target := r.base.String() + path
	if c.Query != "" {
		resolvedQuery, err := redaction.ResolvePlaceholders([]byte(c.Query), r.opts.SecretLookup)
		if err != nil {
			return nil, fmt.Errorf("resolve replay query: %w", err)
		}
		target += "?" + string(resolvedQuery)
	}
	var body io.Reader
	if len(c.RequestBody) > 0 {
		resolvedBody, err := redaction.ResolvePlaceholders(c.RequestBody, r.opts.SecretLookup)
		if err != nil {
			return nil, fmt.Errorf("resolve replay body: %w", err)
		}
		body = bytes.NewReader(resolvedBody)
	}
	req, err := http.NewRequestWithContext(ctx, c.Method, target, body)
	if err != nil {
		return nil, err
	}
	for name, values := range c.RequestHeaders {
		if r.skipHeader(name, values) {
			continue
		}
		for _, v := range values {
			resolved, err := redaction.ResolvePlaceholders([]byte(v), r.opts.SecretLookup)
			if err != nil {
				return nil, fmt.Errorf("resolve replay header %s: %w", name, err)
			}
			req.Header.Add(name, string(resolved))
		}
	}
	for name, values := range r.opts.Headers {
		req.Header.Del(name)
		for _, v := range values {
			req.Header.Add(name, v)
		}
	}
	req.Header.Set(ReplayHeader, strconv.FormatInt(c.ID, 10))
	return req, nil
}

func (r *Replayer) Do(ctx context.Context, c storage.Capture) storage.Result {
	res := storage.Result{
		CaptureID:       c.ID,
		Method:          c.Method,
		Path:            c.Path,
		BaselineStatus:  c.Status,
		BaselineLatency: c.Latency,
		CreatedAt:       time.Now(),
	}
	ctx, cancel := context.WithTimeout(ctx, r.opts.Timeout)
	defer cancel()
	req, err := r.buildRequest(ctx, c)
	if err != nil {
		res.Error = fmt.Sprintf("build request: %v", err)
		return res
	}
	start := time.Now()
	resp, err := r.client.Do(req)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	res.CandidateStatus = resp.StatusCode
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, r.opts.MaxBodyBytes+1))
	latency := time.Since(start)
	res.CandidateLatency = latency
	if err != nil {
		res.Error = fmt.Sprintf("read response: %v", err)
		return res
	}
	if int64(len(body)) > r.opts.MaxBodyBytes {
		res.Error = fmt.Sprintf("response body exceeds %d bytes", r.opts.MaxBodyBytes)
		return res
	}
	candidate := compare.Response{
		Status:  resp.StatusCode,
		Header:  r.opts.Redactor.Headers(resp.Header),
		Body:    r.opts.Redactor.Body(resp.Header.Get("Content-Type"), body),
		Latency: latency,
	}
	baseline := compare.Response{
		Status:        c.Status,
		Header:        c.ResponseHeaders,
		Body:          c.ResponseBody,
		BodyTruncated: c.ResponseTruncated,
		Latency:       c.Latency,
	}
	res.Diff = compare.Compare(baseline, candidate, r.opts.Compare)
	return res
}

func (r *Replayer) Run(ctx context.Context, captures []storage.Capture, progress func(done, total int)) Outcome {
	var todo []int
	skipped := 0
	for i, c := range captures {
		if r.Skip(c) != "" {
			skipped++
			continue
		}
		todo = append(todo, i)
	}
	results := make([]storage.Result, len(todo))
	finished := make([]bool, len(todo))
	jobs := make(chan int)
	var wg sync.WaitGroup
	var progressMu sync.Mutex
	done := 0
	for w := 0; w < r.opts.Concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				res := r.Do(ctx, captures[todo[j]])
				if ctx.Err() != nil && res.Error != "" {
					continue
				}
				results[j] = res
				finished[j] = true
				if progress != nil {
					progressMu.Lock()
					done++
					progress(done, len(todo))
					progressMu.Unlock()
				}
			}
		}()
	}

	var tick <-chan time.Time
	if r.opts.Rate > 0 {
		interval := time.Duration(float64(time.Second) / r.opts.Rate)
		if interval < time.Microsecond {
			interval = time.Microsecond
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		tick = ticker.C
	}

dispatch:
	for j := range todo {
		if tick != nil {
			select {
			case <-tick:
			case <-ctx.Done():
				break dispatch
			}
		}
		select {
		case jobs <- j:
		case <-ctx.Done():
			break dispatch
		}
	}
	close(jobs)
	wg.Wait()

	out := Outcome{Skipped: skipped, Interrupted: ctx.Err() != nil}
	for j := range results {
		if finished[j] {
			out.Results = append(out.Results, results[j])
		}
	}
	return out
}

type Shadow struct {
	replayer *Replayer
	store    *storage.Store
	runID    int64
	agg      *report.Aggregator
}

func NewShadow(r *Replayer, store *storage.Store, runID int64, agg *report.Aggregator) *Shadow {
	return &Shadow{replayer: r, store: store, runID: runID, agg: agg}
}

func (s *Shadow) Observe(ctx context.Context, c storage.Capture) error {
	if s.replayer.Skip(c) != "" {
		s.agg.AddSkipped(1)
		return nil
	}
	res := s.replayer.Do(ctx, c)
	res.RunID = s.runID
	s.agg.Add(res)
	if _, err := s.store.SaveResult(ctx, &res); err != nil {
		return err
	}
	return nil
}
