package main

// The minimal terminal form of `qooq up`, `status`, `manifest validate` and
// `init`, and the proof that nothing else moved: piped output, and -v or
// QOOQ_OUTPUT=detailed on a terminal, are the lines these commands printed
// before the minimal form existed. The "legacy" strings below were written
// from that code and cross-checked by diffing the old and new binaries run
// piped; scripts, agents and the skill parse them.

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

var freeSpace = regexp.MustCompile(`[0-9.]+ [KMGT]?i?B free`)

// run executes cmd with args and returns what it wrote to stdout and stderr.
func run(t *testing.T, cmd *cobra.Command, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var o, e bytes.Buffer
	cmd.SilenceUsage, cmd.SilenceErrors = true, true // main's root command sets both
	cmd.SetOut(&o)
	cmd.SetErr(&e)
	cmd.SetArgs(args)
	err = cmd.Execute()
	return o.String(), e.String(), err
}

// ---- status ---------------------------------------------------------------

func fakeStatus(t *testing.T, engine engineReport, up map[int]string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("QOOQ_HOME", home)
	t.Setenv("QOOQ_LOW_DISK_WARN", "")
	oldProbe, oldH, oldL := probeEngineFn, daemonHealthyFn, daemonListeningFn
	probeEngineFn = func(func(string) string) engineReport { return engine }
	daemonHealthyFn = func(d daemon) bool { return up[d.port] == "up" }
	daemonListeningFn = func(port int) bool { return up[port] == "stuck" }
	t.Cleanup(func() { probeEngineFn, daemonHealthyFn, daemonListeningFn = oldProbe, oldH, oldL })
	withHostOS(t, "darwin")
	return home
}

var dockerUp = engineReport{cli: "docker", state: engineRunning, version: "27.0.1", rootDir: "/var/lib/docker"}

func TestStatusPipedAndDetailedAreUnchanged(t *testing.T) {
	home := fakeStatus(t, dockerUp, map[int]string{7777: "up", 7778: "stuck"})
	want := func(home string) string {
		return "state: " + home + "\n\n" +
			"docker         running (27.0.1)\n" +
			"qooqd          :7777  up\n" +
			"qooq-watcher   :7778  listening but not answering health checks\n" +
			"disk           qooq state (" + home + "): N free\n" +
			"disk           docker data: inside the docker VM, not measured here (`docker system df` shows what uses it)\n" +
			"\nstart them with: qooq up\n"
	}
	// Piped.
	out, errs, err := run(t, statusCmd())
	if err != nil || errs != "" {
		t.Fatalf("err=%v stderr=%q", err, errs)
	}
	if got := freeSpace.ReplaceAllString(out, "N free"); got != want(home) {
		t.Errorf("piped:\n got %q\nwant %q", got, want(home))
	}
	// -v, and QOOQ_OUTPUT=detailed, on a terminal: the same lines.
	onATerminal(t)
	vOut, _, _ := run(t, statusCmd(), "-v")
	if vOut != out {
		t.Errorf("-v on a terminal differs from piped:\n%q\n%q", vOut, out)
	}
	t.Setenv("QOOQ_OUTPUT", "detailed")
	eOut, _, _ := run(t, statusCmd())
	if eOut != out {
		t.Errorf("QOOQ_OUTPUT=detailed on a terminal differs from piped:\n%q\n%q", eOut, out)
	}
}

