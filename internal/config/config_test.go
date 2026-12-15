package config_test

import (
	"flag"
	"io"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/kirbx01/spookwire/internal/config"
)

func env(values map[string]string) func(string) string {
	return func(k string) string { return values[k] }
}

func TestLoadOverridesDefaultsFromEnvironment(t *testing.T) {
	cfg, err := config.Load(env(map[string]string{
		"SPOOKWIRE_UPSTREAM":         "http://localhost:9001",
		"SPOOKWIRE_WORKERS":          "8",
		"SPOOKWIRE_SAMPLE_RATE":      "0.25",
		"SPOOKWIRE_UPSTREAM_TIMEOUT": "5s",
		"SPOOKWIRE_REDACT_HEADERS":   "Authorization, X-Token",
		"SPOOKWIRE_SHADOW_HEADERS":   "Authorization: Bearer x;X-Env: shadow",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Upstream != "http://localhost:9001" || cfg.Workers != 8 || cfg.SampleRate != 0.25 || cfg.UpstreamTimeout != 5*time.Second {
		t.Fatalf("unexpected config: %+v", cfg)
	}
	if len(cfg.Redact.Headers) != 2 || cfg.Redact.Headers[1] != "X-Token" {
		t.Fatalf("redact headers = %v", cfg.Redact.Headers)
	}
	if len(cfg.ShadowHeaders) != 2 {
		t.Fatalf("shadow headers = %v", cfg.ShadowHeaders)
	}
	if cfg.QueueSize != config.Default().QueueSize {
		t.Fatal("unset values must keep defaults")
	}
}

func TestLoadReportsEveryInvalidValue(t *testing.T) {
	_, err := config.Load(env(map[string]string{
		"SPOOKWIRE_WORKERS":          "many",
		"SPOOKWIRE_UPSTREAM_TIMEOUT": "soon",
	}))
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, name := range []string{"SPOOKWIRE_WORKERS", "SPOOKWIRE_UPSTREAM_TIMEOUT"} {
		if !strings.Contains(err.Error(), name) {
			t.Fatalf("error does not mention %s: %v", name, err)
		}
	}
}

func TestValidateServe(t *testing.T) {
	cfg := config.Default()
	if err := cfg.ValidateServe(); err == nil || !strings.Contains(err.Error(), "upstream is required") {
		t.Fatalf("expected missing upstream error, got %v", err)
	}
	cfg.Upstream = "http://localhost:9001"
	if err := cfg.ValidateServe(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	bad := cfg
	bad.Workers = 0
	bad.SampleRate = 2
	bad.Shadow = "ftp://example.com"
	err := bad.ValidateServe()
	if err == nil {
		t.Fatal("expected validation errors")
	}
	for _, want := range []string{"workers", "sample rate", "shadow"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error does not mention %q: %v", want, err)
		}
	}
}

func TestParseBaseURL(t *testing.T) {
	u, err := config.ParseBaseURL("http://localhost:9001/api/")
	if err != nil || u.Path != "/api" {
		t.Fatalf("got %v, %v", u, err)
	}
	for _, bad := range []string{"", "localhost:9001", "ftp://x", "http://", "http://x?a=1", "http://x#f"} {
		if _, err := config.ParseBaseURL(bad); err == nil {
			t.Fatalf("expected error for %q", bad)
		}
	}
}

func TestParseHeaderLines(t *testing.T) {
	h, err := config.ParseHeaderLines([]string{"authorization: Bearer x", "X-A:  1 "})
	if err != nil {
		t.Fatal(err)
	}
	if h.Get("Authorization") != "Bearer x" || h.Get("X-A") != "1" {
		t.Fatalf("unexpected headers: %v", h)
	}
	if _, err := config.ParseHeaderLines([]string{"no-colon"}); err == nil {
		t.Fatal("expected error")
	}
}

func TestBindServeFlagsOverrideEnvironmentDefaults(t *testing.T) {
	cfg, err := config.Load(env(map[string]string{"SPOOKWIRE_WORKERS": "2", "SPOOKWIRE_REDACT_HEADERS": "A,B"}))
	if err != nil {
		t.Fatal(err)
	}
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	config.BindServe(fs, &cfg)
	args := []string{"--workers", "16", "--redact-header", "C", "--redact-header", "D", "--shadow-header", "X: a, b", "--sample-rate", "0.5"}
	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}
	if cfg.Workers != 16 || cfg.SampleRate != 0.5 {
		t.Fatalf("unexpected config: %+v", cfg)
	}
	if got := strings.Join(cfg.Redact.Headers, ","); got != "C,D" {
		t.Fatalf("redact headers = %q, want C,D", got)
	}
	if len(cfg.ShadowHeaders) != 1 || cfg.ShadowHeaders[0] != "X: a, b" {
		t.Fatalf("shadow headers = %v", cfg.ShadowHeaders)
	}
}

func TestValidateRejectsInvalidPorts(t *testing.T) {
	for _, bad := range []string{"http://localhost:-1", "http://localhost:70000", "http://localhost:abc"} {
		cfg := config.Default()
		cfg.Upstream = bad
		if err := cfg.ValidateServe(); err == nil {
			t.Fatalf("expected error for URL %q", bad)
		}
	}
}

func TestValidateRejectsInvalidListenAddresses(t *testing.T) {
	for _, bad := range []string{"missing-port", "localhost:70000", "localhost:-1", ""} {
		cfg := config.Default()
		cfg.Listen = bad
		if err := cfg.Validate(); err == nil {
			t.Fatalf("expected error for listen address %q", bad)
		}
	}
}

func TestValidateRejectsInvalidTimeouts(t *testing.T) {
	cfg := config.Default()
	cfg.Upstream = "http://localhost:9001"
	cfg.UpstreamTimeout = 0
	cfg.ShutdownTimeout = -time.Second
	if err := cfg.ValidateServe(); err == nil {
		t.Fatal("expected timeout validation error")
	}
}

func TestValidateRejectsNonFiniteSampleRates(t *testing.T) {
	for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		cfg := config.Default()
		cfg.Upstream = "http://localhost:9001"
		cfg.SampleRate = bad
		if err := cfg.ValidateServe(); err == nil {
			t.Fatalf("expected error for sample rate %v", bad)
		}
	}
}

func TestValidateRejectsInvalidEdges(t *testing.T) {
	cfg := config.Default()
	cfg.Upstream = "http://localhost:70000"
	cfg.Listen = "missing-port"
	cfg.Admin = ""
	cfg.SampleRate = math.NaN()
	cfg.MaxRequestBytes = 0
	cfg.ReadTimeout = 0
	cfg.Compare.LatencyRatio = math.Inf(1)
	cfg.Compare.LatencyFloor = -time.Millisecond

	err := cfg.ValidateServe()
	if err == nil {
		t.Fatal("expected validation error")
	}
	for _, want := range []string{"invalid port", "listen address", "admin address", "sample rate", "max request bytes", "read timeout", "latency ratio", "latency floor", "upstream"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error does not mention %q: %v", want, err)
		}
	}
}

func TestValidateRejectsDuplicateListenAddresses(t *testing.T) {
	cfg := config.Default()
	cfg.Admin = cfg.Listen
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected duplicate listen/admin address validation error")
	}
}

func TestValidateAcceptsDynamicPortZero(t *testing.T) {
	cfg := config.Default()
	cfg.Listen = "127.0.0.1:0"
	cfg.Admin = "127.0.0.2:0"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("port 0 should be valid: %v", err)
	}
}
