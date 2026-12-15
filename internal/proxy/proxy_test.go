package proxy_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kirbx01/spookwire/internal/capture"
	"github.com/kirbx01/spookwire/internal/proxy"
	"github.com/kirbx01/spookwire/internal/storage"
)

type recordingSink struct {
	mu     sync.Mutex
	events []capture.Event
}

type failingSink struct{}

func (failingSink) Submit(capture.Event) bool { return false }

type blockedFailingShadow struct {
	entered chan struct{}
	release chan struct{}
}

func (s *blockedFailingShadow) Observe(ctx context.Context, c storage.Capture) error {
	close(s.entered)
	select {
	case <-s.release:
		return fmt.Errorf("shadow unavailable")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *recordingSink) Submit(ev capture.Event) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, ev)
	return true
}

func (s *recordingSink) all() []capture.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]capture.Event(nil), s.events...)
}

func newHandler(t *testing.T, upstream string, sink proxy.Sink, mod func(*proxy.Options)) *proxy.Handler {
	t.Helper()
	u, err := url.Parse(upstream)
	if err != nil {
		t.Fatal(err)
	}
	opts := proxy.Options{
		Upstream:        u,
		Sink:            sink,
		MaxRequestBytes: 1 << 20,
		MaxCaptureBytes: 1 << 20,
		UpstreamTimeout: 5 * time.Second,
	}
	if mod != nil {
		mod(&opts)
	}
	h, err := proxy.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func newProxyServer(t *testing.T, upstream string, sink proxy.Sink, mod func(*proxy.Options)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(newHandler(t, upstream, sink, mod))
	t.Cleanup(srv.Close)
	return srv
}

func TestForwardsRequestAndResponse(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("X-Upstream", "yes")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"method":%q,"path":%q,"query":%q,"header":%q,"body":%q,"request_id":%q}`,
			r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("X-Test"), string(body), r.Header.Get("X-Request-Id"))
	}))
	defer upstream.Close()
	sink := &recordingSink{}
	px := newProxyServer(t, upstream.URL, sink, nil)

	req, _ := http.NewRequest(http.MethodPost, px.URL+"/things/7?x=1&y=2", strings.NewReader("payload"))
	req.Header.Set("X-Test", "abc")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusCreated || resp.Header.Get("X-Upstream") != "yes" {
		t.Fatalf("unexpected response: %d %v", resp.StatusCode, resp.Header)
	}
	id := resp.Header.Get("X-Request-Id")
	if id == "" {
		t.Fatal("response is missing X-Request-Id")
	}
	want := fmt.Sprintf(`{"method":"POST","path":"/things/7","query":"x=1&y=2","header":"abc","body":"payload","request_id":%q}`, id)
	if string(body) != want {
		t.Fatalf("body = %s, want %s", body, want)
	}

	events := sink.all()
	if len(events) != 1 {
		t.Fatalf("events = %d, want 1", len(events))
	}
	ev := events[0]
	if ev.Method != "POST" || ev.Path != "/things/7" || ev.RawQuery != "x=1&y=2" || ev.Status != http.StatusCreated {
		t.Fatalf("unexpected event: %+v", ev)
	}
	if ev.RequestID != id || string(ev.RequestBody) != "payload" || string(ev.ResponseBody) != want {
		t.Fatalf("unexpected event payloads: %+v", ev)
	}
	if ev.RequestHeader.Get("X-Test") != "abc" || ev.ResponseHeader.Get("X-Upstream") != "yes" {
		t.Fatalf("unexpected event headers: %+v", ev)
	}
	if ev.Latency <= 0 || ev.Err != "" {
		t.Fatalf("unexpected latency/error: %+v", ev)
	}
}

func TestHonoursValidIncomingRequestID(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.Header.Get("X-Request-Id"))
	}))
	defer upstream.Close()
	px := newProxyServer(t, upstream.URL, &recordingSink{}, nil)

	req, _ := http.NewRequest(http.MethodGet, px.URL+"/", nil)
	req.Header.Set("X-Request-Id", "client-123")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "client-123" || resp.Header.Get("X-Request-Id") != "client-123" {
		t.Fatalf("request id not propagated: body=%q header=%q", body, resp.Header.Get("X-Request-Id"))
	}
}

func TestReplacesInvalidIncomingRequestID(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.Header.Get(proxy.RequestIDHeader))
	}))
	defer upstream.Close()
	px := newProxyServer(t, upstream.URL, &recordingSink{}, nil)

	req, _ := http.NewRequest(http.MethodGet, px.URL+"/", nil)
	req.Header.Set(proxy.RequestIDHeader, "bad id with spaces")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) == "bad id with spaces" || string(body) == "" {
		t.Fatalf("invalid request ID was accepted: %q", body)
	}
	if resp.Header.Get(proxy.RequestIDHeader) != string(body) {
		t.Fatal("generated request ID was not returned in the response")
	}
}

func TestConcurrentRequests(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(5 * time.Millisecond)
		fmt.Fprintf(w, "echo:%s", r.URL.Query().Get("i"))
	}))
	defer upstream.Close()
	sink := &recordingSink{}
	px := newProxyServer(t, upstream.URL, sink, nil)

	const n = 64
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp, err := http.Get(fmt.Sprintf("%s/c?i=%d", px.URL, i))
			if err != nil {
				errs <- err
				return
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			if want := fmt.Sprintf("echo:%d", i); string(body) != want {
				errs <- fmt.Errorf("got %q, want %q", body, want)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	events := sink.all()
	if len(events) != n {
		t.Fatalf("events = %d, want %d", len(events), n)
	}
	ids := make(map[string]struct{}, n)
	for _, ev := range events {
		ids[ev.RequestID] = struct{}{}
	}
	if len(ids) != n {
		t.Fatalf("request ids are not unique: %d distinct of %d", len(ids), n)
	}
}

func TestUpstreamTimeoutReturnsGatewayTimeout(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	}))
	defer upstream.Close()
	sink := &recordingSink{}
	px := newProxyServer(t, upstream.URL, sink, func(o *proxy.Options) { o.UpstreamTimeout = 100 * time.Millisecond })

	start := time.Now()
	resp, err := http.Get(px.URL + "/slow")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504", resp.StatusCode)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("timeout took %s", time.Since(start))
	}
	events := sink.all()
	if len(events) != 1 || events[0].Status != http.StatusGatewayTimeout || events[0].Err == "" {
		t.Fatalf("unexpected events: %+v", events)
	}
}

func TestUnreachableUpstreamReturnsBadGateway(t *testing.T) {
	upstream := httptest.NewServer(http.NotFoundHandler())
	addr := upstream.URL
	upstream.Close()
	sink := &recordingSink{}
	px := newProxyServer(t, addr, sink, nil)

	resp, err := http.Get(px.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
	if events := sink.all(); len(events) != 1 || events[0].Err == "" {
		t.Fatalf("unexpected events: %+v", events)
	}
}

func TestRequestBodyLimit(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
	}))
	defer upstream.Close()
	sink := &recordingSink{}
	px := newProxyServer(t, upstream.URL, sink, func(o *proxy.Options) { o.MaxRequestBytes = 16 })

	resp, err := http.Post(px.URL+"/upload", "text/plain", strings.NewReader(strings.Repeat("x", 100)))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", resp.StatusCode)
	}
	if hits.Load() != 0 {
		t.Fatal("oversized request must not reach the upstream")
	}
	if events := sink.all(); len(events) != 1 || events[0].Status != http.StatusRequestEntityTooLarge {
		t.Fatalf("unexpected events: %+v", events)
	}
}

func TestRequestBodyLimitBoundary(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
	defer upstream.Close()
	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	h, err := proxy.New(proxy.Options{
		Upstream: u, Sink: &recordingSink{}, MaxRequestBytes: 8,
		MaxCaptureBytes: 8, UpstreamTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(h)
	defer server.Close()

	resp, err := http.Post(server.URL, "application/octet-stream", strings.NewReader("12345678"))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("exact boundary status=%d", resp.StatusCode)
	}

	resp, err = http.Post(server.URL, "application/octet-stream", strings.NewReader("123456789"))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("over-limit status=%d", resp.StatusCode)
	}
}

func TestStreamingRequestBodyLimit(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
	}))
	defer upstream.Close()
	px := newProxyServer(t, upstream.URL, &recordingSink{}, func(o *proxy.Options) { o.MaxRequestBytes = 16 })

	req, _ := http.NewRequest(http.MethodPost, px.URL+"/stream", io.NopCloser(strings.NewReader(strings.Repeat("z", 100))))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", resp.StatusCode)
	}
	if hits.Load() != 0 {
		t.Fatal("stream exceeding the body limit reached the upstream")
	}
}

func TestCaptureTruncationDoesNotAffectClient(t *testing.T) {
	payload := strings.Repeat("abcdefghij", 100)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		fmt.Fprint(w, payload)
	}))
	defer upstream.Close()
	sink := &recordingSink{}
	px := newProxyServer(t, upstream.URL, sink, func(o *proxy.Options) { o.MaxCaptureBytes = 32 })

	resp, err := http.Post(px.URL+"/big", "text/plain", strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != payload {
		t.Fatalf("client received %d bytes, want %d", len(body), len(payload))
	}
	events := sink.all()
	if len(events) != 1 {
		t.Fatalf("events = %d", len(events))
	}
	ev := events[0]
	if len(ev.ResponseBody) != 32 || !ev.ResponseTruncated || len(ev.RequestBody) != 32 || !ev.RequestTruncated {
		t.Fatalf("unexpected truncation: req=%d/%v resp=%d/%v", len(ev.RequestBody), ev.RequestTruncated, len(ev.ResponseBody), ev.ResponseTruncated)
	}
}

func TestCaptureFailureDoesNotChangeLiveResponse(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Upstream", "preserved")
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, "upstream-body")
	}))
	defer upstream.Close()
	px := newProxyServer(t, upstream.URL, failingSink{}, nil)
	defer px.Close()

	resp, err := http.Get(px.URL + "/capture-failure")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusAccepted || resp.Header.Get("X-Upstream") != "preserved" || string(body) != "upstream-body" {
		t.Fatalf("live response changed after capture rejection: status=%d header=%q body=%q", resp.StatusCode, resp.Header.Get("X-Upstream"), body)
	}
}

func TestBlockedShadowDoesNotDelayLiveResponse(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Upstream", "preserved")
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, "upstream-body")
	}))
	defer upstream.Close()
	store, err := storage.Open(filepath.Join(t.TempDir(), "shadow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	shadow := &blockedFailingShadow{entered: make(chan struct{}), release: make(chan struct{})}
	pipeline, err := capture.New(capture.Options{Store: store, SampleRate: 1, Workers: 1, QueueSize: 4, Shadow: shadow})
	if err != nil {
		t.Fatal(err)
	}
	pipeline.Start()
	var releaseOnce sync.Once
	releaseShadow := func() { releaseOnce.Do(func() { close(shadow.release) }) }
	defer func() {
		releaseShadow()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = pipeline.Close(ctx)
	}()
	px := newProxyServer(t, upstream.URL, pipeline, nil)
	defer px.Close()

	type response struct {
		status int
		header string
		body   string
		err    error
	}
	responseCh := make(chan response, 1)
	go func() {
		resp, err := http.Get(px.URL + "/slow-shadow")
		if err != nil {
			responseCh <- response{err: err}
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		responseCh <- response{status: resp.StatusCode, header: resp.Header.Get("X-Upstream"), body: string(body), err: err}
	}()

	select {
	case <-shadow.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("shadow worker did not start")
	}
	select {
	case got := <-responseCh:
		if got.err != nil || got.status != http.StatusAccepted || got.header != "preserved" || got.body != "upstream-body" {
			t.Fatalf("live response changed: status=%d header=%q body=%q err=%v", got.status, got.header, got.body, got.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked shadow delayed the live response")
	}

	releaseShadow()
	closeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := pipeline.Close(closeCtx); err != nil {
		t.Fatal(err)
	}
	if stats := pipeline.Stats(); stats.ShadowErrors != 1 || stats.Stored != 1 {
		t.Fatalf("shadow failure was not observable: %+v", stats)
	}
}

func TestGracefulShutdownCompletesInFlightRequests(t *testing.T) {
	started := make(chan struct{})
	var once sync.Once
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(started) })
		time.Sleep(300 * time.Millisecond)
		fmt.Fprint(w, "finished")
	}))
	defer upstream.Close()

	handler := newHandler(t, upstream.URL, &recordingSink{}, nil)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	served := make(chan error, 1)
	go func() { served <- proxy.Serve(ctx, srv, ln, 5*time.Second) }()

	type result struct {
		status int
		body   string
		err    error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String() + "/slow")
		if err != nil {
			done <- result{err: err}
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		done <- result{status: resp.StatusCode, body: string(b)}
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("request never reached upstream")
	}
	cancel()

	select {
	case res := <-done:
		if res.err != nil || res.status != http.StatusOK || res.body != "finished" {
			t.Fatalf("in-flight request was not completed: %+v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight request did not complete")
	}
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("serve returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return after shutdown")
	}
	if conn, err := net.DialTimeout("tcp", ln.Addr().String(), 500*time.Millisecond); err == nil {
		conn.Close()
		t.Fatal("listener still accepting connections after shutdown")
	}
}

type fakePinger struct{ err error }

func (f fakePinger) Ping(context.Context) error { return f.err }

type fakeStats struct{}

func (fakeStats) Stats() capture.Stats { return capture.Stats{Received: 5, Dropped: 2} }

func TestAdminHealthAndMetrics(t *testing.T) {
	healthy := httptest.NewServer(proxy.NewAdmin(proxy.AdminOptions{Pinger: fakePinger{}, Stats: fakeStats{}, Started: time.Now()}))
	defer healthy.Close()
	resp, err := http.Get(healthy.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz = %d", resp.StatusCode)
	}

	resp, err = http.Get(healthy.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), `"received":5`) || !strings.Contains(string(body), `"dropped":2`) {
		t.Fatalf("unexpected metrics: %s", body)
	}

	broken := httptest.NewServer(proxy.NewAdmin(proxy.AdminOptions{Pinger: fakePinger{err: fmt.Errorf("db down")}, Started: time.Now()}))
	defer broken.Close()
	resp, err = http.Get(broken.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("healthz with failing store = %d, want 503", resp.StatusCode)
	}
}

func TestForwardsStatusHeaderAndBody(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Proxy-Test", "forwarded")
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusConflict)
		fmt.Fprint(w, "upstream-response")
	}))
	defer upstream.Close()
	px := newProxyServer(t, upstream.URL, &recordingSink{}, nil)

	resp, err := http.Get(px.URL + "/status")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusConflict || resp.Header.Get("X-Proxy-Test") != "forwarded" || string(body) != "upstream-response" {
		t.Fatalf("unexpected forwarded response: status=%d header=%q body=%q", resp.StatusCode, resp.Header.Get("X-Proxy-Test"), body)
	}
}

func TestListenerPairSupportsDynamicPorts(t *testing.T) {
	pair, err := proxy.Listen("127.0.0.1:0", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pair.Close()
	if pair.Proxy.Addr().(*net.TCPAddr).Port == 0 || pair.Admin.Addr().(*net.TCPAddr).Port == 0 {
		t.Fatal("dynamic listener did not publish its allocated port")
	}
	if pair.Proxy.Addr().String() == pair.Admin.Addr().String() {
		t.Fatal("proxy and admin listeners allocated the same address")
	}
}

func TestListenerPairCleansProxyOnAdminConflict(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()

	pair, err := proxy.Listen("127.0.0.1:0", occupied.Addr().String())
	if err == nil {
		if pair != nil {
			pair.Close()
		}
		t.Fatal("expected admin listener conflict")
	}

	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	probe.Close()
}

func TestStreamingResponseIsForwardedIncrementally(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "first")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		close(started)
		<-release
		fmt.Fprint(w, "-second")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	defer upstream.Close()
	px := newProxyServer(t, upstream.URL, &recordingSink{}, nil)
	defer px.Close()

	resp, err := http.Get(px.URL + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	buf := make([]byte, 5)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("stream did not start")
	}
	n, err := io.ReadFull(resp.Body, buf)
	if err != nil || n != 5 || string(buf) != "first" {
		t.Fatalf("first increment = %q, %v", buf, err)
	}
	close(release)
	rest, err := io.ReadAll(resp.Body)
	if err != nil || string(rest) != "-second" {
		t.Fatalf("remaining stream = %q, %v", rest, err)
	}
}

func TestWebSocketUpgradeIsExplicitlyUnsupported(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("WebSocket upgrade reached upstream")
	}))
	defer upstream.Close()
	px := newProxyServer(t, upstream.URL, &recordingSink{}, nil)
	defer px.Close()
	req, _ := http.NewRequest(http.MethodGet, px.URL+"/ws", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	req.Header.Set("Sec-WebSocket-Version", "13")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusNotImplemented || !strings.Contains(string(body), "not supported") {
		t.Fatalf("upgrade response = %d %q", resp.StatusCode, body)
	}
}
