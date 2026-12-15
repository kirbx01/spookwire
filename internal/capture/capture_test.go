package capture_test

import (
	"context"
	"errors"
	"math"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kirbx01/spookwire/internal/capture"
	"github.com/kirbx01/spookwire/internal/redaction"
	"github.com/kirbx01/spookwire/internal/storage"
)

func openStore(t *testing.T) *storage.Store {
	t.Helper()
	s, err := storage.Open(filepath.Join(t.TempDir(), "gw.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func event(path string) capture.Event {
	return capture.Event{
		RequestID:      "rid-" + path,
		StartedAt:      time.Now(),
		Method:         "GET",
		Host:           "api.test",
		Path:           path,
		RequestHeader:  http.Header{"Accept": {"application/json"}},
		Status:         200,
		ResponseHeader: http.Header{"Content-Type": {"application/json"}},
		ResponseBody:   []byte(`{"ok":true}`),
		Latency:        time.Millisecond,
	}
}

func closeWithin(t *testing.T, p *capture.Pipeline, d time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	if err := p.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func TestPipelinePersistsRedactedCapture(t *testing.T) {
	store := openStore(t)
	p, err := capture.New(capture.Options{Store: store, Redactor: redaction.Default(), SampleRate: 1, Workers: 2, QueueSize: 16})
	if err != nil {
		t.Fatal(err)
	}
	p.Start()

	ev := event("/login")
	ev.Method = "POST"
	ev.RawQuery = "token=qs-secret&page=1"
	ev.RequestHeader = http.Header{
		"Authorization": {"Bearer top-secret"},
		"Cookie":        {"session=abc"},
		"Content-Type":  {"application/json"},
	}
	ev.RequestBody = []byte(`{"user":"ada","password":"hunter2"}`)
	ev.ResponseHeader = http.Header{"Content-Type": {"application/json"}, "Set-Cookie": {"sid=zzz"}}
	ev.ResponseBody = []byte(`{"access_token":"jwt-secret","name":"ada"}`)
	if !p.Submit(ev) {
		t.Fatal("submit rejected")
	}
	closeWithin(t, p, 5*time.Second)

	got, err := store.ListCaptures(context.Background(), storage.Filter{Bodies: true})
	if err != nil || len(got) != 1 {
		t.Fatalf("captures = %v, %v", got, err)
	}
	c := got[0]
	dump := c.Query + string(c.RequestBody) + string(c.ResponseBody)
	for _, values := range []http.Header{c.RequestHeaders, c.ResponseHeaders} {
		for _, vs := range values {
			dump += strings.Join(vs, "")
		}
	}
	for _, secret := range []string{"top-secret", "session=abc", "hunter2", "jwt-secret", "qs-secret", "sid=zzz"} {
		if strings.Contains(dump, secret) {
			t.Fatalf("persisted capture still contains %q", secret)
		}
	}
	if !strings.Contains(string(c.RequestBody), `"user":"ada"`) || !strings.Contains(c.Query, "page=1") {
		t.Fatalf("non-sensitive data lost: %+v", c)
	}
	if c.RequestHeaders.Get("Authorization") != redaction.Placeholder("Authorization") {
		t.Fatalf("Authorization not placeholderized: %v", c.RequestHeaders)
	}
	if s := p.Stats(); s.Stored != 1 || s.Enqueued != 1 || s.Dropped != 0 {
		t.Fatalf("unexpected stats: %+v", s)
	}
}

func TestEncodedBodiesAreOmitted(t *testing.T) {
	store := openStore(t)
	p, err := capture.New(capture.Options{Store: store, SampleRate: 1, Workers: 1, QueueSize: 4})
	if err != nil {
		t.Fatal(err)
	}
	p.Start()
	ev := event("/gz")
	ev.ResponseHeader = http.Header{"Content-Encoding": {"gzip"}}
	ev.ResponseBody = []byte{0x1f, 0x8b, 0x08}
	p.Submit(ev)
	closeWithin(t, p, 5*time.Second)
	got, err := store.ListCaptures(context.Background(), storage.Filter{Bodies: true})
	if err != nil || len(got) != 1 || string(got[0].ResponseBody) != capture.EncodedPlaceholder {
		t.Fatalf("unexpected captures: %v %v", got, err)
	}
}

type blockingShadow struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	mu      sync.Mutex
	seen    int
}

func (b *blockingShadow) Observe(ctx context.Context, c storage.Capture) error {
	b.once.Do(func() { close(b.entered) })
	<-b.release
	b.mu.Lock()
	b.seen++
	b.mu.Unlock()
	return nil
}

func TestQueueOverflowDropsNewestAndCountsThem(t *testing.T) {
	store := openStore(t)
	shadow := &blockingShadow{entered: make(chan struct{}), release: make(chan struct{})}
	p, err := capture.New(capture.Options{Store: store, SampleRate: 1, Workers: 1, QueueSize: 1, Shadow: shadow})
	if err != nil {
		t.Fatal(err)
	}
	p.Start()

	if !p.Submit(event("/1")) {
		t.Fatal("first event rejected")
	}
	select {
	case <-shadow.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never picked up the first event")
	}
	if !p.Submit(event("/2")) {
		t.Fatal("second event should fit in the queue")
	}
	if p.Submit(event("/3")) || p.Submit(event("/4")) {
		t.Fatal("events beyond queue capacity must be dropped")
	}
	s := p.Stats()
	if s.Dropped != 2 || s.Enqueued != 2 || s.Received != 4 || s.QueueLength != 1 || s.QueueCapacity != 1 {
		t.Fatalf("unexpected stats: %+v", s)
	}

	close(shadow.release)
	closeWithin(t, p, 5*time.Second)

	s = p.Stats()
	if s.Stored != 2 || s.ShadowObserved != 2 {
		t.Fatalf("unexpected final stats: %+v", s)
	}
	n, err := store.CountCaptures(context.Background(), storage.Filter{})
	if err != nil || n != 2 {
		t.Fatalf("persisted = %d, %v", n, err)
	}
}

func TestSamplingZeroCapturesNothing(t *testing.T) {
	store := openStore(t)
	p, err := capture.New(capture.Options{Store: store, SampleRate: 0, Workers: 1, QueueSize: 4})
	if err != nil {
		t.Fatal(err)
	}
	p.Start()
	for i := 0; i < 20; i++ {
		if p.Submit(event("/x")) {
			t.Fatal("event accepted with sample rate 0")
		}
	}
	closeWithin(t, p, 5*time.Second)
	s := p.Stats()
	if s.SampledOut != 20 || s.Stored != 0 || s.Dropped != 0 {
		t.Fatalf("unexpected stats: %+v", s)
	}
}

func TestSamplingPartialRate(t *testing.T) {
	store := openStore(t)
	p, err := capture.New(capture.Options{Store: store, SampleRate: 0.5, Workers: 2, QueueSize: 2048})
	if err != nil {
		t.Fatal(err)
	}
	p.Start()
	const total = 1000
	for i := 0; i < total; i++ {
		p.Submit(event("/x"))
	}
	closeWithin(t, p, 10*time.Second)
	s := p.Stats()
	if s.Enqueued+s.SampledOut != total {
		t.Fatalf("accounting mismatch: %+v", s)
	}
	if s.Enqueued < 350 || s.Enqueued > 650 {
		t.Fatalf("sample rate 0.5 produced %d of %d events", s.Enqueued, total)
	}
}

func TestSubmitAfterCloseIsRejected(t *testing.T) {
	store := openStore(t)
	p, err := capture.New(capture.Options{Store: store, SampleRate: 1, Workers: 1, QueueSize: 4})
	if err != nil {
		t.Fatal(err)
	}
	p.Start()
	closeWithin(t, p, 5*time.Second)
	if p.Submit(event("/late")) {
		t.Fatal("submit after close must fail")
	}
	if p.Stats().Dropped != 1 {
		t.Fatal("late event must be counted as dropped")
	}
	closeWithin(t, p, time.Second)
}

func TestNewValidatesOptions(t *testing.T) {
	store := openStore(t)
	bad := []capture.Options{
		{Workers: 1, QueueSize: 1, SampleRate: 1},
		{Store: store, Workers: 0, QueueSize: 1, SampleRate: 1},
		{Store: store, Workers: 1, QueueSize: 0, SampleRate: 1},
		{Store: store, Workers: 1, QueueSize: 1, SampleRate: 1.5},
		{Store: store, Workers: 1, QueueSize: 1, SampleRate: math.NaN()},
		{Store: store, Workers: 1, QueueSize: 1, SampleRate: math.Inf(1)},
		{Store: store, Workers: 1, QueueSize: 1, SampleRate: math.Inf(-1)},
	}
	for i, opts := range bad {
		if _, err := capture.New(opts); err == nil {
			t.Fatalf("case %d: expected error", i)
		}
	}
}

func TestCaptureEventMetadataIsPreserved(t *testing.T) {
	store := openStore(t)
	p, err := capture.New(capture.Options{Store: store, SampleRate: 1, Workers: 1, QueueSize: 4})
	if err != nil {
		t.Fatal(err)
	}
	p.Start()
	ev := event("/metadata")
	ev.RawQuery = "page=2&sort=name"
	ev.RequestBody = []byte(`{"kind":"request"}`)
	ev.ResponseBody = []byte(`{"kind":"response"}`)
	ev.Status = http.StatusAccepted
	ev.Latency = 37 * time.Millisecond
	if !p.Submit(ev) {
		t.Fatal("submit rejected")
	}
	closeWithin(t, p, 5*time.Second)

	got, err := store.ListCaptures(context.Background(), storage.Filter{Bodies: true})
	if err != nil || len(got) != 1 {
		t.Fatalf("captures = %v, %v", got, err)
	}
	c := got[0]
	if c.RequestID != ev.RequestID || !c.CapturedAt.Equal(ev.StartedAt) || c.Method != ev.Method || c.Host != ev.Host || c.Path != ev.Path || c.Query != ev.RawQuery || c.Status != ev.Status || c.Latency != ev.Latency {
		t.Fatalf("capture metadata mismatch: got %+v want %+v", c, ev)
	}
	if string(c.RequestBody) != `{"kind":"request"}` || string(c.ResponseBody) != `{"kind":"response"}` {
		t.Fatalf("capture bodies = %q / %q", c.RequestBody, c.ResponseBody)
	}
}

func TestConcurrentSubmissionsAreAccounted(t *testing.T) {
	store := openStore(t)
	p, err := capture.New(capture.Options{Store: store, SampleRate: 1, Workers: 4, QueueSize: 64})
	if err != nil {
		t.Fatal(err)
	}
	p.Start()

	const submissions = 200
	var wg sync.WaitGroup
	accepted := make(chan bool, submissions)
	for i := 0; i < submissions; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			accepted <- p.Submit(event("/concurrent"))
		}()
	}
	wg.Wait()
	close(accepted)

	acceptedCount := 0
	for ok := range accepted {
		if ok {
			acceptedCount++
		}
	}
	closeWithin(t, p, 5*time.Second)

	s := p.Stats()
	if s.Received != submissions || s.Enqueued != uint64(acceptedCount) {
		t.Fatalf("unexpected concurrent accounting: %+v accepted=%d", s, acceptedCount)
	}
	if s.Dropped+s.Enqueued+s.SampledOut != submissions {
		t.Fatalf("accounting mismatch: %+v", s)
	}
}