func TestStatusSimple(t *testing.T) {
	for _, tc := range []struct {
		name   string
		engine engineReport
		up     map[int]string
		low    string
		want   string
	}{
		{"nothing up", dockerUp, nil, "",
			"✓ docker         running\n✗ qooqd          down\n✗ qooq-watcher   down\n✓ disk           N free\n\nqooq is not running — start it with: qooq up\n"},
		{"all up", dockerUp, map[int]string{7777: "up", 7778: "up"}, "",
			"✓ docker         running\n✓ qooqd          running\n✓ qooq-watcher   running\n✓ disk           N free\n\nqooq is running\n"},
		{"unhealthy", dockerUp, map[int]string{7777: "up", 7778: "stuck"}, "",
			"✓ docker         running\n✓ qooqd          running\n! qooq-watcher   not answering\n✓ disk           N free\n\nqooq is not running — start it with: qooq up\n"},
		{"low disk", dockerUp, map[int]string{7777: "up", 7778: "up"}, "1000000TiB",
			"✓ docker         running\n✓ qooqd          running\n✓ qooq-watcher   running\n! disk           N free — free up space: docker system prune\n\nqooq is running\n"},
		{"docker down", engineReport{cli: "docker", state: engineNotRunning, advice: engineDownError("docker", "darwin", "Cannot connect to the Docker daemon")},
			map[int]string{7777: "up", 7778: "up"}, "",
			"✗ docker         not running\n  docker is installed but not responding — start Docker Desktop or OrbStack and try again docker said: Cannot connect to the Docker daemon\n" +
				"✓ qooqd          running\n✓ qooq-watcher   running\n✓ disk           N free\n\nqooq is running, but docker is not — apps cannot build or run until it is\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeStatus(t, tc.engine, tc.up)
			onATerminal(t)
			if tc.low != "" {
				t.Setenv("QOOQ_LOW_DISK_WARN", tc.low)
			}
			out, errs, err := run(t, statusCmd())
			if err != nil || errs != "" {
				t.Fatalf("err=%v stderr=%q", err, errs)
			}
			got := normalize(freeSpace.ReplaceAllString(out, "N free"))
			if got != tc.want {
				t.Errorf("got:\n%s\nwant:\n%s", got, tc.want)
			}
			if strings.Contains(out, "state:") || strings.Contains(out, ":7777") {
				t.Errorf("simple form leaks the detailed lines:\n%s", out)
			}
		})
	}
}

func TestStatusSimpleColours(t *testing.T) {
	fakeStatus(t, dockerUp, map[int]string{7777: "up"})
	onATerminal(t)
	out, _, _ := run(t, statusCmd())
	for _, c := range []string{ansiGreen + "✓" + ansiReset, ansiRed + "✗" + ansiReset} {
		if !strings.Contains(out, c) {
			t.Errorf("no %q in %q", c, out)
		}
	}
	t.Setenv("NO_COLOR", "1")
	if out, _, _ := run(t, statusCmd()); strings.Contains(out, "\x1b[") {
		t.Errorf("NO_COLOR still got escapes: %q", out)
	}
}

// ---- manifest validate ----------------------------------------------------

func writeManifest(t *testing.T, manifestBody string, files map[string]string) string {
	t.Helper()
	t.Setenv("QOOQ_HOME", t.TempDir())
	dir := t.TempDir()
	files["qooq.yaml"] = manifestBody
	writeFiles(t, dir, files)
	return filepath.Join(dir, "qooq.yaml")
}

const goodManifest = "version: 1\napp: site\nbuild:\n  template: static-nginx\nrun:\n  ports: [\"auto:80\"]\n"

const badManifest = "version: 1\napp: x\nservcies:\n  a: 1\nrun:\n  evn:\n    A: b\nbuild:\n  templte: x\n"

func TestValidatePipedAndDetailedAreUnchanged(t *testing.T) {
	good := writeManifest(t, goodManifest, map[string]string{"index.html": "x"})
	wantOK := good + ": ok\n  app:         site\n  build:       template static-nginx\n  ports:       [auto:80]\n"
	bad := writeManifest(t, badManifest, map[string]string{"index.html": "x"})

	check := func(label string, extra ...string) {
		t.Helper()
		out, errs, err := run(t, manifestValidateCmd(), append([]string{good}, extra...)...)
		if err != nil || errs != "" || out != wantOK {
			t.Errorf("%s ok case: err=%v stderr=%q\n got %q\nwant %q", label, err, errs, out, wantOK)
		}
		out, errs, err = run(t, manifestValidateCmd(), append([]string{bad}, extra...)...)
		wantErr := bad + `: unknown top-level key "servcies" — did you mean "services"? (known keys: app, build, description, domain, health, ingress, inputs, limits, network, policy, requests, run, services, version); ` +
			`unknown key "run.evn" (line 6) — did you mean "env"? (known keys under run: command, env, env_file, files, ports, volumes); ` +
			`unknown key "build.templte" (line 9) — did you mean "template"? (known keys under build: artifact, command, context, dockerfile, template, template_vars)`
		if out != "" || errs != "" || err == nil || err.Error() != wantErr {
			t.Errorf("%s bad case: out=%q stderr=%q\n err=%v\nwant %q", label, out, errs, err, wantErr)
		}
	}
	check("piped")
	onATerminal(t)
	check("-v on a terminal", "-v")
	t.Setenv("QOOQ_OUTPUT", "detailed")
	check("QOOQ_OUTPUT=detailed")
}

