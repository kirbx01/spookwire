package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/kirbx01/spookwire/internal/capture"
	"github.com/kirbx01/spookwire/internal/config"
	"github.com/kirbx01/spookwire/internal/proxy"
	"github.com/kirbx01/spookwire/internal/redaction"
	"github.com/kirbx01/spookwire/internal/replay"
	"github.com/kirbx01/spookwire/internal/report"
)

func runServe(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}
	fs := newFlagSet("serve", stderr)
	config.BindServe(fs, &cfg)
	positional, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(positional) > 0 {
		return fmt.Errorf("unexpected argument %q", positional[0])
	}
	if err := cfg.ValidateServe(); err != nil {
		return err
	}
	upstream, err := config.ParseBaseURL(cfg.Upstream)
	if err != nil {
		return err
	}

	store, err := openStore(cfg.DBPath, true)
	if err != nil {
		return err
	}
	defer store.Close()

	redactor := redaction.New(cfg.Redact.Headers, cfg.Redact.Fields, cfg.Redact.Query)

	var shadow capture.Shadow
	var agg *report.Aggregator
	var runID int64
	shadowMeta := report.Meta{Kind: "shadow", Target: cfg.Shadow}
	if cfg.Shadow != "" {
		headers, err := config.ParseHeaderLines(cfg.ShadowHeaders)
		if err != nil {
			return err
		}
		replayer, err := replay.New(replay.Options{
			Target:       cfg.Shadow,
			Concurrency:  cfg.Workers,
			Timeout:      cfg.ShadowTimeout,
			AllowUnsafe:  cfg.ShadowAllowUnsafe,
			Headers:      headers,
			Compare:      compareOptions(cfg.Compare),
			Redactor:     redactor,
			MaxBodyBytes: cfg.MaxCaptureBytes,
		})
		if err != nil {
			return err
		}
		defer replayer.Close()
		runID, err = store.CreateRun(ctx, "shadow", cfg.Shadow)
		if err != nil {
			return err
		}
		shadowMeta.RunID = runID
		agg = report.NewAggregator()
		shadow = replay.NewShadow(replayer, store, runID, agg)
	}

	pipeline, err := capture.New(capture.Options{
		Store:      store,
		Redactor:   redactor,
		SampleRate: cfg.SampleRate,
		Workers:    cfg.Workers,
		QueueSize:  cfg.QueueSize,
		Shadow:     shadow,
	})
	if err != nil {
		return err
	}
	pipeline.Start()

	handler, err := proxy.New(proxy.Options{
		Upstream:        upstream,
		Sink:            pipeline,
		MaxRequestBytes: cfg.MaxRequestBytes,
		MaxCaptureBytes: cfg.MaxCaptureBytes,
		UpstreamTimeout: cfg.UpstreamTimeout,
	})
	if err != nil {
		return err
	}

	proxyLn, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
		defer closeCancel()
		_ = pipeline.Close(closeCtx)
		return fmt.Errorf("listen on %s: %w", cfg.Listen, err)
	}
	adminLn, err := net.Listen("tcp", cfg.Admin)
	if err != nil {
		proxyLn.Close()
		closeCtx, closeCancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
		defer closeCancel()
		_ = pipeline.Close(closeCtx)
		return fmt.Errorf("listen on %s: %w", cfg.Admin, err)
	}

	started := time.Now()
	proxySrv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       cfg.ReadTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       90 * time.Second,
	}
	adminSrv := &http.Server{
		Handler: proxy.NewAdmin(proxy.AdminOptions{
			Pinger:     store,
			Stats:      pipeline,
			Shadow:     agg,
			ShadowMeta: shadowMeta,
			Started:    started,
		}),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	fmt.Fprintf(stdout, "spookwire %s\n", version)
	fmt.Fprintf(stdout, "  proxy    http://%s -> %s\n", proxyLn.Addr(), cfg.Upstream)
	fmt.Fprintf(stdout, "  admin    http://%s (/healthz, /metrics)\n", adminLn.Addr())
	if cfg.Shadow != "" {
		fmt.Fprintf(stdout, "  shadow   %s (run #%d)\n", cfg.Shadow, runID)
	}
	fmt.Fprintf(stdout, "  storage  %s\n", cfg.DBPath)
	fmt.Fprintf(stdout, "  capture  %d workers, queue %d, sample rate %g\n", cfg.Workers, cfg.QueueSize, cfg.SampleRate)

	serveCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	errc := make(chan error, 2)
	go func() {
		errc <- proxy.Serve(serveCtx, proxySrv, proxyLn, cfg.ShutdownTimeout)
	}()
	go func() {
		errc <- proxy.Serve(serveCtx, adminSrv, adminLn, cfg.ShutdownTimeout)
	}()
	var serveErr error
	for i := 0; i < 2; i++ {
		if err := <-errc; err != nil && serveErr == nil {
			serveErr = err
			cancel()
		}
	}

	drainCtx, drainCancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer drainCancel()
	if err := pipeline.Close(drainCtx); err != nil {
		fmt.Fprintln(stderr, "spookwire: capture pipeline shutdown:", err)
	}

	if agg != nil {
		finishCtx, finishCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer finishCancel()
		data, err := json.Marshal(agg.Report(shadowMeta))
		if err == nil {
			err = store.FinishRun(finishCtx, runID, data)
		}
		if err != nil {
			fmt.Fprintln(stderr, "spookwire: could not store shadow report:", err)
		}
	}

	s := pipeline.Stats()
	fmt.Fprintf(stdout, "stopped: %d requests seen, %d stored, %d dropped, %d sampled out, %d store errors\n",
		s.Received, s.Stored, s.Dropped, s.SampledOut, s.StoreErrors)
	if agg != nil {
		fmt.Fprintf(stdout, "shadow report: spookwire report %d --db %s\n", runID, cfg.DBPath)
	}
	return serveErr
}
