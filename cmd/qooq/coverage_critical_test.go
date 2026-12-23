package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/qooqapp/qooq/pkg/client"
)

// captureStdout runs fn with os.Stdout redirected, for commands that print
// with fmt.Printf.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stdout
	os.Stdout = w
	done := make(chan string)
	go func() {
		var b bytes.Buffer
		io.Copy(&b, r)
		done <- b.String()
	}()
	func() {
		defer func() { os.Stdout = orig }()
		fn()
	}()
	w.Close()
	return <-done
}

// pointAt aims the package-level daemon address at a test server for the
// duration of the test, with no ambient token and no live-stack state.
func pointAt(t *testing.T, qooqd, watcher string) {
	t.Helper()
	t.Setenv("QOOQ_HOME", t.TempDir())
	oa, ot, ow, owt := addr, token, watcherAddr, watcherToken
	addr, token, watcherAddr, watcherToken = qooqd, "", watcher, ""
	t.Cleanup(func() { addr, token, watcherAddr, watcherToken = oa, ot, ow, owt })
}

func TestParsePorts(t *testing.T) {
	ok := []struct {
		in   string
		want client.PortSpec
	}{
		{"80", client.PortSpec{ContainerPort: 80, Protocol: "tcp"}},
		{"8080:80", client.PortSpec{HostPort: 8080, ContainerPort: 80, Protocol: "tcp"}},
		{"53:53/udp", client.PortSpec{HostPort: 53, ContainerPort: 53, Protocol: "udp"}},
		{"9000/udp", client.PortSpec{ContainerPort: 9000, Protocol: "udp"}},
		{"auto:8080", client.PortSpec{ContainerPort: 8080, AutoHost: true, Protocol: "tcp"}},
		{"AUTO:8080/tcp", client.PortSpec{ContainerPort: 8080, AutoHost: true, Protocol: "tcp"}},
	}
	for _, tc := range ok {
		got, err := parsePorts([]string{tc.in})
		if err != nil || len(got) != 1 || got[0] != tc.want {
			t.Errorf("parsePorts(%q) = %+v, %v; want %+v", tc.in, got, err, tc.want)
		}
	}
	for _, bad := range []string{"x", "80:y", "web:80", ":80", "80:", ""} {
		if _, err := parsePorts([]string{bad}); err == nil {
			t.Errorf("parsePorts(%q) accepted", bad)
		}
	}
	if got, err := parsePorts(nil); got != nil || err != nil {
		t.Errorf("nil: %v %v", got, err)
	}
}