func TestValidateSimple(t *testing.T) {
	onATerminal(t)
	good := writeManifest(t, goodManifest, map[string]string{"index.html": "x"})
	out, errs, err := run(t, manifestValidateCmd(), good)
	if err != nil || errs != "" {
		t.Fatalf("err=%v stderr=%q", err, errs)
	}
	if want := "✓ " + good + " is valid\n  site · static-nginx · port auto:80\n"; normalize(out) != want {
		t.Errorf("got %q want %q", normalize(out), want)
	}

	// Several ports, a Dockerfile, no app name: parts that are missing are left out.
	multi := writeManifest(t, "version: 1\nbuild:\n  dockerfile: Dockerfile\nrun:\n  ports: [\"80\", \"8080:81\"]\n", map[string]string{"Dockerfile": "FROM scratch\n"})
	out, _, err = run(t, manifestValidateCmd(), multi)
	if err != nil {
		t.Fatal(err)
	}
	if want := "✓ " + multi + " is valid\n  Dockerfile · ports 80, 8080:81\n"; normalize(out) != want {
		t.Errorf("got %q want %q", normalize(out), want)
	}

	bad := writeManifest(t, badManifest, map[string]string{"index.html": "x"})
	out, errs, err = run(t, manifestValidateCmd(), bad)
	var code exitCode
	if !errors.As(err, &code) || code != 1 {
		t.Fatalf("err = %v, want exit status 1", err)
	}
	want := "✗ " + bad + `: unknown top-level key "servcies" — did you mean "services"?` + "\n" +
		"✗ " + bad + ` line 6: unknown key "run.evn" — did you mean "env"?` + "\n" +
		"✗ " + bad + ` line 9: unknown key "build.templte" — did you mean "template"?` + "\n"
	if out != "" || normalize(errs) != want {
		t.Errorf("stdout=%q\n got %q\nwant %q", out, normalize(errs), want)
	}
	if strings.Contains(errs, "known keys") {
		t.Errorf("the key list is still there: %q", errs)
	}
}

func TestShortManifestErrors(t *testing.T) {
	for _, tc := range []struct {
		msg  string
		want []string
	}{
		{`something else: entirely; with a semicolon`, []string{"f.yaml: something else: entirely; with a semicolon"}},
		{`unknown key "run.evn" (line 3) — did you mean "env"? (known keys under run: command, env)`, []string{`f.yaml line 3: unknown key "run.evn" — did you mean "env"?`}},
		{`unknown key "services.db.vesion" (line 5) (known keys under services.<name>: type, version)`, []string{`f.yaml line 5: unknown key "services.db.vesion"`}},
		{`unknown top-level key "x" (known keys: app, build); unknown key "run.y" (line 2) (known keys under run: env)`,
			[]string{`f.yaml: unknown top-level key "x"`, `f.yaml line 2: unknown key "run.y"`}},
	} {
		if got := shortManifestErrors("f.yaml", tc.msg); strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
			t.Errorf("%q\n got %q\nwant %q", tc.msg, got, tc.want)
		}
	}
}

// ---- init -----------------------------------------------------------------

func initDir(t *testing.T) string {
	t.Helper()
	t.Setenv("QOOQ_HOME", t.TempDir())
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"index.html": "<h1>hi</h1>"})
	t.Chdir(dir)
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return wd
}

func TestInitPipedAndDetailedAreUnchanged(t *testing.T) {
	wd := initDir(t)
	want := "wrote " + filepath.Join(wd, "qooq.yaml") + "\n  detected: static\n    - index.html at the repo root, serving it with nginx\n\n" +
		"Read it before deploying — the guesses are marked in the file.\nThen: qooq manifest validate " + filepath.Join(wd, "qooq.yaml") + "\n"
	out, _, err := run(t, initCmd(), "--app", "demo")
	if err != nil || out != want {
		t.Fatalf("piped: err=%v\n got %q\nwant %q", err, out, want)
	}
	onATerminal(t)
	if out, _, err := run(t, initCmd(), "--app", "demo", "--force", "-v"); err != nil || out != want {
		t.Errorf("-v on a terminal: err=%v\n got %q\nwant %q", err, out, want)
	}
	t.Setenv("QOOQ_OUTPUT", "detailed")
	if out, _, err := run(t, initCmd(), "--app", "demo", "--force"); err != nil || out != want {
		t.Errorf("QOOQ_OUTPUT=detailed: err=%v\n got %q\nwant %q", err, out, want)
	}
}