func TestCloseTimeoutCancelsBlockedWorker(t *testing.T) {
	store := openStore(t)
	shadow := &blockingShadow{entered: make(chan struct{}), release: make(chan struct{})}
	p, err := capture.New(capture.Options{Store: store, SampleRate: 1, Workers: 1, QueueSize: 4, Shadow: shadow})
	if err != nil {
		t.Fatal(err)
	}
	p.Start()
	p.Submit(event("/blocked"))
	select {
	case <-shadow.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached shadow")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- p.Close(ctx) }()
	close(shadow.release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("close unexpectedly failed after worker release: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return")
	}
}

type contextAwareShadow struct {
	entered  chan struct{}
	canceled chan struct{}
}

type uncooperativeShadow struct {
	entered  chan struct{}
	release  chan struct{}
	finished chan struct{}
}

func (s *uncooperativeShadow) Observe(context.Context, storage.Capture) error {
	close(s.entered)
	<-s.release
	close(s.finished)
	return nil
}

func (s *contextAwareShadow) Observe(ctx context.Context, c storage.Capture) error {
	close(s.entered)
	<-ctx.Done()
	close(s.canceled)
	return ctx.Err()
}

func TestCloseDeadlinePropagatesCancellationToWorker(t *testing.T) {
	store := openStore(t)
	shadow := &contextAwareShadow{entered: make(chan struct{}), canceled: make(chan struct{})}
	p, err := capture.New(capture.Options{Store: store, SampleRate: 1, Workers: 1, QueueSize: 1, Shadow: shadow})
	if err != nil {
		t.Fatal(err)
	}
	p.Start()
	if !p.Submit(event("/cancel")) {
		t.Fatal("submission rejected")
	}
	<-shadow.entered

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := p.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close error = %v, want deadline exceeded", err)
	}
	select {
	case <-shadow.canceled:
	case <-time.After(time.Second):
		t.Fatal("worker context was not canceled")
	}
}

