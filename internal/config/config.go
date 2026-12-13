package config

import (
	"errors"
	"flag"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/kirbx01/spookwire/internal/redaction"
)

type RedactConfig struct {
	Headers []string
	Fields  []string
	Query   []string
}

type CompareConfig struct {
	IgnorePaths  []string
	Headers      []string
	LatencyRatio float64
	LatencyFloor time.Duration
}

type Config struct {
	Listen            string
	Admin             string
	Upstream          string
	Shadow            string
	DBPath            string
	Workers           int
	QueueSize         int
	SampleRate        float64
	MaxRequestBytes   int64
	MaxCaptureBytes   int64
	ReadTimeout       time.Duration
	WriteTimeout      time.Duration
	UpstreamTimeout   time.Duration
	ShadowTimeout     time.Duration
	ShutdownTimeout   time.Duration
	ShadowAllowUnsafe bool
	ShadowHeaders     []string
	Redact            RedactConfig
	Compare           CompareConfig
}

func Default() Config {
	return Config{
		Listen:          "127.0.0.1:8080",
		Admin:           "127.0.0.1:9090",
		DBPath:          "spookwire.db",
		Workers:         4,
		QueueSize:       1024,
		SampleRate:      1,
		MaxRequestBytes: 10 << 20,
		MaxCaptureBytes: 1 << 20,
		ReadTimeout:     30 * time.Second,
		WriteTimeout:    60 * time.Second,
		UpstreamTimeout: 30 * time.Second,
		ShadowTimeout:   10 * time.Second,
		ShutdownTimeout: 15 * time.Second,
		Redact: RedactConfig{
			Headers: append([]string(nil), redaction.DefaultHeaders...),
			Fields:  append([]string(nil), redaction.DefaultFields...),
			Query:   append([]string(nil), redaction.DefaultQuery...),
		},
		Compare: CompareConfig{
			Headers:      []string{"Content-Type"},
			LatencyRatio: 2,
			LatencyFloor: 50 * time.Millisecond,
		},
	}
}

type envReader struct {
	get  func(string) string
	errs []error
}

func (e *envReader) lookup(name string) (string, bool) {
	v := strings.TrimSpace(e.get(name))
	return v, v != ""
}

func (e *envReader) fail(name string, err error) {
	e.errs = append(e.errs, fmt.Errorf("%s: %w", name, err))
}

func (e *envReader) str(name string, dst *string) {
	if v, ok := e.lookup(name); ok {
		*dst = v
	}
}

func (e *envReader) integer(name string, dst *int) {
	if v, ok := e.lookup(name); ok {
		n, err := strconv.Atoi(v)
		if err != nil {
			e.fail(name, err)
			return
		}
		*dst = n
	}
}

func (e *envReader) int64v(name string, dst *int64) {
	if v, ok := e.lookup(name); ok {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			e.fail(name, err)
			return
		}
		*dst = n
	}
}

func (e *envReader) float(name string, dst *float64) {
	if v, ok := e.lookup(name); ok {
		n, err := strconv.ParseFloat(v, 64)
		if err != nil {
			e.fail(name, err)
			return
		}
		*dst = n
	}
}

func (e *envReader) duration(name string, dst *time.Duration) {
	if v, ok := e.lookup(name); ok {
		d, err := time.ParseDuration(v)
		if err != nil {
			e.fail(name, err)
			return
		}
		*dst = d
	}
}

func (e *envReader) boolean(name string, dst *bool) {
	if v, ok := e.lookup(name); ok {
		b, err := strconv.ParseBool(v)
		if err != nil {
			e.fail(name, err)
			return
		}
		*dst = b
	}
}

func (e *envReader) list(name, sep string, dst *[]string) {
	if v, ok := e.lookup(name); ok {
		*dst = splitList(v, sep)
	}
}

