package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/kirbx01/spookwire/internal/capture"
)

const RequestIDHeader = "X-Request-Id"

type Sink interface {
	Submit(capture.Event) bool
}

type Options struct {
	Upstream        *url.URL
	Sink            Sink
	MaxRequestBytes int64
	MaxCaptureBytes int64
	UpstreamTimeout time.Duration
	Transport       http.RoundTripper
}

type Handler struct {
	opts Options
	rp   *httputil.ReverseProxy
}

type errorKey struct{}

type errorHolder struct {
	err error
}

func newTransport(timeout time.Duration) *http.Transport {
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: timeout,
	}
}

func New(opts Options) (*Handler, error) {
	if opts.Upstream == nil {
		return nil, errors.New("proxy: upstream is required")
	}
	if opts.Sink == nil {
		return nil, errors.New("proxy: sink is required")
	}
	if opts.MaxRequestBytes < 1 {
		opts.MaxRequestBytes = 10 << 20
	}
	if opts.MaxCaptureBytes < 1 {
		opts.MaxCaptureBytes = 1 << 20
	}
	if opts.UpstreamTimeout <= 0 {
		opts.UpstreamTimeout = 30 * time.Second
	}
	if opts.Transport == nil {
		opts.Transport = newTransport(opts.UpstreamTimeout)
	}
	h := &Handler{opts: opts}
	h.rp = &httputil.ReverseProxy{
		Rewrite:        h.rewrite,
		Transport:      opts.Transport,
		ModifyResponse: h.modifyResponse,
		ErrorHandler:   h.handleError,
	}
	return h, nil
}

func (h *Handler) rewrite(pr *httputil.ProxyRequest) {
	pr.SetURL(h.opts.Upstream)
	pr.SetXForwarded()
	pr.Out.Header.Del("Accept-Encoding")
}

func (h *Handler) modifyResponse(resp *http.Response) error {
	resp.Header.Set(RequestIDHeader, resp.Request.Header.Get(RequestIDHeader))
	return nil
}

func (h *Handler) handleError(w http.ResponseWriter, r *http.Request, err error) {
	if holder, ok := r.Context().Value(errorKey{}).(*errorHolder); ok {
		holder.err = err
	}
	status := http.StatusBadGateway
	var tooLarge *http.MaxBytesError
	var netErr net.Error
	switch {
	case errors.As(err, &tooLarge):
		status = http.StatusRequestEntityTooLarge
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		status = http.StatusGatewayTimeout
	case errors.Is(err, context.Canceled):
		status = 499
	}
	w.Header().Set(RequestIDHeader, r.Header.Get(RequestIDHeader))
	http.Error(w, http.StatusText(status), status)
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") || r.Header.Get("Sec-WebSocket-Key") != "" {
		http.Error(w, "WebSocket upgrades are not supported", http.StatusNotImplemented)
		return
	}
	start := time.Now()
	id := requestID(r)
	r.Header.Set(RequestIDHeader, id)

	holder := &errorHolder{}
	ctx, cancel := context.WithTimeout(context.WithValue(r.Context(), errorKey{}, holder), h.opts.UpstreamTimeout)
	defer cancel()
	r = r.WithContext(ctx)

	requestHeader := r.Header.Clone()
	reqBuf := &limitedBuffer{max: h.opts.MaxCaptureBytes}
	rec := &recorder{ResponseWriter: w, buf: &limitedBuffer{max: h.opts.MaxCaptureBytes}}

	defer func() {
		status := rec.status
		if status == 0 {
			status = http.StatusOK
		}
		reqBody, reqTruncated := reqBuf.snapshot()
		respBody, respTruncated := rec.buf.snapshot()
		ev := capture.Event{
			RequestID:         id,
			StartedAt:         start,
			Method:            r.Method,
			Host:              r.Host,
			Path:              r.URL.EscapedPath(),
			RawQuery:          r.URL.RawQuery,
			RequestHeader:     requestHeader,
			RequestBody:       reqBody,
			RequestTruncated:  reqTruncated,
			Status:            status,
			ResponseHeader:    rec.Header().Clone(),
			ResponseBody:      respBody,
			ResponseTruncated: respTruncated,
			Latency:           time.Since(start),
		}
		if holder.err != nil {
			ev.Err = holder.err.Error()
		}
		h.opts.Sink.Submit(ev)
	}()

	if r.ContentLength > h.opts.MaxRequestBytes {
		rec.Header().Set(RequestIDHeader, id)
		holder.err = fmt.Errorf("request body of %d bytes exceeds limit of %d", r.ContentLength, h.opts.MaxRequestBytes)
		http.Error(rec, http.StatusText(http.StatusRequestEntityTooLarge), http.StatusRequestEntityTooLarge)
		return
	}
	if r.Body != nil && r.Body != http.NoBody {
		body, err := io.ReadAll(io.LimitReader(r.Body, h.opts.MaxRequestBytes+1))
		if err != nil {
			rec.Header().Set(RequestIDHeader, id)
			holder.err = err
			http.Error(rec, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return
		}
		if int64(len(body)) > h.opts.MaxRequestBytes {
			rec.Header().Set(RequestIDHeader, id)
			holder.err = fmt.Errorf("request body exceeds limit of %d", h.opts.MaxRequestBytes)
			http.Error(rec, http.StatusText(http.StatusRequestEntityTooLarge), http.StatusRequestEntityTooLarge)
			return
		}
		r.Body = &bodyTap{ReadCloser: io.NopCloser(bytes.NewReader(body)), buf: reqBuf}
		r.ContentLength = int64(len(body))
	}
	h.rp.ServeHTTP(rec, r)
}