func TestParseMemBytes(t *testing.T) {
	for in, want := range map[string]int64{
		"": 0, "100": 100, "100b": 100, "1k": 1024, "64m": 64 << 20, "1G": 1 << 30,
		"0.5g": 1 << 29, "512K": 512 << 10,
	} {
		if got, err := parseMemBytes(in); err != nil || got != want {
			t.Errorf("parseMemBytes(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"abc", "m", "-1m", "1x", "1mb"} {
		if _, err := parseMemBytes(bad); err == nil {
			t.Errorf("parseMemBytes(%q) accepted", bad)
		}
	}
}

func TestParseCPULimitEnvAndMounts(t *testing.T) {
	for in, want := range map[string]float64{"": 0, "0.5": 0.5, "2": 2} {
		if got, err := parseCPULimit(in); err != nil || got != want {
			t.Errorf("parseCPULimit(%q) = %v, %v", in, got, err)
		}
	}
	for _, bad := range []string{"x", "-1"} {
		if _, err := parseCPULimit(bad); err == nil {
			t.Errorf("parseCPULimit(%q) accepted", bad)
		}
	}

	env, err := parseEnv([]string{"A=1", "B=x=y", "C="})
	if err != nil || env["A"] != "1" || env["B"] != "x=y" || env["C"] != "" || len(env) != 3 {
		t.Errorf("env = %v, %v", env, err)
	}
	for _, bad := range []string{"NOEQ", "=v"} {
		if _, err := parseEnv([]string{bad}); err == nil {
			t.Errorf("parseEnv(%q) accepted", bad)
		}
	}

	ms, err := parseMounts([]string{"/h:/c", "/h2:/c2:ro", "/h3:/c3:RW"})
	if err != nil || len(ms) != 3 || ms[0].ReadOnly || !ms[1].ReadOnly || ms[2].ReadOnly || ms[1].HostPath != "/h2" {
		t.Errorf("mounts = %+v, %v", ms, err)
	}
	for _, bad := range []string{"/h", "/h:/c:zz", "rel:/c", "/h:rel", "/a:/b:ro:x"} {
		if _, err := parseMounts([]string{bad}); err == nil {
			t.Errorf("parseMounts(%q) accepted", bad)
		}
	}
}

func TestFormatters(t *testing.T) {
	if humanBytes(512) != "512 B" || humanBytes(1024) != "1.0 KiB" || humanBytes(5<<20) != "5.0 MiB" || humanBytes(3<<30) != "3.0 GiB" {
		t.Errorf("humanBytes: %s %s %s %s", humanBytes(512), humanBytes(1024), humanBytes(5<<20), humanBytes(3<<30))
	}
	if formatCPULimit(0) != "-" || formatCPULimit(1.5) != "1.5" {
		t.Error("formatCPULimit")
	}
	if short("0123456789abcdef") != "0123456789ab" || short("abc") != "abc" {
		t.Error("short")
	}
	if formatUptime("Exited", time.Now()) != "-" || formatUptime("Running", time.Time{}) != "-" {
		t.Error("uptime of a non-running component")
	}
	now := time.Now()
	for _, tc := range []struct {
		ago  time.Duration
		want string
	}{
		{90 * time.Second, "1m30s"}, {2*time.Hour + 5*time.Minute, "2h5m"}, {50 * time.Hour, "2d2h"},
	} {
		if got := formatUptime("Running", now.Add(-tc.ago)); got != tc.want {
			t.Errorf("uptime %v = %s, want %s", tc.ago, got, tc.want)
		}
	}
	if formatTimeOrDash(time.Time{}) != "-" || formatTimeOrDash(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)) != "2026-01-02 03:04:05" {
		t.Error("formatTimeOrDash")
	}
	if formatHealthCheck(nil) != "-" {
		t.Error("nil health check")
	}
	hc := &client.HealthCheckSpec{Type: "http", HTTPPath: "/h", HTTPPort: 80, IntervalSeconds: 10, TimeoutSeconds: 5, FailureThreshold: 3, InitialDelaySeconds: 5}
	if got := formatHealthCheck(hc); !strings.HasPrefix(got, "http /h:80 interval=10s") {
		t.Errorf("http: %s", got)
	}
	hc = &client.HealthCheckSpec{Type: "exec", ExecCommand: []string{"pg_isready", "-q"}}
	if got := formatHealthCheck(hc); !strings.HasPrefix(got, `exec "pg_isready -q"`) {
		t.Errorf("exec: %s", got)
	}
}

// Each lookup tier of findDaemonBinary, with the machine's own PATH and home
// out of the picture: QOOQ_BIN_DIR is exclusive, PATH comes next, then
// $QOOQ_HOME/bin, and nothing found says where to put it.
func TestFindDaemonBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("executable bits")
	}
	const name = "qooq-fake-daemon"
	mk := func(dir string, mode os.FileMode) string {
		os.MkdirAll(dir, 0o755)
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	empty := t.TempDir()

	t.Run("QOOQ_BIN_DIR wins and is exclusive", func(t *testing.T) {
		bin := t.TempDir()
		want := mk(bin, 0o755)
		t.Setenv("QOOQ_BIN_DIR", bin)
		t.Setenv("PATH", mk(t.TempDir(), 0o755)+":"+empty) // a decoy on PATH
		if got, err := findDaemonBinary(name); err != nil || got != want {
			t.Errorf("got %q, %v; want %q", got, err, want)
		}
	})
	t.Run("QOOQ_BIN_DIR without the binary does not fall through", func(t *testing.T) {
		t.Setenv("QOOQ_BIN_DIR", empty)
		t.Setenv("PATH", filepath.Dir(mk(t.TempDir(), 0o755)))
		_, err := findDaemonBinary(name)
		if err == nil || !strings.Contains(err.Error(), "QOOQ_BIN_DIR") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("a non-executable file in QOOQ_BIN_DIR is not found", func(t *testing.T) {
		bin := t.TempDir()
		mk(bin, 0o644)
		t.Setenv("QOOQ_BIN_DIR", bin)
		if _, err := findDaemonBinary(name); err == nil {
			t.Error("found a file with no execute bit")
		}
	})
	t.Run("PATH", func(t *testing.T) {
		dir := t.TempDir()
		want := mk(dir, 0o755)
		t.Setenv("QOOQ_BIN_DIR", "")
		t.Setenv("PATH", dir)
		if got, err := findDaemonBinary(name); err != nil || got != want {
			t.Errorf("got %q, %v", got, err)
		}
	})
	t.Run("QOOQ_HOME/bin", func(t *testing.T) {
		home := t.TempDir()
		want := mk(filepath.Join(home, "bin"), 0o755)
		t.Setenv("QOOQ_BIN_DIR", "")
		t.Setenv("PATH", empty)
		t.Setenv("QOOQ_HOME", home)
		if got, err := findDaemonBinary(name); err != nil || got != want {
			t.Errorf("got %q, %v", got, err)
		}
	})
	t.Run("nothing anywhere", func(t *testing.T) {
		t.Setenv("QOOQ_BIN_DIR", "")
		t.Setenv("PATH", empty)
		t.Setenv("QOOQ_HOME", t.TempDir())
		_, err := findDaemonBinary(name)
		if err == nil || !strings.Contains(err.Error(), "QOOQ_BIN_DIR=") {
			t.Errorf("the error should say how to fix it: %v", err)
		}
	})
}

// fakeStopSeams makes both daemons look as given, without touching :7777 or
// :7778 — a developer's real stack may be running there.
func fakeStopSeams(t *testing.T, listening func(port int) bool) {
	t.Helper()
	old, oldPolls := daemonListeningFn, stopPolls
	daemonListeningFn, stopPolls = listening, 2
	t.Cleanup(func() { daemonListeningFn, stopPolls = old, oldPolls })
}

func TestDownNothingRunning(t *testing.T) {
	home := t.TempDir()
	t.Setenv("QOOQ_HOME", home)
	fakeStopSeams(t, func(int) bool { return false })
	// A stale pidfile is cleaned up.
	d := qooqdDaemon(nil)
	os.MkdirAll(filepath.Dir(pidFile(home, d)), 0o755)
	os.WriteFile(pidFile(home, d), []byte("999999"), 0o644)

	var err error
	out := captureStdout(t, func() { err = downCmd().RunE(downCmd(), nil) })
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(out, "not running") != 2 {
		t.Errorf("output = %q", out)
	}
	if _, err := os.Stat(pidFile(home, d)); !os.IsNotExist(err) {
		t.Error("stale pidfile left behind")
	}
}

func TestDownRefusesWhatItCannotIdentify(t *testing.T) {
	home := t.TempDir()
	t.Setenv("QOOQ_HOME", home)
	fakeStopSeams(t, func(int) bool { return true })
	d := qooqdDaemon(nil)

	// Listening, no pidfile: it will not guess which process to signal.
	cmd := downCmd()
	err := cmd.RunE(cmd, nil)
	if err == nil || !strings.Contains(err.Error(), "no pidfile") {
		t.Fatalf("err = %v", err)
	}
	// Unreadable pidfile: same.
	os.MkdirAll(filepath.Dir(pidFile(home, d)), 0o755)
	os.WriteFile(pidFile(home, d), []byte("not-a-pid"), 0o644)
	err = cmd.RunE(cmd, nil)
	if err == nil || !strings.Contains(err.Error(), "pidfile is unreadable") {
		t.Fatalf("err = %v", err)
	}
}

// A listening daemon with a good pidfile gets SIGTERM and is reported stopped
// once the port closes.
func TestDownSignalsAndConfirms(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("signals")
	}
	home := t.TempDir()
	t.Setenv("QOOQ_HOME", home)
	child := exec.Command("sleep", "30")
	if err := child.Start(); err != nil {
		t.Skip("no sleep binary")
	}
	var gone atomic.Bool
	go func() { child.Wait(); gone.Store(true) }()
	t.Cleanup(func() { child.Process.Kill() })

	d := watcherDaemon()
	os.MkdirAll(filepath.Dir(pidFile(home, d)), 0o755)
	os.WriteFile(pidFile(home, d), []byte(strconv.Itoa(child.Process.Pid)), 0o644)
	// Only the watcher "listens"; it stops listening when the child is gone.
	fakeStopSeams(t, func(port int) bool { return port == d.port && !gone.Load() })
	stopPolls = 20

	var err error
	out := captureStdout(t, func() { err = downCmd().RunE(downCmd(), nil) })
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(out, "stopped") || !strings.Contains(out, "not running") {
		t.Errorf("output = %q", out)
	}
	if _, err := os.Stat(pidFile(home, d)); !os.IsNotExist(err) {
		t.Error("pidfile not removed after stop")
	}
}

// A daemon that ignores the signal is an error, not a success line.
func TestDownReportsADaemonThatStaysUp(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("signals")
	}
	home := t.TempDir()
	t.Setenv("QOOQ_HOME", home)
	d := qooqdDaemon(nil)
	// Our own pid: signalling the test process with SIGTERM would kill it, so
	// use a short-lived sleeper that is already reaped by the time it counts.
	child := exec.Command("sleep", "30")
	if err := child.Start(); err != nil {
		t.Skip("no sleep binary")
	}
	t.Cleanup(func() { child.Process.Kill(); child.Wait() })
	os.MkdirAll(filepath.Dir(pidFile(home, d)), 0o755)
	os.WriteFile(pidFile(home, d), []byte(strconv.Itoa(child.Process.Pid)), 0o644)
	fakeStopSeams(t, func(port int) bool { return port == d.port })

	var err error
	captureStdout(t, func() { err = stopDaemon(home, d) })
	if err == nil || !strings.Contains(err.Error(), "still listening") {
		t.Errorf("err = %v", err)
	}
}