func TestCloseReturnsAtDeadlineWhenWorkerIgnoresCancellation(t *testing.T) {
	store := openStore(t)
	shadow := &uncooperativeShadow{entered: make(chan struct{}), release: make(chan struct{}), finished: make(chan struct{})}
	p, err := capture.New(capture.Options{Store: store, SampleRate: 1, Workers: 1, QueueSize: 1, Shadow: shadow})
	if err != nil {
		t.Fatal(err)
	}
	p.Start()
	if !p.Submit(event("/uncooperative")) {
		t.Fatal("submission rejected")
	}
	<-shadow.entered

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	closeDone := make(chan error, 1)
	go func() { closeDone <- p.Close(ctx) }()

	select {
	case err := <-closeDone:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Close error = %v, want deadline exceeded", err)
		}
	case <-time.After(250 * time.Millisecond):
		close(shadow.release)
		<-closeDone
		t.Fatal("Close did not return by its deadline for an uncooperative worker")
	}
	close(shadow.release)
	<-shadow.finished
}

func TestConcurrentCloseCallsWaitForShutdownOrTheirDeadline(t *testing.T) {
	store := openStore(t)
	shadow := &uncooperativeShadow{entered: make(chan struct{}), release: make(chan struct{}), finished: make(chan struct{})}
	p, err := capture.New(capture.Options{Store: store, SampleRate: 1, Workers: 1, QueueSize: 1, Shadow: shadow})
	if err != nil {
		t.Fatal(err)
	}
	p.Start()
	if !p.Submit(event("/concurrent-close")) {
		t.Fatal("submission rejected")
	}
	<-shadow.entered

	start := make(chan struct{})
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
			defer cancel()
			<-start
			results <- p.Close(ctx)
		}()
	}
	close(start)
	for i := 0; i < 2; i++ {
		if err := <-results; !errors.Is(err, context.DeadlineExceeded) {
			close(shadow.release)
			<-shadow.finished
			t.Fatalf("Close caller %d returned %v, want deadline exceeded", i, err)
		}
	}
	close(shadow.release)
	<-shadow.finished
}