func TestInitSimple(t *testing.T) {
	wd := initDir(t)
	onATerminal(t)
	out, _, err := run(t, initCmd(), "--app", "demo")
	if err != nil {
		t.Fatal(err)
	}
	want := "✓ wrote qooq.yaml (detected: static site, served by nginx)\n\ncheck the guesses marked in the file, then: qooq deploy .\n"
	if normalize(out) != want {
		t.Errorf("got %q want %q", normalize(out), want)
	}
	if _, err := os.Stat(filepath.Join(wd, "qooq.yaml")); err != nil {
		t.Error(err)
	}
	// A directory argument: the file is named relative to here, and the next
	// step points at that directory.
	sub := filepath.Join(wd, "sub")
	writeFiles(t, sub, map[string]string{"index.html": "x"})
	out, _, err = run(t, initCmd(), "sub")
	if err != nil {
		t.Fatal(err)
	}
	want = "✓ wrote " + filepath.Join("sub", "qooq.yaml") + " (detected: static site, served by nginx)\n\ncheck the guesses marked in the file, then: qooq deploy sub\n"
	if normalize(out) != want {
		t.Errorf("got %q want %q", normalize(out), want)
	}
	// Refusing to overwrite is still the same error.
	if _, _, err := run(t, initCmd()); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("err = %v", err)
	}
}

// ---- up -------------------------------------------------------------------

type upFake struct {
	running   map[string]bool // by daemon name, before this run
	dockerErr error
	portBusy  bool
	noToken   bool // an already-running daemon answers without a token
	startErr  error
}

func fakeUp(t *testing.T, f *upFake) {
	t.Helper()
	t.Setenv("QOOQ_HOME", t.TempDir())
	t.Setenv("QOOQ_OUTPUT", "")
	oldH, oldD, oldS, oldT, oldP, oldR := daemonHealthyFn, checkDockerFn, startDaemonFn, openWithoutTokenFn, ingressPortBusyFn, rootlessCannotPublishFn
	daemonHealthyFn = func(d daemon) bool { return f.running[d.name] }
	checkDockerFn = func() (string, error) { return "", f.dockerErr }
	// Says what the real startDaemon says; that is pinned in TestStartDaemonReports.
	startDaemonFn = func(_ string, d daemon, _ []string, out io.Writer) (bool, error) {
		if f.startErr != nil {
			return false, f.startErr
		}
		if out == nil {
			out = io.Discard
		}
		if f.running[d.name] {
			fmt.Fprintf(out, "already running  %-14s :%d\n", d.name, d.port)
			return true, nil
		}
		fmt.Fprintf(out, "started          %-14s :%d\n", d.name, d.port)
		return false, nil
	}
	openWithoutTokenFn = func(daemon) bool { return f.noToken }
	ingressPortBusyFn = func(localConfig, int) bool { return f.portBusy }
	rootlessCannotPublishFn = func(localConfig, int) bool { return false }
	t.Cleanup(func() {
		daemonHealthyFn, checkDockerFn, startDaemonFn, openWithoutTokenFn, ingressPortBusyFn, rootlessCannotPublishFn = oldH, oldD, oldS, oldT, oldP, oldR
	})
}

func upLegacy(home string) string {
	return "started          qooqd          :7777\n" +
		"started          qooq-watcher   :7778\n" +
		"\nurls:   http://<name>.localhost   (port: qooq config set ingress.port <n>)\n" +
		"access: lan — this machine and devices on the same network can open your apps (this machine only: qooq config set access local)\n" +
		"\nstate:  " + home + "\n" +
		"logs:   " + filepath.Join(home, "<daemon>.log") + "\n" +
		"\nnext:   qooq deploy .                     # deploy the project in this folder\n" +
		"        qooq skill install qooq-deploy    # let your AI agent deploy (--agent codex|cursor)\n" +
		"        qooq service install              # start qooq automatically at login\n" +
		"        qooq watch ls                     # what is deployed\n"
}

