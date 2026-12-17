package main

import (
	"io"
	"os"
	"regexp"
	"strings"
	"testing"
)

var (
	ttySize     = regexp.MustCompile(`\d+ B\b`)
	elapsedTime = regexp.MustCompile(`\b\d+(\.\d+)?(ms|s)\b`)
	ansiCode    = regexp.MustCompile("\x1b\\[[0-9;]*[A-Za-z]")
)

// Piped, the output is byte for byte what it was before the terminal forms
// existed, whichever mode is chosen and however.
func TestPipedDeployOutputIsUnchanged(t *testing.T) {
	modes := []struct {
		name, env, config string
		args              []string
	}{
		{name: "default"},
		{name: "QOOQ_OUTPUT=detailed", env: "detailed"},
		{name: "QOOQ_OUTPUT=simple", env: "simple"},
		{name: "-v", args: []string{"-v"}},
		{name: "config output detailed", config: "detailed"},
		// Bad values fall back to simple; piped, not even a warning is added.
		{name: "QOOQ_OUTPUT=loud", env: "loud"},
		{name: "config output loud", config: "loud"},
	}
	for _, m := range modes {
		for _, tc := range goldenCases {
			t.Run(m.name+"/"+tc.name, func(t *testing.T) {
				t.Setenv("QOOQ_OUTPUT", m.env)
				t.Setenv("NO_COLOR", "")
				t.Setenv("TERM", "xterm-256color")
				home := ""
				if m.config != "" {
					// Written by hand, as someone editing config.yaml would.
					home = t.TempDir()
					if err := os.WriteFile(configPath(home), []byte("output: "+m.config+"\n"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				out, errs := deployForOutput(t, tc, home, m.args...)
				if out != tc.stdout {
					t.Errorf("stdout changed:\n got %q\nwant %q", out, tc.stdout)
				}
				if errs != tc.stderr {
					t.Errorf("stderr changed:\n got %q\nwant %q", errs, tc.stderr)
				}
			})
		}
	}
}

// onATerminal makes stdout and stderr count as terminals, without the
// spinner (its frames depend on timing).
func onATerminal(t *testing.T) {
	t.Helper()
	oldTTY, oldSpin := isTerminal, spinnerEnabled
	isTerminal = func(io.Writer) bool { return true }
	spinnerEnabled = false
	t.Cleanup(func() { isTerminal, spinnerEnabled = oldTTY, oldSpin })
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("QOOQ_OUTPUT", "")
}

// normalize strips colour and replaces sizes and times, which vary.
func normalize(s string) string {
	s = ansiCode.ReplaceAllString(s, "")
	s = ttySize.ReplaceAllString(s, "N B")
	return elapsedTime.ReplaceAllString(s, "T")
}

func TestTerminalSimpleRender(t *testing.T) {
	onATerminal(t)
	out, errs := deployForOutput(t, goldenCases[0], "")
	if out != "" {
		t.Errorf("on a terminal the stdout table repeats the result:\n%s", out)
	}
	want := "! not uploading 1 env file(s): .env — store them with `qooq secret import` and reference ${secret.NAME} in qooq.yaml (or declare inputs: and use `qooq watch set-input site`)\n" +
		"✓ packed 1 files · N B\n" +
		"✓ created site\n" +
		"✓ uploaded revision abc1234\n" +
		"✓ built and running · T\n" +
		"\n" +
		"deployed: http://192.168.0.5:19001  (T)\n"
	if got := normalize(errs); got != want {
		t.Errorf("simple terminal render:\n got %q\nwant %q", got, want)
	}
	if strings.Contains(errs, "127.0.0.1") || strings.Contains(errs, "WATCHER") || strings.Contains(errs, "status:") {
		t.Errorf("internal address or status lines on the terminal:\n%s", errs)
	}
	if !strings.Contains(errs, ansiBold+"deployed: "+ansiReset) || !strings.Contains(errs, ansiGreen+"✓"+ansiReset) {
		t.Errorf("deployed: is not bold or ✓ is not green: %q", errs)
	}
}

func TestTerminalDetailedRender(t *testing.T) {
	onATerminal(t)
	_, errs := deployForOutput(t, goldenCases[0], "", "-v")
	want := "\n" +
		"  qooq ▸ site → this machine (qooq-watcher at http://WATCHER)\n" +
		"\n" +
		"  ! not uploading 1 env file(s): .env — store them with `qooq secret import` and reference ${secret.NAME} in qooq.yaml (or declare inputs: and use `qooq watch set-input site`)\n" +
		"  ✓ Packed     1 files · N B\n" +
		"  ✓ Created    site\n" +
		"  ✓ Uploaded   revision abc1234\n" +
		"  ✓ Built      T\n" +
		"  ✓ Running    site\n" +
		"\n" +
		"  ➜ deployed: http://192.168.0.5:19001  (T)\n" +
		"\n" +
		"  logs      qooq watch logs site\n" +
		"  redeploy  qooq deploy " + "DIR" + "\n"
	got := normalize(errs)
	// The redeploy hint names the directory as given, a temp dir here.
	got = regexp.MustCompile(`qooq deploy \S+\n$`).ReplaceAllString(got, "qooq deploy DIR\n")
	if got != want {
		t.Errorf("detailed terminal render:\n got %q\nwant %q", got, want)
	}
}

func TestTerminalFailureRender(t *testing.T) {
	onATerminal(t)
	_, errs := deployForOutput(t, goldenCases[1], "")
	want := "✓ packed 1 files · N B\n" +
		"✓ created site\n" +
		"✓ uploaded revision abc1234\n" +
		"✗ build failed · T\n" +
		"\n" +
		"deploy failed: RUN npm ci: exit code 1\n" +
		"--- last lines of the build output ---\n" +
		"Step 1/2 : FROM node\nnpm ERR! missing package-lock.json\n" +
		"error: deploy of site failed — full build output: `qooq watch build-log site`\n"
	if got := normalize(errs); got != want {
		t.Errorf("failure terminal render:\n got %q\nwant %q", got, want)
	}
	if !strings.Contains(errs, ansiRed+"✗"+ansiReset) {
		t.Errorf("✗ is not red: %q", errs)
	}
}

func TestTerminalRespectsNoColor(t *testing.T) {
	onATerminal(t)
	t.Setenv("NO_COLOR", "1")
	for _, args := range [][]string{nil, {"-v"}} {
		_, errs := deployForOutput(t, goldenCases[0], "", args...)
		if strings.Contains(errs, "\x1b") {
			t.Errorf("NO_COLOR set, output %v has escape codes: %q", args, errs)
		}
		if !strings.Contains(errs, "deployed: http://192.168.0.5:19001") {
			t.Errorf("NO_COLOR output lost the result: %q", errs)
		}
	}
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "dumb")
	if _, errs := deployForOutput(t, goldenCases[0], ""); strings.Contains(errs, "\x1b") {
		t.Errorf("TERM=dumb, output has escape codes: %q", errs)
	}
}

// Piped output never gets a spinner or colour, even with both allowed.
func TestPipedOutputHasNoEscapes(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("QOOQ_OUTPUT", "detailed")
	_, errs := deployForOutput(t, goldenCases[0], "")
	if strings.ContainsAny(errs, "\x1b\r") {
		t.Errorf("piped output has escape codes: %q", errs)
	}
}

// --verbose (either way) > QOOQ_OUTPUT > qooq config set output > simple.
func TestDeployOutputModePrecedence(t *testing.T) {
	home := t.TempDir()
	t.Setenv("QOOQ_HOME", home)
	mode := func(args ...string) string {
		t.Helper()
		cmd := deployDirCmd()
		if err := cmd.ParseFlags(args); err != nil {
			t.Fatal(err)
		}
		m, w := deployOutputMode(cmd)
		if w != "" {
			t.Fatalf("unexpected warning: %s", w)
		}
		return m
	}
	t.Setenv("QOOQ_OUTPUT", "")
	if got := mode(); got != outputSimple {
		t.Errorf("default = %s, want simple", got)
	}
	if err := saveLocalConfig(home, localConfig{Output: outputDetailed}); err != nil {
		t.Fatal(err)
	}
	if got := mode(); got != outputDetailed {
		t.Errorf("config detailed = %s", got)
	}
	t.Setenv("QOOQ_OUTPUT", "simple")
	if got := mode(); got != outputSimple {
		t.Errorf("env simple over config detailed = %s", got)
	}
	if got := mode("-v"); got != outputDetailed {
		t.Errorf("-v over env simple = %s", got)
	}
	t.Setenv("QOOQ_OUTPUT", "detailed")
	if got := mode("--verbose=false"); got != outputSimple {
		t.Errorf("--verbose=false over env detailed = %s", got)
	}
	// A value it does not know is a warning and simple, never an error:
	// it is a display preference.
	t.Setenv("QOOQ_OUTPUT", "loud")
	if m, w := deployOutputMode(deployDirCmd()); m != outputSimple || !strings.Contains(w, "QOOQ_OUTPUT") {
		t.Errorf("bad QOOQ_OUTPUT: mode %s, warning %q", m, w)
	}
	t.Setenv("QOOQ_OUTPUT", "")
	if err := os.WriteFile(configPath(home), []byte("output: loud\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if m, w := deployOutputMode(deployDirCmd()); m != outputSimple || !strings.Contains(w, "config.yaml") {
		t.Errorf("bad config output: mode %s, warning %q", m, w)
	}
}

func TestConfigSetOutput(t *testing.T) {
	home := t.TempDir()
	t.Setenv("QOOQ_HOME", home)
	run := func(args ...string) error {
		cmd := configCmd()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(args)
		return cmd.Execute()
	}
	if err := run("set", "output", "detailed"); err != nil {
		t.Fatal(err)
	}
	if c, _ := loadLocalConfig(home); c.Output != outputDetailed {
		t.Fatalf("output = %q after set", c.Output)
	}
	if err := run("set", "output", "fancy"); err == nil {
		t.Fatal("output fancy accepted")
	}
	// Written by hand, a bad value loads (qooq up reads this file and must
	// still start the daemons) and is reported as a warning.
	if err := os.WriteFile(configPath(home), []byte("access: local\noutput: fancy\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := loadLocalConfig(home)
	if err != nil || c.access() != accessLocal || c.outputProblem() == "" {
		t.Fatalf("hand-written bad output: %+v, %v, problem %q", c, err, c.outputProblem())
	}
	if err := run("unset", "output"); err != nil {
		t.Fatal(err)
	}
	if c, _ := loadLocalConfig(home); c.Output != "" {
		t.Fatalf("output = %q after unset", c.Output)
	}
}

// A QOOQ_OUTPUT it does not know is one warning line on a terminal, then the
// simple form.
func TestTerminalWarnsAboutABadOutputMode(t *testing.T) {
	onATerminal(t)
	t.Setenv("QOOQ_OUTPUT", "loud")
	_, errs := deployForOutput(t, goldenCases[0], "")
	first, _, _ := strings.Cut(normalize(errs), "\n")
	if !strings.HasPrefix(first, "warning: QOOQ_OUTPUT=\"loud\"") {
		t.Errorf("first line %q, want the warning", first)
	}
	if !strings.Contains(errs, "built and running") || strings.Contains(errs, "Built ") {
		t.Errorf("want the simple form after the warning: %q", errs)
	}
}