// `service status` tells installed-and-healthy from installed-but-down from
// not installed, off the unit files and the daemons' answers.
func TestServiceStatusStates(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("units exist on darwin and linux only")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, d := range []daemon{qooqdDaemon(nil), watcherDaemon()} {
		p, err := serviceUnitPath(d)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(p, home) {
			t.Fatalf("unit path %s is outside the test home", p)
		}
	}
	run := func() string {
		return captureStdout(t, func() {
			if err := serviceStatusCmd().RunE(serviceStatusCmd(), nil); err != nil {
				t.Fatal(err)
			}
		})
	}
	oh, ol := daemonHealthyFn, daemonListeningFn
	t.Cleanup(func() { daemonHealthyFn, daemonListeningFn = oh, ol })

	if out := run(); strings.Count(out, "not installed") != 2 {
		t.Errorf("nothing installed: %q", out)
	}
	// Install only the qooqd unit.
	p, _ := serviceUnitPath(qooqdDaemon(nil))
	os.MkdirAll(filepath.Dir(p), 0o755)
	os.WriteFile(p, []byte("unit"), 0o644)

	for _, tc := range []struct {
		healthy, listening bool
		want               string
	}{
		{true, true, "installed, healthy"},
		{false, true, "installed, port held but not answering"},
		{false, false, "installed, not running"},
	} {
		daemonHealthyFn = func(daemon) bool { return tc.healthy }
		daemonListeningFn = func(int) bool { return tc.listening }
		out := run()
		if !strings.Contains(out, tc.want) || !strings.Contains(out, "not installed") {
			t.Errorf("healthy=%v listening=%v: %q", tc.healthy, tc.listening, out)
		}
	}
}