func splitList(v, sep string) []string {
	var out []string
	for _, part := range strings.Split(v, sep) {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func Load(getenv func(string) string) (Config, error) {
	cfg := Default()
	r := &envReader{get: getenv}
	r.str("SPOOKWIRE_LISTEN", &cfg.Listen)
	r.str("SPOOKWIRE_ADMIN", &cfg.Admin)
	r.str("SPOOKWIRE_UPSTREAM", &cfg.Upstream)
	r.str("SPOOKWIRE_SHADOW", &cfg.Shadow)
	r.str("SPOOKWIRE_DB", &cfg.DBPath)
	r.integer("SPOOKWIRE_WORKERS", &cfg.Workers)
	r.integer("SPOOKWIRE_QUEUE_SIZE", &cfg.QueueSize)
	r.float("SPOOKWIRE_SAMPLE_RATE", &cfg.SampleRate)
	r.int64v("SPOOKWIRE_MAX_REQUEST_BYTES", &cfg.MaxRequestBytes)
	r.int64v("SPOOKWIRE_MAX_CAPTURE_BYTES", &cfg.MaxCaptureBytes)
	r.duration("SPOOKWIRE_READ_TIMEOUT", &cfg.ReadTimeout)
	r.duration("SPOOKWIRE_WRITE_TIMEOUT", &cfg.WriteTimeout)
	r.duration("SPOOKWIRE_UPSTREAM_TIMEOUT", &cfg.UpstreamTimeout)
	r.duration("SPOOKWIRE_SHADOW_TIMEOUT", &cfg.ShadowTimeout)
	r.duration("SPOOKWIRE_SHUTDOWN_TIMEOUT", &cfg.ShutdownTimeout)
	r.boolean("SPOOKWIRE_SHADOW_ALLOW_UNSAFE", &cfg.ShadowAllowUnsafe)
	r.list("SPOOKWIRE_SHADOW_HEADERS", ";", &cfg.ShadowHeaders)
	r.list("SPOOKWIRE_REDACT_HEADERS", ",", &cfg.Redact.Headers)
	r.list("SPOOKWIRE_REDACT_FIELDS", ",", &cfg.Redact.Fields)
	r.list("SPOOKWIRE_REDACT_QUERY", ",", &cfg.Redact.Query)
	r.list("SPOOKWIRE_IGNORE_PATHS", ",", &cfg.Compare.IgnorePaths)
	r.list("SPOOKWIRE_COMPARE_HEADERS", ",", &cfg.Compare.Headers)
	r.float("SPOOKWIRE_LATENCY_RATIO", &cfg.Compare.LatencyRatio)
	r.duration("SPOOKWIRE_LATENCY_FLOOR", &cfg.Compare.LatencyFloor)
	return cfg, errors.Join(r.errs...)
}

func ParseBaseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("invalid URL %q: %w", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("URL %q must use http or https", raw)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("URL %q has no host", raw)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("URL %q must not contain a query or fragment", raw)
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return nil, fmt.Errorf("URL %q has invalid port %q", raw, port)
		}
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	return u, nil
}

func ParseHeaderLines(lines []string) (http.Header, error) {
	h := make(http.Header)
	for _, line := range lines {
		name, value, ok := strings.Cut(line, ":")
		name = strings.TrimSpace(name)
		if !ok || name == "" {
			return nil, fmt.Errorf("invalid header %q, expected \"Name: value\"", line)
		}
		h.Add(name, strings.TrimSpace(value))
	}
	return h, nil
}

func (c Config) Validate() error {
	var errs []error
	if c.Workers < 1 {
		errs = append(errs, errors.New("workers must be at least 1"))
	}
	if c.QueueSize < 1 {
		errs = append(errs, errors.New("queue size must be at least 1"))
	}
	if err := validateTCPAddress("listen", c.Listen); err != nil {
		errs = append(errs, err)
	}
	if err := validateTCPAddress("admin", c.Admin); err != nil {
		errs = append(errs, err)
	}
	if c.Listen == c.Admin {
		errs = append(errs, errors.New("listen and admin addresses must be different"))
	}
	if math.IsNaN(c.SampleRate) || math.IsInf(c.SampleRate, 0) || c.SampleRate < 0 || c.SampleRate > 1 {
		errs = append(errs, errors.New("sample rate must be between 0 and 1"))
	}
	if c.MaxRequestBytes < 1 {
		errs = append(errs, errors.New("max request bytes must be positive"))
	}
	if c.MaxCaptureBytes < 1 {
		errs = append(errs, errors.New("max capture bytes must be positive"))
	}
	durations := []struct {
		name  string
		value time.Duration
	}{
		{"read timeout", c.ReadTimeout},
		{"write timeout", c.WriteTimeout},
		{"upstream timeout", c.UpstreamTimeout},
		{"shadow timeout", c.ShadowTimeout},
		{"shutdown timeout", c.ShutdownTimeout},
	}
	for _, d := range durations {
		if d.value <= 0 {
			errs = append(errs, fmt.Errorf("%s must be positive", d.name))
		}
	}
	if math.IsNaN(c.Compare.LatencyRatio) || math.IsInf(c.Compare.LatencyRatio, 0) || c.Compare.LatencyRatio < 0 {
		errs = append(errs, errors.New("latency ratio must not be negative or non-finite"))
	}
	if c.Compare.LatencyFloor < 0 {
		errs = append(errs, errors.New("latency floor must not be negative"))
	}
	if c.Shadow != "" {
		if _, err := ParseBaseURL(c.Shadow); err != nil {
			errs = append(errs, fmt.Errorf("shadow: %w", err))
		}
	}
	if _, err := ParseHeaderLines(c.ShadowHeaders); err != nil {
		errs = append(errs, fmt.Errorf("shadow headers: %w", err))
	}
	return errors.Join(errs...)
}

func (c Config) ValidateServe() error {
	var errs []error
	if strings.TrimSpace(c.Upstream) == "" {
		errs = append(errs, errors.New("upstream is required (--upstream or SPOOKWIRE_UPSTREAM)"))
	} else if _, err := ParseBaseURL(c.Upstream); err != nil {
		errs = append(errs, fmt.Errorf("upstream: %w", err))
	}
	if err := c.Validate(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

type listValue struct {
	target *[]string
	split  bool
	set    bool
}

func NewListValue(target *[]string) flag.Value {
	return &listValue{target: target, split: true}
}

func NewRepeatValue(target *[]string) flag.Value {
	return &listValue{target: target}
}

func (l *listValue) String() string {
	if l == nil || l.target == nil {
		return ""
	}
	return strings.Join(*l.target, ",")
}

func (l *listValue) Set(v string) error {
	if !l.set {
		*l.target = nil
		l.set = true
	}
	if !l.split {
		if v = strings.TrimSpace(v); v != "" {
			*l.target = append(*l.target, v)
		}
		return nil
	}
	*l.target = append(*l.target, splitList(v, ",")...)
	return nil
}

func BindDB(fs *flag.FlagSet, path *string) {
	fs.StringVar(path, "db", *path, "SQLite database path (env SPOOKWIRE_DB)")
}

func BindRedact(fs *flag.FlagSet, c *RedactConfig) {
	fs.Var(NewListValue(&c.Headers), "redact-header", "comma-separated header names to redact (env SPOOKWIRE_REDACT_HEADERS)")
	fs.Var(NewListValue(&c.Fields), "redact-field", "comma-separated JSON/form field names to redact (env SPOOKWIRE_REDACT_FIELDS)")
	fs.Var(NewListValue(&c.Query), "redact-query", "comma-separated query parameter names to redact (env SPOOKWIRE_REDACT_QUERY)")
}

func BindCompare(fs *flag.FlagSet, c *CompareConfig) {
	fs.Var(NewListValue(&c.IgnorePaths), "ignore-path", "comma-separated JSON paths to ignore, e.g. meta.updated_at,items[].id (env SPOOKWIRE_IGNORE_PATHS)")
	fs.Var(NewListValue(&c.Headers), "compare-header", "comma-separated response headers to compare (env SPOOKWIRE_COMPARE_HEADERS)")
	fs.Float64Var(&c.LatencyRatio, "latency-ratio", c.LatencyRatio, "flag a latency regression when candidate exceeds baseline by this ratio, 0 disables (env SPOOKWIRE_LATENCY_RATIO)")
	fs.DurationVar(&c.LatencyFloor, "latency-floor", c.LatencyFloor, "minimum absolute slowdown for a latency regression (env SPOOKWIRE_LATENCY_FLOOR)")
}

func BindServe(fs *flag.FlagSet, c *Config) {
	fs.StringVar(&c.Listen, "listen", c.Listen, "proxy listen address (env SPOOKWIRE_LISTEN)")
	fs.StringVar(&c.Admin, "admin", c.Admin, "admin listen address serving /healthz and /metrics (env SPOOKWIRE_ADMIN)")
	fs.StringVar(&c.Upstream, "upstream", c.Upstream, "upstream base URL to proxy to (env SPOOKWIRE_UPSTREAM)")
	fs.StringVar(&c.Shadow, "shadow", c.Shadow, "shadow base URL for live comparison (env SPOOKWIRE_SHADOW)")
	BindDB(fs, &c.DBPath)
	fs.IntVar(&c.Workers, "workers", c.Workers, "capture and shadow worker count (env SPOOKWIRE_WORKERS)")
	fs.IntVar(&c.QueueSize, "queue-size", c.QueueSize, "capture queue capacity; events are dropped when full (env SPOOKWIRE_QUEUE_SIZE)")
	fs.Float64Var(&c.SampleRate, "sample-rate", c.SampleRate, "fraction of requests to capture, 0 to 1 (env SPOOKWIRE_SAMPLE_RATE)")
	fs.Int64Var(&c.MaxRequestBytes, "max-request-bytes", c.MaxRequestBytes, "maximum accepted request body size (env SPOOKWIRE_MAX_REQUEST_BYTES)")
	fs.Int64Var(&c.MaxCaptureBytes, "max-capture-bytes", c.MaxCaptureBytes, "maximum captured bytes per body (env SPOOKWIRE_MAX_CAPTURE_BYTES)")
	fs.DurationVar(&c.ReadTimeout, "read-timeout", c.ReadTimeout, "client request read timeout (env SPOOKWIRE_READ_TIMEOUT)")
	fs.DurationVar(&c.WriteTimeout, "write-timeout", c.WriteTimeout, "client response write timeout (env SPOOKWIRE_WRITE_TIMEOUT)")
	fs.DurationVar(&c.UpstreamTimeout, "upstream-timeout", c.UpstreamTimeout, "total time budget per proxied request (env SPOOKWIRE_UPSTREAM_TIMEOUT)")
	fs.DurationVar(&c.ShadowTimeout, "shadow-timeout", c.ShadowTimeout, "timeout per shadow request (env SPOOKWIRE_SHADOW_TIMEOUT)")
	fs.DurationVar(&c.ShutdownTimeout, "shutdown-timeout", c.ShutdownTimeout, "graceful shutdown budget (env SPOOKWIRE_SHUTDOWN_TIMEOUT)")
	fs.BoolVar(&c.ShadowAllowUnsafe, "shadow-allow-unsafe", c.ShadowAllowUnsafe, "also replay mutating methods to the shadow (env SPOOKWIRE_SHADOW_ALLOW_UNSAFE)")
	fs.Var(NewRepeatValue(&c.ShadowHeaders), "shadow-header", "header sent to the shadow as \"Name: value\", repeatable (env SPOOKWIRE_SHADOW_HEADERS, ';' separated)")
	BindRedact(fs, &c.Redact)
	BindCompare(fs, &c.Compare)
}

func validateTCPAddress(name, raw string) error {
	if strings.TrimSpace(raw) == "" {
		return fmt.Errorf("%s address must not be empty", name)
	}
	_, port, err := net.SplitHostPort(raw)
	if err != nil {
		return fmt.Errorf("invalid %s address %q: %w", name, raw, err)
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("invalid %s address %q: port must be between 1 and 65535", name, raw)
	}
	return nil
}