func validID(v string) bool {
	if v == "" || len(v) > 128 {
		return false
	}
	for _, c := range v {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '-', c == '_', c == '.', c == ':':
		default:
			return false
		}
	}
	return true
}

func requestID(r *http.Request) string {
	if v := r.Header.Get(RequestIDHeader); validID(v) {
		return v
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("gw-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

type limitedBuffer struct {
	mu        sync.Mutex
	buf       []byte
	max       int64
	truncated bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	room := l.max - int64(len(l.buf))
	if room > 0 {
		n := int64(len(p))
		if n > room {
			n = room
			l.truncated = true
		}
		l.buf = append(l.buf, p[:n]...)
	} else if len(p) > 0 {
		l.truncated = true
	}
	return len(p), nil
}

func (l *limitedBuffer) snapshot() ([]byte, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]byte(nil), l.buf...), l.truncated
}

type bodyTap struct {
	io.ReadCloser
	buf *limitedBuffer
}

func (t *bodyTap) Read(p []byte) (int, error) {
	n, err := t.ReadCloser.Read(p)
	if n > 0 {
		t.buf.Write(p[:n])
	}
	return n, err
}

type recorder struct {
	http.ResponseWriter
	status int
	wrote  bool
	buf    *limitedBuffer
}

func (r *recorder) WriteHeader(code int) {
	if code >= 100 && code < 200 && code != http.StatusSwitchingProtocols {
		r.ResponseWriter.WriteHeader(code)
		return
	}
	if !r.wrote {
		r.status = code
		r.wrote = true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(p []byte) (int, error) {
	if !r.wrote {
		r.WriteHeader(http.StatusOK)
	}
	n, err := r.ResponseWriter.Write(p)
	if n > 0 {
		r.buf.Write(p[:n])
	}
	return n, err
}

func (r *recorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (r *recorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

func Serve(ctx context.Context, srv *http.Server, ln net.Listener, grace time.Duration) error {
	errc := make(chan error, 1)
	go func() {
		errc <- srv.Serve(ln)
	}()
	select {
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	err := srv.Shutdown(shutdownCtx)
	if err != nil {
		srv.Close()
	}
	<-errc
	if err != nil {
		return fmt.Errorf("graceful shutdown: %w", err)
	}
	return nil
}
