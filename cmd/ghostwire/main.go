package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

var version = "dev"

const usageText = `Ghostwire captures API traffic, replays it against another API version and reports behavioural regressions.

Usage:
  ghostwire <command> [flags]

Commands:
  serve                 run the capturing reverse proxy (optionally with a live shadow upstream)
  capture list          list captured requests
  capture show <id>     show one captured request and response
  replay                replay captured requests against a target and compare responses
  report <id|list>      show the regression report of a replay or shadow run
  version               print the version

Run "ghostwire <command> -h" for the flags of a command.
Every flag with an "env" note can also be set through that GHOSTWIRE_* environment variable.
`

func usage(w io.Writer) {
	fmt.Fprint(w, usageText)
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch args[0] {
	case "serve":
		err = runServe(ctx, args[1:], stdout, stderr)
	case "capture":
		err = runCapture(ctx, args[1:], stdout, stderr)
	case "replay":
		err = runReplay(ctx, args[1:], stdout, stderr)
	case "report":
		err = runReport(ctx, args[1:], stdout, stderr)
	case "version", "--version", "-v":
		fmt.Fprintln(stdout, "ghostwire", version)
		return 0
	case "help", "--help", "-h":
		usage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "ghostwire: unknown command %q\n\n", args[0])
		usage(stderr)
		return 2
	}

	var exit exitError
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
		return 0
	case errors.As(err, &exit):
		return exit.code
	default:
		fmt.Fprintln(stderr, "ghostwire:", err)
		return 1
	}
}
