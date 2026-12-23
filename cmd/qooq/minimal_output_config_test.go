package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The output choice also comes from `qooq config set output`, and colour from
// NO_COLOR; both must behave the same for up/status/validate/init as for deploy.

func setConfigOutput(t *testing.T, value string) {
	t.Helper()
	home := os.Getenv("QOOQ_HOME")
	if err := os.WriteFile(configPath(home), []byte("output: "+value+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// output: detailed in config.yaml gives, on a terminal, what a pipe gives.
func TestConfigOutputDetailedEqualsLegacy(t *testing.T) {
	t.Run("status", func(t *testing.T) {
		fakeStatus(t, dockerUp, map[int]string{7777: "up", 7778: "up"})
		piped, _, err := run(t, statusCmd())
		if err != nil {
			t.Fatal(err)
		}
		setConfigOutput(t, "detailed")
		onATerminal(t)
		got, _, _ := run(t, statusCmd())
		if got != piped || !strings.Contains(got, "state:") {
			t.Errorf("config output=detailed differs from piped:\n%q\n%q", got, piped)
		}
		setConfigOutput(t, "simple")
		if simple, _, _ := run(t, statusCmd()); strings.Contains(simple, "state:") {
			t.Errorf("config output=simple gave the detailed form:\n%s", simple)
		}
	})
	t.Run("validate", func(t *testing.T) {
		good := writeManifest(t, goodManifest, map[string]string{"index.html": "x"})
		piped, _, _ := run(t, manifestValidateCmd(), good)
		setConfigOutput(t, "detailed")
		onATerminal(t)
		if got, _, _ := run(t, manifestValidateCmd(), good); got != piped || !strings.Contains(got, ": ok\n") {
			t.Errorf("got %q want %q", got, piped)
		}
	})
	t.Run("init", func(t *testing.T) {
		wd := initDir(t)
		piped, _, err := run(t, initCmd(), "--app", "demo")
		if err != nil {
			t.Fatal(err)
		}
		setConfigOutput(t, "detailed")
		onATerminal(t)
		got, _, err := run(t, initCmd(), "--app", "demo", "--force")
		if err != nil || got != piped || !strings.Contains(got, "wrote "+filepath.Join(wd, "qooq.yaml")) {
			t.Errorf("err=%v got %q want %q", err, got, piped)
		}
	})
	t.Run("up", func(t *testing.T) {
		fakeUp(t, &upFake{})
		piped, _, err := run(t, upCmd())
		if err != nil {
			t.Fatal(err)
		}
		setConfigOutput(t, "detailed")
		onATerminal(t)
		got, _, err := run(t, upCmd())
		if err != nil || got != piped {
			t.Errorf("err=%v\n got %q\nwant %q", err, got, piped)
		}
		// The environment still beats the config file.
		setConfigOutput(t, "simple")
		t.Setenv("QOOQ_OUTPUT", "detailed")
		if got, _, _ := run(t, upCmd()); got != piped {
			t.Errorf("QOOQ_OUTPUT did not beat config: %q", got)
		}
	})
}

// NO_COLOR removes every escape from the minimal form of the other commands too.
func TestNoColorForUpValidateInit(t *testing.T) {
	check := func(label, out string) {
		t.Helper()
		if strings.Contains(out, "\x1b[") || !strings.Contains(out, "✓") {
			t.Errorf("%s: want plain marks, got %q", label, out)
		}
	}
	fakeUp(t, &upFake{})
	onATerminal(t)
	t.Setenv("NO_COLOR", "1")
	out, _, _ := run(t, upCmd())
	check("up", out)

	good := writeManifest(t, goodManifest, map[string]string{"index.html": "x"})
	out, _, _ = run(t, manifestValidateCmd(), good)
	check("validate", out)

	initDir(t)
	out, _, err := run(t, initCmd(), "--app", "demo")
	if err != nil {
		t.Fatal(err)
	}
	check("init", out)
	// Without NO_COLOR the same lines are coloured (so the check above can fail).
	t.Setenv("NO_COLOR", "")
	out, _, _ = run(t, initCmd(), "--app", "demo", "--force")
	if !strings.Contains(out, "\x1b[") {
		t.Errorf("init without NO_COLOR has no colour: %q", out)
	}
}

// A mistyped QOOQ_OUTPUT warns once, on stderr, on a terminal, and falls back to the short form;
// a pipe stays silent and unchanged.
func TestBadQooqOutputWarnsOnATerminalOnly(t *testing.T) {
	fakeStatus(t, dockerUp, map[int]string{7777: "up", 7778: "up"})
	t.Setenv("QOOQ_OUTPUT", "verbose")
	pipedOut, pipedErr, _ := run(t, statusCmd())
	if pipedErr != "" || !strings.Contains(pipedOut, "state:") {
		t.Errorf("piped: stderr=%q out=%q", pipedErr, pipedOut)
	}
	onATerminal(t)
	t.Setenv("QOOQ_OUTPUT", "verbose")
	out, errs, _ := run(t, statusCmd())
	if !strings.Contains(errs, "warning:") || !strings.Contains(errs, "QOOQ_OUTPUT") || strings.Contains(out, "state:") {
		t.Errorf("tty: stderr=%q out=%q", errs, out)
	}
}
