package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/kirbx01/spookwire/internal/config"
	"github.com/kirbx01/spookwire/internal/redaction"
	"github.com/kirbx01/spookwire/internal/replay"
	"github.com/kirbx01/spookwire/internal/report"
	"github.com/kirbx01/spookwire/internal/storage"
)

const maxFindingsShown = 20

func runReplay(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}
	fs := newFlagSet("replay", stderr)
	config.BindDB(fs, &cfg.DBPath)
	config.BindRedact(fs, &cfg.Redact)
	config.BindCompare(fs, &cfg.Compare)
	var (
		target      string
		filter      storage.Filter
		since       time.Duration
		concurrency int
		rate        float64
		timeout     time.Duration
		maxBody     int64
		allowUnsafe bool
		headerLines []string
		outPath     string
		asJSON      bool
		failOn      bool
		quiet       bool
	)
	fs.StringVar(&target, "target", "", "base URL of the API to replay against (required)")
	fs.StringVar(&filter.Method, "method", "", "only replay this HTTP method")
	fs.StringVar(&filter.Path, "path", "", "only replay this path; use * as a wildcard, e.g. /users/*")
	fs.IntVar(&filter.Status, "status", 0, "only replay captures with this baseline status")
	fs.DurationVar(&since, "since", 0, "only replay captures from the last duration, e.g. 1h")
	fs.IntVar(&filter.Limit, "limit", 1000, "maximum number of captures to replay, 0 for all")
	fs.IntVar(&concurrency, "concurrency", 4, "number of concurrent requests")
	fs.Float64Var(&rate, "rate", 0, "maximum requests per second, 0 for unlimited")
	fs.DurationVar(&timeout, "timeout", 10*time.Second, "timeout per replayed request")
	fs.Int64Var(&maxBody, "max-response-bytes", 8<<20, "maximum response body size read per request")
	fs.BoolVar(&allowUnsafe, "allow-unsafe", false, "also replay mutating methods (POST, PUT, PATCH, DELETE)")
	fs.Var(config.NewRepeatValue(&headerLines), "header", "header sent to the target as \"Name: value\", repeatable; captured credentials are never forwarded")
	fs.StringVar(&outPath, "out", "", "write the JSON report to this file")
	fs.BoolVar(&asJSON, "json", false, "print the JSON report instead of text")
	fs.BoolVar(&failOn, "fail-on-regression", false, "exit with status 1 when regressions are detected")
	fs.BoolVar(&quiet, "quiet", false, "suppress progress output")
	positional, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(positional) > 0 {
		return fmt.Errorf("unexpected argument %q", positional[0])
	}
	if target == "" {
		return errors.New("--target is required")
	}
	if concurrency < 1 {
		return errors.New("--concurrency must be at least 1")
	}
	if filter.Limit < 0 {
		return errors.New("--limit must not be negative")
	}
	headers, err := config.ParseHeaderLines(headerLines)
	if err != nil {
		return err
	}
	if since > 0 {
		filter.Since = time.Now().Add(-since)
	}
	filter.Bodies = true

	store, err := openStore(cfg.DBPath, false)
	if err != nil {
		return err
	}
	defer store.Close()

	captures, err := store.ListCaptures(ctx, filter)
	if err != nil {
		return err
	}
	if len(captures) == 0 {
		return errors.New("no captures match the given filters")
	}

	replayer, err := replay.New(replay.Options{
		Target:       target,
		Concurrency:  concurrency,
		Rate:         rate,
		Timeout:      timeout,
		AllowUnsafe:  allowUnsafe,
		Headers:      headers,
		Compare:      compareOptions(cfg.Compare),
		Redactor:     redaction.New(cfg.Redact.Headers, cfg.Redact.Fields, cfg.Redact.Query),
		MaxBodyBytes: maxBody,
	})
	if err != nil {
		return err
	}
	defer replayer.Close()

	runID, err := store.CreateRun(ctx, "replay", target)
	if err != nil {
		return err
	}
	if !quiet {
		fmt.Fprintf(stderr, "replaying %d captures against %s (concurrency %d)\n", len(captures), target, concurrency)
	}
	progress := func(done, total int) {
		if !quiet {
			fmt.Fprintf(stderr, "\rreplayed %d/%d", done, total)
		}
	}
	outcome := replayer.Run(ctx, captures, progress)
	if !quiet {
		fmt.Fprintln(stderr)
	}

	saveCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := store.SaveResults(saveCtx, runID, outcome.Results); err != nil {
		return err
	}
	rep := report.Build(report.Meta{RunID: runID, Kind: "replay", Target: target}, outcome.Results, outcome.Skipped)
	data, err := json.Marshal(rep)
	if err != nil {
		return err
	}
	if err := store.FinishRun(saveCtx, runID, data); err != nil {
		return err
	}
	if outPath != "" {
		if err := writeJSONFile(outPath, rep); err != nil {
			return fmt.Errorf("write report: %w", err)
		}
	}

	if asJSON {
		if err := report.WriteJSON(stdout, rep); err != nil {
			return err
		}
	} else if err := report.RenderText(stdout, rep, maxFindingsShown); err != nil {
		return err
	}
	if outcome.Interrupted {
		fmt.Fprintln(stderr, "spookwire: interrupted, report covers completed requests only")
	}
	if !asJSON {
		fmt.Fprintf(stdout, "\nstored as run #%d: spookwire report %d --db %s\n", runID, runID, cfg.DBPath)
	}
	if failOn && rep.HasRegressions() {
		return exitError{code: 1}
	}
	return nil
}