func TestUpPipedAndDetailedAreUnchanged(t *testing.T) {
	fakeUp(t, &upFake{})
	home := os.Getenv("QOOQ_HOME")
	want := upLegacy(home)
	out, errs, err := run(t, upCmd())
	if err != nil || errs != "" || out != want {
		t.Fatalf("piped: err=%v stderr=%q\n got %q\nwant %q", err, errs, out, want)
	}
	onATerminal(t)
	if out, _, err := run(t, upCmd(), "-v"); err != nil || out != want {
		t.Errorf("-v on a terminal: err=%v\n got %q\nwant %q", err, out, want)
	}
	t.Setenv("QOOQ_OUTPUT", "detailed")
	if out, _, err := run(t, upCmd()); err != nil || out != want {
		t.Errorf("QOOQ_OUTPUT=detailed: err=%v\n got %q\nwant %q", err, out, want)
	}
}

// Already running, with a port in use and no token: the notes and the
// restart line, as they were.
func TestUpPipedNotesAreUnchanged(t *testing.T) {
	fakeUp(t, &upFake{running: map[string]bool{"qooqd": true, "qooq-watcher": true}, noToken: true, portBusy: true})
	home := os.Getenv("QOOQ_HOME")
	want := "already running  qooqd          :7777\n" +
		"already running  qooq-watcher   :7778\n" +
		"\nnote: the running qooq has no API token (started by an older version); turn authentication on with: qooq down && qooq up\n" +
		"\nqooq was already running with the settings it started with; changed ones apply after: qooq down && qooq up\n" +
		"\nstate:  " + home + "\n" +
		"logs:   " + filepath.Join(home, "<daemon>.log") + "\n" +
		"\nnext:   qooq deploy .                     # deploy the project in this folder\n" +
		"        qooq skill install qooq-deploy    # let your AI agent deploy (--agent codex|cursor)\n" +
		"        qooq service install              # start qooq automatically at login\n" +
		"        qooq watch ls                     # what is deployed\n"
	out, _, err := run(t, upCmd())
	if err != nil || out != want {
		t.Fatalf("err=%v\n got %q\nwant %q", err, out, want)
	}

	// Not running yet, port taken: the note comes first, then the rest.
	fakeUp(t, &upFake{portBusy: true})
	home = os.Getenv("QOOQ_HOME")
	out, _, _ = run(t, upCmd())
	wantNote := "note: port 80 is in use by another program, so apps are reached at IP:port this time.\n" +
		"      to use <name>.localhost, pick a free port: qooq config set ingress.port 8080\n" +
		"started          qooqd          :7777\n" +
		"started          qooq-watcher   :7778\n" +
		"\nurls:   http://<this machine's IP>:<port>   (names instead: qooq config set ingress.port 80)\n"
	if !strings.HasPrefix(out, wantNote) {
		t.Errorf("port-in-use note:\n got %q\nwant prefix %q", out, wantNote)
	}
}

func TestUpSimpleFreshStart(t *testing.T) {
	fakeUp(t, &upFake{})
	onATerminal(t)
	out, errs, err := run(t, upCmd())
	if err != nil || errs != "" {
		t.Fatalf("err=%v stderr=%q", err, errs)
	}
	want := "✓ docker running\n✓ qooqd started\n✓ qooq-watcher started\n! apps are reachable from other devices on your network — local only: qooq config set access local\n\nqooq is ready (T)\nnext: qooq deploy .\n"
	if got := normalize(out); got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
	if !strings.Contains(out, ansiGreen+"✓"+ansiReset) {
		t.Errorf("✓ is not green: %q", out)
	}
}

func TestUpSimpleAlreadyRunning(t *testing.T) {
	fakeUp(t, &upFake{running: map[string]bool{"qooqd": true, "qooq-watcher": true}})
	onATerminal(t)
	out, _, err := run(t, upCmd())
	if err != nil {
		t.Fatal(err)
	}
	if want := "✓ qooq is already running\n! apps are reachable from other devices on your network — local only: qooq config set access local\n\nnext: qooq deploy .\n"; normalize(out) != want {
		t.Errorf("got %q want %q", normalize(out), want)
	}
	// Only the watcher was down: it is started, and the rows say so.
	fakeUp(t, &upFake{running: map[string]bool{"qooqd": true}})
	out, _, _ = run(t, upCmd())
	if want := "✓ docker running\n✓ qooqd running\n✓ qooq-watcher started\n! apps are reachable from other devices on your network — local only: qooq config set access local\n\nqooq is ready (T)\nnext: qooq deploy .\n"; normalize(out) != want {
		t.Errorf("got %q want %q", normalize(out), want)
	}
}