// redeploy: the flag is required, nothing stale is a plain statement, and
// -n lists without rebuilding, while a real run queues a forced trigger for
// owned targets only.
func TestWatchRedeployFlagsAndBehaviour(t *testing.T) {
	var mu sync.Mutex
	var triggers []string
	comps := `[{"id":"C1","name":"web","namespace":"default","advertise_host_at_deploy":"10.0.0.5","advertise_host_now":"10.0.0.9"},
		{"id":"C2","name":"byhand","namespace":"default","advertise_host_at_deploy":"10.0.0.5","advertise_host_now":"10.0.0.9"},
		{"id":"C3","name":"fine","namespace":"default"}]`
	qd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, comps)
	}))
	defer qd.Close()
	wt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/v1/targets":
			io.WriteString(w, `[{"name":"web-target","component_name":"web","namespace":"default"}]`)
		case r.Method == "POST":
			mu.Lock()
			triggers = append(triggers, r.URL.RequestURI())
			mu.Unlock()
			w.WriteHeader(204)
		default:
			w.WriteHeader(404)
		}
	}))
	defer wt.Close()
	pointAt(t, qd.URL, wt.URL)

	run := func(args ...string) (string, error) {
		var err error
		out := captureStdout(t, func() {
			c := watchRedeployCmd()
			c.SetArgs(args)
			c.SetOut(io.Discard)
			c.SetErr(io.Discard)
			c.SilenceUsage, c.SilenceErrors = true, true
			err = c.ExecuteContext(context.Background())
		})
		return out, err
	}

	if _, err := run(); err == nil || !strings.Contains(err.Error(), "--stale-addr") {
		t.Errorf("no flag: %v", err)
	}
	out, err := run("--stale-addr", "-n")
	if err != nil || !strings.Contains(out, "would rebuild 1 target(s)") || !strings.Contains(out, "default/byhand") || len(triggers) != 0 {
		t.Errorf("dry run: %v\n%s\ntriggers=%v", err, out, triggers)
	}
	out, err = run("--stale-addr")
	if err != nil || !strings.Contains(out, "queued web-target") {
		t.Fatalf("real run: %v\n%s", err, out)
	}
	if len(triggers) != 1 || triggers[0] != "/v1/targets/web-target/trigger?force=1" {
		t.Errorf("triggers = %v", triggers)
	}

	comps = `[{"id":"C3","name":"fine","namespace":"default"}]`
	out, err = run("--stale-addr")
	if err != nil || !strings.Contains(out, "nothing to redeploy") {
		t.Errorf("none stale: %v %q", err, out)
	}
}

