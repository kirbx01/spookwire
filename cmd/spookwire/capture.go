package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"text/tabwriter"
	"time"

	"github.com/kirbx01/spookwire/internal/config"
	"github.com/kirbx01/spookwire/internal/storage"
)

type captureJSON struct {
	ID                int64       `json:"id"`
	RequestID         string      `json:"request_id"`
	CapturedAt        time.Time   `json:"captured_at"`
	Method            string      `json:"method"`
	Host              string      `json:"host"`
	Path              string      `json:"path"`
	Query             string      `json:"query,omitempty"`
	Status            int         `json:"status"`
	LatencyMS         float64     `json:"latency_ms"`
	Error             string      `json:"error,omitempty"`
	RequestHeaders    http.Header `json:"request_headers,omitempty"`
	RequestBody       *string     `json:"request_body,omitempty"`
	RequestTruncated  bool        `json:"request_truncated,omitempty"`
	ResponseHeaders   http.Header `json:"response_headers,omitempty"`
	ResponseBody      *string     `json:"response_body,omitempty"`
	ResponseTruncated bool        `json:"response_truncated,omitempty"`
}

func toCaptureJSON(c storage.Capture, detail bool) captureJSON {
	out := captureJSON{
		ID:         c.ID,
		RequestID:  c.RequestID,
		CapturedAt: c.CapturedAt,
		Method:     c.Method,
		Host:       c.Host,
		Path:       c.Path,
		Query:      c.Query,
		Status:     c.Status,
		LatencyMS:  float64(c.Latency) / float64(time.Millisecond),
		Error:      c.Error,
	}
	if !detail {
		return out
	}
	out.RequestHeaders = c.RequestHeaders
	out.ResponseHeaders = c.ResponseHeaders
	out.RequestTruncated = c.RequestTruncated
	out.ResponseTruncated = c.ResponseTruncated
	if len(c.RequestBody) > 0 {
		s := bodyText(c.RequestBody)
		out.RequestBody = &s
	}
	if len(c.ResponseBody) > 0 {
		s := bodyText(c.ResponseBody)
		out.ResponseBody = &s
	}
	return out
}

func runCapture(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: spookwire capture <list|show> [flags]")
	}
	switch args[0] {
	case "list":
		return captureList(ctx, args[1:], stdout, stderr)
	case "show":
		return captureShow(ctx, args[1:], stdout, stderr)
	default:
		return fmt.Errorf("unknown capture command %q (expected list or show)", args[0])
	}
}

func truncateText(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-3]) + "..."
}

func captureList(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}
	fs := newFlagSet("capture list", stderr)
	config.BindDB(fs, &cfg.DBPath)
	var filter storage.Filter
	var since time.Duration
	var asJSON bool
	fs.StringVar(&filter.Method, "method", "", "only this HTTP method")
	fs.StringVar(&filter.Path, "path", "", "only this path; use * as a wildcard, e.g. /users/*")
	fs.IntVar(&filter.Status, "status", 0, "only this response status")
	fs.DurationVar(&since, "since", 0, "only captures from the last duration, e.g. 15m")
	fs.IntVar(&filter.Limit, "limit", 50, "maximum number of captures to list")
	fs.IntVar(&filter.Offset, "offset", 0, "number of captures to skip")
	fs.BoolVar(&asJSON, "json", false, "print JSON instead of a table")
	positional, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(positional) > 0 {
		return fmt.Errorf("unexpected argument %q", positional[0])
	}
	if since > 0 {
		filter.Since = time.Now().Add(-since)
	}
	filter.Desc = true

	store, err := openStore(cfg.DBPath, false)
	if err != nil {
		return err
	}
	defer store.Close()

	captures, err := store.ListCaptures(ctx, filter)
	if err != nil {
		return err
	}
	total, err := store.CountCaptures(ctx, filter)
	if err != nil {
		return err
	}
	if asJSON {
		out := make([]captureJSON, 0, len(captures))
		for _, c := range captures {
			out = append(out, toCaptureJSON(c, false))
		}
		return printJSON(stdout, out)
	}
	if len(captures) == 0 {
		fmt.Fprintln(stdout, "no captures match")
		return nil
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tTIME\tMETHOD\tSTATUS\tLATENCY\tPATH")
	for _, c := range captures {
		fmt.Fprintf(tw, "%d\t%s\t%s\t%d\t%s\t%s\n",
			c.ID,
			c.CapturedAt.Local().Format("2006-01-02 15:04:05"),
			c.Method,
			c.Status,
			c.Latency.Round(10*time.Microsecond),
			truncateText(c.PathWithQuery(), 70))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "\nshowing %d of %d matching captures (newest first)\n", len(captures), total)
	return nil
}

func printHeaders(w io.Writer, h http.Header) {
	for _, name := range sortedHeaderNames(h) {
		for _, v := range h[name] {
			fmt.Fprintf(w, "  %s: %s\n", name, v)
		}
	}
}

func printBody(w io.Writer, label string, body []byte, truncated bool) {
	if len(body) == 0 {
		fmt.Fprintf(w, "%s: empty\n", label)
		return
	}
	note := ""
	if truncated {
		note = ", truncated at capture limit"
	}
	fmt.Fprintf(w, "%s (%d bytes%s):\n%s\n", label, len(body), note, prettyBody(body))
}

func captureShow(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}
	fs := newFlagSet("capture show", stderr)
	config.BindDB(fs, &cfg.DBPath)
	var asJSON, noBody bool
	fs.BoolVar(&asJSON, "json", false, "print JSON")
	fs.BoolVar(&noBody, "no-body", false, "omit request and response bodies")
	positional, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(positional) != 1 {
		return errors.New("usage: spookwire capture show <id> [--db path] [--json] [--no-body]")
	}
	id, err := parseID(positional[0])
	if err != nil {
		return err
	}
	store, err := openStore(cfg.DBPath, false)
	if err != nil {
		return err
	}
	defer store.Close()
	c, err := store.GetCapture(ctx, id)
	if err != nil {
		return err
	}
	if noBody {
		c.RequestBody = nil
		c.ResponseBody = nil
	}
	if asJSON {
		return printJSON(stdout, toCaptureJSON(c, true))
	}
	fmt.Fprintf(stdout, "Capture #%d  request-id %s\n", c.ID, c.RequestID)
	fmt.Fprintf(stdout, "Time      %s\n", c.CapturedAt.Local().Format(time.RFC3339))
	fmt.Fprintf(stdout, "Request   %s %s\n", c.Method, c.PathWithQuery())
	fmt.Fprintf(stdout, "Host      %s\n", c.Host)
	fmt.Fprintf(stdout, "Status    %d\n", c.Status)
	fmt.Fprintf(stdout, "Latency   %s\n", c.Latency.Round(10*time.Microsecond))
	if c.Error != "" {
		fmt.Fprintf(stdout, "Error     %s\n", c.Error)
	}
	fmt.Fprintln(stdout, "\nRequest headers:")
	printHeaders(stdout, c.RequestHeaders)
	if !noBody {
		fmt.Fprintln(stdout)
		printBody(stdout, "Request body", c.RequestBody, c.RequestTruncated)
	}
	fmt.Fprintln(stdout, "\nResponse headers:")
	printHeaders(stdout, c.ResponseHeaders)
	if !noBody {
		fmt.Fprintln(stdout)
		printBody(stdout, "Response body", c.ResponseBody, c.ResponseTruncated)
	}
	return nil
}