func TestCloseDrainsQueuedEvents(t *testing.T) {
	store := openStore(t)
	p, err := capture.New(capture.Options{Store: store, SampleRate: 1, Workers: 2, QueueSize: 8})
	if err != nil {
		t.Fatal(err)
	}
	p.Start()
	for i := 0; i < 8; i++ {
		if !p.Submit(event("/drain")) {
			t.Fatalf("submission %d rejected", i)
		}
	}
	closeWithin(t, p, 5*time.Second)
	if s := p.Stats(); s.Stored != 8 || s.QueueLength != 0 {
		t.Fatalf("queued events were not drained: %+v", s)
	}
}

func TestConcurrentSubmissionsDuringCloseAreAccountedAndDrained(t *testing.T) {
	store := openStore(t)
	const submissions = 128
	p, err := capture.New(capture.Options{Store: store, SampleRate: 1, Workers: 4, QueueSize: submissions})
	if err != nil {
		t.Fatal(err)
	}
	p.Start()
	start := make(chan struct{})
	var producers sync.WaitGroup
	for i := 0; i < submissions; i++ {
		producers.Add(1)
		go func() {
			defer producers.Done()
			<-start
			p.Submit(event("/close-race"))
		}()
	}
	closeResult := make(chan error, 1)
	go func() {
		<-start
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		closeResult <- p.Close(ctx)
	}()
	close(start)
	producers.Wait()
	if err := <-closeResult; err != nil {
		t.Fatalf("close: %v", err)
	}

	s := p.Stats()
	if s.Received != submissions || s.Enqueued+s.Dropped+s.SampledOut != submissions {
		t.Fatalf("submission accounting mismatch: %+v", s)
	}
	if s.Stored != s.Enqueued || s.QueueLength != 0 {
		t.Fatalf("accepted submissions were not drained: %+v", s)
	}
}

