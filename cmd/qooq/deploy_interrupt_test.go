//go:build !windows

package main

import (
	"errors"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/qooqapp/qooq/pkg/watcherclient"
)

// Ctrl-C while the spinner runs clears its line and exits 130, instead of
// leaving a half-drawn frame on the prompt.
func TestTerminalDeployInterruptedClearsTheSpinner(t *testing.T) {
	onATerminal(t)
	spinnerEnabled = true
	tc := goldenCase{
		name:  "interrupted",
		fake:  defaultFake,
		files: map[string]string{"index.html": "x"},
		args:  []string{"--timeout", "30s"},
		after: func(t *watcherclient.TargetResponse) {
			t.LastBuildStatus, t.BuildGeneration, t.ComponentPhase, t.Endpoints = "building", 1, "", nil
		},
	}
	go func() {
		time.Sleep(300 * time.Millisecond)
		_ = syscall.Kill(syscall.Getpid(), syscall.SIGINT)
	}()
	start := time.Now()
	_, errs := deployForOutput(t, tc, "")
	if time.Since(start) > 10*time.Second {
		t.Fatal("the interrupt did not end the wait")
	}
	if !strings.HasSuffix(errs, "error: "+errInterrupted.Error()+"\n") {
		t.Errorf("want the interrupt error last, got %q", errs)
	}
	body := strings.TrimSuffix(errs, "error: "+errInterrupted.Error()+"\n")
	if !strings.HasSuffix(body, clearLine) {
		t.Errorf("the spinner line was not cleared: %q", body[max(0, len(body)-80):])
	}
	var code exitCode
	if !errors.As(errInterrupted, &code) || code != 130 {
		t.Errorf("exit code %d, want 130", code)
	}
}
