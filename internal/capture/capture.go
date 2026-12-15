package capture

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kirbx01/spookwire/internal/redaction"
	"github.com/kirbx01/spookwire/internal/storage"
)

const EncodedPlaceholder = "[ENCODED BODY OMITTED]"

type Event struct {
	RequestID         string
	StartedAt         time.Time
	Method            string
	Host              string
	Path              string
	RawQuery          string
	RequestHeader     http.Header
	RequestBody       []byte
	RequestTruncated  bool
	Status            int
	ResponseHeader    http.Header
	ResponseBody      []byte
	ResponseTruncated bool
	Latency           time.Duration
	Err               string
}

type Shadow interface {
	Observe(ctx context.Context, c storage.Capture) error
}

type Stats struct {
	Received       uint64 `json:"received"`
	SampledOut     uint64 `json:"sampled_out"`
	Enqueued       uint64 `json:"enqueued"`
	Dropped        uint64 `json:"dropped"`
	Stored         uint64 `json:"stored"`
	StoreErrors    uint64 `json:"store_errors"`
	ShadowObserved uint64 `json:"shadow_observed"`
	ShadowErrors   uint64 `json:"shadow_errors"`
	QueueLength    int    `json:"queue_length"`
	QueueCapacity  int    `json:"queue_capacity"`
}

type Options struct {
	Store      *storage.Store
	Redactor   *redaction.Redactor
	SampleRate float64
	Workers    int
	QueueSize  int
	Shadow     Shadow
}

type Pipeline struct {
	opts   Options
	queue  chan Event
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	done   chan struct{}

	mu     sync.RWMutex
	closed bool
	once   sync.Once

	received       atomic.Uint64
	sampledOut     atomic.Uint64
	enqueued       atomic.Uint64
	dropped        atomic.Uint64
	stored         atomic.Uint64
	storeErrors    atomic.Uint64
	shadowObserved atomic.Uint64
	shadowErrors   atomic.Uint64
}

func New(opts Options) (*Pipeline, error) {
	if opts.Store == nil {
		return nil, errors.New("capture: store is required")
	}
	if opts.Redactor == nil {
		opts.Redactor = redaction.Default()
	}
	if opts.Workers < 1 {
		return nil, errors.New("capture: workers must be at least 1")
	}
	if opts.QueueSize < 1 {
		return nil, errors.New("capture: queue size must be at least 1")
	}
	if math.IsNaN(opts.SampleRate) || math.IsInf(opts.SampleRate, 0) || opts.SampleRate < 0 || opts.SampleRate > 1 {
		return nil, errors.New("capture: sample rate must be between 0 and 1")
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Pipeline{
		opts:   opts,
		queue:  make(chan Event, opts.QueueSize),
		ctx:    ctx,
		cancel: cancel,
		done:   make(chan struct{}),
	}, nil
}

func (p *Pipeline) Start() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	p.once.Do(func() {
		for i := 0; i < p.opts.Workers; i++ {
			p.wg.Add(1)
			go p.worker()
		}
	})
}

func (p *Pipeline) sampled() bool {
	switch {
	case p.opts.SampleRate >= 1:
		return true
	case p.opts.SampleRate <= 0:
		return false
	}
	return rand.Float64() < p.opts.SampleRate
}

func (p *Pipeline) Submit(ev Event) bool {
	p.received.Add(1)
	if !p.sampled() {
		p.sampledOut.Add(1)
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.closed {
		p.dropped.Add(1)
		return false
	}
	select {
	case p.queue <- ev:
		p.enqueued.Add(1)
		return true
	default:
		p.dropped.Add(1)
		return false
	}
}

// Close stops submissions and drains queued events until ctx is canceled. On
// cancellation it cancels in-flight work and returns without waiting forever;
// workers and observers must honor their context to terminate promptly.
func (p *Pipeline) Close(ctx context.Context) error {
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		close(p.queue)
		go func() {
			p.wg.Wait()
			close(p.done)
		}()
	}
	p.mu.Unlock()

	select {
	case <-p.done:
		p.cancel()
		return nil
	case <-ctx.Done():
		p.cancel()
		return fmt.Errorf("capture queue not fully drained: %w", ctx.Err())
	}
}

func (p *Pipeline) Stats() Stats {
	return Stats{
		Received:       p.received.Load(),
		SampledOut:     p.sampledOut.Load(),
		Enqueued:       p.enqueued.Load(),
		Dropped:        p.dropped.Load(),
		Stored:         p.stored.Load(),
		StoreErrors:    p.storeErrors.Load(),
		ShadowObserved: p.shadowObserved.Load(),
		ShadowErrors:   p.shadowErrors.Load(),
		QueueLength:    len(p.queue),
		QueueCapacity:  cap(p.queue),
	}
}

func (p *Pipeline) worker() {
	defer p.wg.Done()
	for ev := range p.queue {
		p.process(ev)
	}
}

func (p *Pipeline) process(ev Event) {
	c := p.build(ev)
	if _, err := p.opts.Store.SaveCapture(p.ctx, &c); err != nil {
		p.storeErrors.Add(1)
		return
	}
	p.stored.Add(1)
	if p.opts.Shadow == nil {
		return
	}
	p.shadowObserved.Add(1)
	if err := p.opts.Shadow.Observe(p.ctx, c); err != nil {
		p.shadowErrors.Add(1)
	}
}

func (p *Pipeline) build(ev Event) storage.Capture {
	r := p.opts.Redactor
	return storage.Capture{
		RequestID:         ev.RequestID,
		CapturedAt:        ev.StartedAt,
		Method:            ev.Method,
		Host:              ev.Host,
		Path:              ev.Path,
		Query:             r.PlaceholderQuery(ev.RawQuery),
		RequestHeaders:    r.PlaceholderHeaders(ev.RequestHeader),
		RequestBody:       p.sanitizeRequestBody(ev.RequestHeader, ev.RequestBody),
		RequestTruncated:  ev.RequestTruncated,
		Status:            ev.Status,
		ResponseHeaders:   r.Headers(ev.ResponseHeader),
		ResponseBody:      p.sanitizeBody(ev.ResponseHeader, ev.ResponseBody),
		ResponseTruncated: ev.ResponseTruncated,
		Latency:           ev.Latency,
		Error:             ev.Err,
	}
}

func (p *Pipeline) sanitizeRequestBody(h http.Header, body []byte) []byte {
	if len(body) == 0 {
		return nil
	}
	encoding := strings.ToLower(strings.TrimSpace(h.Get("Content-Encoding")))
	if encoding != "" && encoding != "identity" {
		return []byte(EncodedPlaceholder)
	}
	return p.opts.Redactor.PlaceholderBody(h.Get("Content-Type"), body)
}

func (p *Pipeline) sanitizeBody(h http.Header, body []byte) []byte {
	if len(body) == 0 {
		return nil
	}
	encoding := strings.ToLower(strings.TrimSpace(h.Get("Content-Encoding")))
	if encoding != "" && encoding != "identity" {
		return []byte(EncodedPlaceholder)
	}
	return p.opts.Redactor.Body(h.Get("Content-Type"), body)
}