func TestUpSimpleWarningsAreOneLineEach(t *testing.T) {
	fakeUp(t, &upFake{portBusy: true})
	onATerminal(t)
	out, _, err := run(t, upCmd())
	if err != nil {
		t.Fatal(err)
	}
	want := "✓ docker running\n✓ qooqd started\n✓ qooq-watcher started\n" +
		"! port 80 is in use by another program, so apps are reached at IP:port (change it: qooq config set ingress.port 8080)\n" +
		"! apps are reachable from other devices on your network — local only: qooq config set access local\n" +
		"\nqooq is ready (T)\nnext: qooq deploy .\n"
	if got := normalize(out); got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}

	fakeUp(t, &upFake{running: map[string]bool{"qooqd": true, "qooq-watcher": true}, noToken: true})
	out, _, _ = run(t, upCmd(), "--qooqd-arg", "-build-cache-max=1g")
	want = "✓ qooq is already running\n" +
		"! the running qooq has no API token (started by an older version); turn authentication on with: qooq down && qooq up\n" +
		"! qooq was already running with the settings it started with; changed ones apply after: qooq down && qooq up\n" +
		"! apps are reachable from other devices on your network — local only: qooq config set access local\n" +
		"\nnext: qooq deploy .\n"
	if got := normalize(out); got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

// Failures are the same errors, on stderr, with nothing half-printed on
// stdout beyond the rows already earned.
func TestUpSimpleFailuresKeepTheirText(t *testing.T) {
	fakeUp(t, &upFake{dockerErr: errors.New("docker is installed but not running")})
	onATerminal(t)
	out, _, err := run(t, upCmd())
	if err == nil || err.Error() != "docker is installed but not running" || out != "" {
		t.Errorf("docker down: err=%v out=%q", err, out)
	}
	fakeUp(t, &upFake{startErr: errors.New("qooqd did not become healthy within 30s")})
	out, _, err = run(t, upCmd())
	if err == nil || err.Error() != "qooqd did not become healthy within 30s" || normalize(out) != "✓ docker running\n" {
		t.Errorf("start failed: err=%v out=%q", err, out)
	}
}

// startDaemon's own lines, which the detailed form keeps and the minimal one
// replaces with rows.
func TestStartDaemonReports(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) }))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	d := daemon{name: "qooqd", binary: "qooqd", port: port, healthPath: "/v1/healthz"}

	var out bytes.Buffer
	was, err := startDaemon(t.TempDir(), d, nil, &out)
	if err != nil || !was || out.String() != fmt.Sprintf("already running  qooqd          :%d\n", port) {
		t.Errorf("was=%v err=%v out=%q", was, err, out.String())
	}
	if was, err = startDaemon(t.TempDir(), d, nil, nil); err != nil || !was {
		t.Errorf("quiet: was=%v err=%v", was, err)
	}
}

// The real startDaemon, not the fake's copy of its words: launches a stand-in
// daemon binary that only drops a flag file, and answers health once the flag
// is there. The line is what the detailed form prints.
func TestStartDaemonStartedLine(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stand-in daemon is a shell script")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()

	bin := t.TempDir()
	flag := filepath.Join(t.TempDir(), "up")
	t.Setenv("QOOQ_TEST_FLAG", flag)
	t.Setenv("QOOQ_BIN_DIR", bin)
	if err := os.WriteFile(filepath.Join(bin, "qooqd"), []byte("#!/bin/sh\ntouch \"$QOOQ_TEST_FLAG\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
			if _, err := os.Stat(flag); err != nil {
				continue
			}
			ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
			if err != nil {
				return
			}
			srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })}
			go func() { <-stop; _ = srv.Close() }()
			_ = srv.Serve(ln)
			return
		}
	}()
	t.Cleanup(func() { close(stop); <-done })

	d := daemon{name: "qooqd", binary: "qooqd", port: port, healthPath: "/healthz", args: func(string) []string { return nil }}
	var out bytes.Buffer
	was, err := startDaemon(t.TempDir(), d, nil, &out)
	if err != nil || was {
		t.Fatalf("was=%v err=%v", was, err)
	}
	if want := fmt.Sprintf("started          qooqd          :%d\n", port); out.String() != want {
		t.Errorf("got %q want %q", out.String(), want)
	}
}