// The group commands against a stand-in qooqd: each one hits its own route,
// resolves a name through the list when the id lookup 404s, and prints what
// the person needs to see.
func TestGroupCommands(t *testing.T) {
	var mu sync.Mutex
	var reqs []string
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		reqs = append(reqs, r.Method+" "+r.URL.RequestURI())
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/groups":
			io.WriteString(w, `[{"id":"G1","name":"web","created_at":"2026-01-02T03:04:05Z"}]`)
		case "GET /v1/groups/G1":
			io.WriteString(w, `{"id":"G1","name":"web","members":[{"id":"C1","name":"api","phase":"Running","container_id":"0123456789abcdef"}]}`)
		case "POST /v1/groups":
			io.WriteString(w, `{"id":"G2","name":"fresh"}`)
		case "GET /v1/components":
			io.WriteString(w, `[{"id":"C1","name":"api","namespace":"default"}]`)
		case "POST /v1/groups/G1/members", "DELETE /v1/groups/G1/members/C1":
			io.WriteString(w, `{"id":"C1","name":"api"}`)
		case "POST /v1/groups/G1/start", "POST /v1/groups/G1/stop":
			io.WriteString(w, `[{"component_id":"C1","name":"api","phase":"Running"},{"component_id":"C2","name":"db","phase":"Failed","err":"port in use"}]`)
		case "DELETE /v1/groups/G1":
			w.WriteHeader(204)
		default:
			w.WriteHeader(404)
			io.WriteString(w, `{"error":{"code":"not_found","message":"no such thing"}}`)
		}
	}))
	defer srv.Close()
	pointAt(t, srv.URL, "")

	run := func(args ...string) (string, error) {
		var err error
		out := captureStdout(t, func() {
			c := groupCmd()
			c.SetArgs(args)
			c.SetOut(io.Discard)
			c.SetErr(io.Discard)
			c.SilenceUsage, c.SilenceErrors = true, true
			err = c.ExecuteContext(context.Background())
		})
		return out, err
	}
	last := func() string { mu.Lock(); defer mu.Unlock(); return reqs[len(reqs)-1] }

	if out, err := run("create", "fresh"); err != nil || !strings.Contains(out, "created group fresh (G2)") || !strings.Contains(body, `"fresh"`) {
		t.Errorf("create: %v %q body=%s", err, out, body)
	}
	if out, err := run("ls"); err != nil || !strings.Contains(out, "G1") || !strings.Contains(out, "2026-01-02 03:04:05") {
		t.Errorf("ls: %v %q", err, out)
	}
	// By name: the id lookup 404s, the list answers.
	if out, err := run("get", "web"); err != nil || !strings.Contains(out, "members: 1") || !strings.Contains(out, "0123456789ab") {
		t.Errorf("get: %v %q", err, out)
	}
	if out, err := run("add", "web", "api"); err != nil || !strings.Contains(out, "added api to group web") || !strings.Contains(body, `"C1"`) {
		t.Errorf("add: %v %q body=%s", err, out, body)
	}
	if out, err := run("rm-member", "web", "api"); err != nil || !strings.Contains(out, "removed api from group web") || last() != "DELETE /v1/groups/G1/members/C1" {
		t.Errorf("rm-member: %v %q last=%s", err, out, last())
	}
	for _, verb := range []string{"start", "stop"} {
		out, err := run(verb, "web")
		if err != nil || !strings.Contains(out, "group web "+verb) || !strings.Contains(out, "port in use") || last() != "POST /v1/groups/G1/"+verb {
			t.Errorf("%s: %v %q last=%s", verb, err, out, last())
		}
	}
	if out, err := run("rm", "web"); err != nil || !strings.Contains(out, "cascade=false") || last() != "DELETE /v1/groups/G1" {
		t.Errorf("rm: %v %q last=%s", err, out, last())
	}
	if out, err := run("rm", "--cascade", "web"); err != nil || !strings.Contains(out, "cascade=true") || last() != "DELETE /v1/groups/G1?cascade=true" {
		t.Errorf("rm --cascade: %v %q last=%s", err, out, last())
	}
	// An unknown group is an error naming it, and nothing is deleted.
	n := len(reqs)
	if _, err := run("rm", "ghost"); err == nil || !strings.Contains(err.Error(), `"ghost"`) {
		t.Errorf("rm ghost: %v", err)
	}
	for _, r := range reqs[n:] {
		if strings.HasPrefix(r, "DELETE") {
			t.Errorf("deleted something for an unknown group: %s", r)
		}
	}
	// `group add` makes the group when the name matches none.
	if out, err := run("add", "newgroup", "api"); err == nil || !strings.Contains(strings.Join(reqs, "\n"), "POST /v1/groups") {
		t.Errorf("add to a new group: %v %q", err, out)
	}
}
