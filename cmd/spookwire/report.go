package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"text/tabwriter"
	"time"

	"github.com/kirbx01/spookwire/internal/config"
	"github.com/kirbx01/spookwire/internal/report"
)

func runReport(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}
	fs := newFlagSet("report", stderr)
	config.BindDB(fs, &cfg.DBPath)
	var asJSON bool
	var outPath string
	fs.BoolVar(&asJSON, "json", false, "print the JSON report instead of text")
	fs.StringVar(&outPath, "out", "", "write the JSON report to this file")
	positional, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(positional) != 1 {
		return errors.New("usage: spookwire report <run-id|list> [--db path] [--json] [--out file]")
	}
	store, err := openStore(cfg.DBPath, false)
	if err != nil {
		return err
	}
	defer store.Close()

	if positional[0] == "list" {
		runs, err := store.ListRuns(ctx, 50)
		if err != nil {
			return err
		}
		if len(runs) == 0 {
			fmt.Fprintln(stdout, "no runs recorded")
			return nil
		}
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "RUN\tKIND\tTARGET\tSTARTED\tFINISHED")
		for _, r := range runs {
			finished := "running"
			if !r.FinishedAt.IsZero() {
				finished = r.FinishedAt.Local().Format("2006-01-02 15:04:05")
			}
			fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\n", r.ID, r.Kind, r.Target, r.StartedAt.Local().Format("2006-01-02 15:04:05"), finished)
		}
		return tw.Flush()
	}

	id, err := parseID(positional[0])
	if err != nil {
		return err
	}
	run, err := store.GetRun(ctx, id)
	if err != nil {
		return err
	}
	var rep report.Report
	if len(run.Report) > 0 {
		if err := json.Unmarshal(run.Report, &rep); err != nil {
			return fmt.Errorf("decode stored report: %w", err)
		}
	} else {
		results, err := store.ListResults(ctx, run.ID)
		if err != nil {
			return err
		}
		rep = report.Build(report.Meta{RunID: run.ID, Kind: run.Kind, Target: run.Target}, results, 0)
		rep.GeneratedAt = time.Now().UTC()
	}
	if outPath != "" {
		if err := writeJSONFile(outPath, rep); err != nil {
			return fmt.Errorf("write report: %w", err)
		}
	}
	if asJSON {
		return report.WriteJSON(stdout, rep)
	}
	return report.RenderText(stdout, rep, maxFindingsShown)
}