func TestRepeatedCloseIsIdempotent(t *testing.T) {
	store := openStore(t)
	p, err := capture.New(capture.Options{Store: store, SampleRate: 1, Workers: 1, QueueSize: 4})
	if err != nil {
		t.Fatal(err)
	}
	p.Start()
	closeWithin(t, p, 5*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := p.Close(ctx); err != nil {
		t.Fatalf("second close failed: %v", err)
	}
}

type alternatingShadow struct {
	calls int
}

func (s *alternatingShadow) Observe(context.Context, storage.Capture) error {
	s.calls++
	if s.calls == 1 {
		return errors.New("first shadow unavailable")
	}
	return nil
}

func TestShadowFailureDoesNotStopFollowingCaptures(t *testing.T) {
	store := openStore(t)
	shadow := &alternatingShadow{}
	p, err := capture.New(capture.Options{
		Store: store, SampleRate: 1, Workers: 1, QueueSize: 8, Shadow: shadow,
	})
	if err != nil {
		t.Fatal(err)
	}
	p.Start()
	if !p.Submit(event("one")) || !p.Submit(event("two")) {
		t.Fatal("capture submission failed")
	}
	closeWithin(t, p, time.Second)

	stats := p.Stats()
	if stats.Stored != 2 || stats.ShadowObserved != 2 || stats.ShadowErrors != 1 {
		t.Fatalf("unexpected stats after shadow failure: %+v", stats)
	}
	captures, err := store.ListCaptures(context.Background(), storage.Filter{})
	if err != nil || len(captures) != 2 {
		t.Fatalf("captures=%d err=%v", len(captures), err)
	}
}

func TestCloseBeforeStartIsSafe(t *testing.T) {
	store := openStore(t)
	p, err := capture.New(capture.Options{Store: store, SampleRate: 1, Workers: 1, QueueSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	closeWithin(t, p, time.Second)
	if p.Submit(event("late")) {
		t.Fatal("submission succeeded after close")
	}
	p.Start()
	closeWithin(t, p, time.Second)
}