// The rootless engine note, in the minimal form: one "!" line.
func TestUpSimpleRootlessWarning(t *testing.T) {
	fakeUp(t, &upFake{})
	rootlessCannotPublishFn = func(localConfig, int) bool { return true }
	onATerminal(t)
	out, _, err := run(t, upCmd())
	if err != nil {
		t.Fatal(err)
	}
	want := "✓ docker running\n✓ qooqd started\n✓ qooq-watcher started\n" +
		"! the container engine is rootless and cannot publish port 80, so apps are reached at IP:port (pick 1024 or up: qooq config set ingress.port 8080)\n" +
		"! apps are reachable from other devices on your network — local only: qooq config set access local\n" +
		"\nqooq is ready (T)\nnext: qooq deploy .\n"
	if got := normalize(out); got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func TestUpSimpleAccessLocalHasNoNote(t *testing.T) {
	fakeUp(t, &upFake{})
	onATerminal(t)
	if err := os.WriteFile(configPath(os.Getenv("QOOQ_HOME")), []byte("access: local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, _, err := run(t, upCmd())
	if err != nil || strings.Contains(out, "reachable from other devices") {
		t.Errorf("err=%v out=%q", err, out)
	}
}

// A hand edit of config.yaml after the daemons started gets the note; one
// from before they started does not; unreadable times stay silent.
func TestUpSimpleConfigEditedAfterStart(t *testing.T) {
	const note = "! qooq was already running with the settings it started with"
	up := func(t *testing.T, cfgAge, pidAge time.Duration, withPid, withCfg bool) string {
		fakeUp(t, &upFake{running: map[string]bool{"qooqd": true, "qooq-watcher": true}})
		onATerminal(t)
		home := os.Getenv("QOOQ_HOME")
		now := time.Now()
		if withPid {
			for _, n := range []string{"qooqd", "qooq-watcher"} {
				p := filepath.Join(home, n+".pid")
				if err := os.WriteFile(p, []byte("1"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(p, now.Add(pidAge), now.Add(pidAge)); err != nil {
					t.Fatal(err)
				}
			}
		}
		if withCfg {
			p := configPath(home)
			if err := os.WriteFile(p, []byte("ingress:\n  port: 8080\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(p, now.Add(cfgAge), now.Add(cfgAge)); err != nil {
				t.Fatal(err)
			}
		}
		out, _, err := run(t, upCmd())
		if err != nil {
			t.Fatal(err)
		}
		return normalize(out)
	}
	if out := up(t, -time.Minute, -time.Hour, true, true); !strings.Contains(out, note) {
		t.Errorf("edited after start: no note in %q", out)
	}
	if out := up(t, -time.Hour, -time.Minute, true, true); strings.Contains(out, note) {
		t.Errorf("edited before start: note in %q", out)
	}
	if out := up(t, -time.Minute, 0, false, true); strings.Contains(out, note) {
		t.Errorf("no pidfile: note in %q", out)
	}
	if out := up(t, 0, -time.Hour, true, false); strings.Contains(out, note) {
		t.Errorf("no config file: note in %q", out)
	}
}

// Colour for the ✗ lines follows stderr, not stdout.
func TestManifestValidateStderrColour(t *testing.T) {
	path := writeManifest(t, "version: 1\napp: site\nbogus: 1\n", map[string]string{})
	for _, tc := range []struct {
		name      string
		errIsTTY  bool
		wantColor bool
	}{{"stderr piped", false, false}, {"stderr terminal", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			onATerminal(t)
			var o, e bytes.Buffer
			isTerminal = func(w io.Writer) bool { return w == io.Writer(&o) || (tc.errIsTTY && w == io.Writer(&e)) }
			cmd := manifestValidateCmd()
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			cmd.SetOut(&o)
			cmd.SetErr(&e)
			cmd.SetArgs([]string{path})
			if err := cmd.Execute(); err == nil {
				t.Fatal("expected failure")
			}
			if !strings.Contains(e.String(), "✗") {
				t.Fatalf("no ✗ in %q", e.String())
			}
			if has := strings.Contains(e.String(), "\x1b["); has != tc.wantColor {
				t.Errorf("ANSI in stderr = %v, want %v: %q", has, tc.wantColor, e.String())
			}
		})
	}
}
