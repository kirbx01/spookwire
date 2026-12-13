package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRunHelpAndUnknownCommand(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"help"}, &stdout, &stderr); code != 0 {
		t.Fatalf("help exit=%d stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "spookwire <command>") {
		t.Fatalf("help output is incomplete: %q", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"not-a-command"}, &stdout, &stderr); code != 2 {
		t.Fatalf("unknown command exit=%d want 2", code)
	}
	if !strings.Contains(stderr.String(), `unknown command "not-a-command"`) {
		t.Fatalf("unexpected unknown-command error: %q", stderr.String())
	}
}

func TestRunVersion(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"version"}, &stdout, &stderr); code != 0 {
		t.Fatalf("version exit=%d stderr=%q", code, stderr.String())
	}
	if !strings.HasPrefix(stdout.String(), "spookwire ") {
		t.Fatalf("unexpected version output: %q", stdout.String())
	}
}
