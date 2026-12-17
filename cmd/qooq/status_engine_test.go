package main

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// fakeDocker puts a `docker` on PATH (and nothing else) that runs body as a
// shell script. An empty body means no docker at all.
func fakeDocker(t *testing.T, body string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as a stand-in docker")
	}
	dir := t.TempDir()
	if body != "" {
		if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	t.Setenv("DOCKER_HOST", "")
}

func withHostOS(t *testing.T, goos string) {
	t.Helper()
	saved := hostOS
	hostOS = goos
	t.Cleanup(func() { hostOS = saved })
}

// Each state `qooq status` can print comes with the same advice `qooq up`
// gives for it, and a running engine with none.
func TestStatusClassifiesTheEngine(t *testing.T) {
	for _, tc := range []struct {
		name, goos, script, state string
		want                      []string
	}{
		{"running", "linux", "echo '28.5.1|/var/lib/docker'\n", engineRunning,
			[]string{"docker         running (28.5.1)"}},
		{"not running", "linux", "echo '|'\nprintf '\\nCannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?\\n' >&2\nexit 1\n",
			engineNotRunning, []string{"docker         not running", "sudo systemctl start docker", "docker said: Cannot connect"}},
		{"no permission", "linux", "printf 'permission denied while trying to connect to the docker API at unix:///var/run/docker.sock\\n' >&2\nexit 1\n",
			engineNoPermission, []string{"docker         no permission", "sudo usermod -aG docker $USER", "newgrp docker"}},
		{"not installed", "linux", "", engineNotInstalled,
			[]string{"docker         not installed", "no container engine found", "https://docs.docker.com/engine/install/"}},
		{"mac, not running", "darwin", "printf 'Cannot connect to the Docker daemon\\n' >&2\nexit 1\n",
			engineNotRunning, []string{"docker         not running", "start Docker Desktop or OrbStack"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeDocker(t, tc.script)
			withHostOS(t, tc.goos)
			r := probeEngine(os.Getenv)
			if r.state != tc.state {
				t.Fatalf("state = %q, want %q (advice: %v)", r.state, tc.state, r.advice)
			}
			if (r.advice == nil) != (tc.state == engineRunning) {
				t.Errorf("advice = %v for state %q", r.advice, r.state)
			}
			var out bytes.Buffer
			printEngine(&out, r)
			for _, w := range tc.want {
				if !strings.Contains(out.String(), w) {
					t.Errorf("output lacks %q:\n%s", w, out.String())
				}
			}
		})
	}
}

// The advice text is engineDownError's, not a second copy that can drift.
func TestStatusAdviceIsTheSameAsUp(t *testing.T) {
	reason := "permission denied while trying to connect to the docker API"
	fakeDocker(t, "printf '"+reason+"\\n' >&2\nexit 1\n")
	withHostOS(t, "linux")
	if got, want := probeEngine(os.Getenv).advice.Error(), engineDownError("docker", "linux", reason).Error(); got != want {
		t.Errorf("status advice:\n%s\nup advice:\n%s", got, want)
	}
}

// A docker that does not answer must not hang `qooq status`.
func TestStatusEngineCheckTimesOut(t *testing.T) {
	fakeDocker(t, "exec /bin/sleep 10\n")
	withHostOS(t, "linux")
	saved := engineProbeTimeout
	engineProbeTimeout = 300 * time.Millisecond
	t.Cleanup(func() { engineProbeTimeout = saved })

	start := time.Now()
	r := probeEngine(os.Getenv)
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("took %s", took)
	}
	if r.state != engineNotRunning || !strings.Contains(r.advice.Error(), "no answer within 300ms") {
		t.Errorf("state = %q advice = %v", r.state, r.advice)
	}
}

// docker's data root is measured only where it is a directory on this machine.
func TestStatusDiskChecksOnlyMeasureLocalDockerData(t *testing.T) {
	running := engineReport{cli: "docker", state: engineRunning, rootDir: "/var/lib/docker"}
	remote := running
	remote.endpoint = "ssh://build-host"
	local := running
	local.endpoint = "unix:///var/run/docker.sock"

	withHostOS(t, "linux")
	if got := diskChecks("/h/.qooq", local); len(got) != 2 || got[1].path != "/var/lib/docker" {
		t.Errorf("linux, local socket: %+v", got)
	}
	if got := diskChecks("/h/.qooq", remote); len(got) != 2 || got[1].path != "" || got[1].note == "" {
		t.Errorf("linux, remote engine: %+v", got)
	}
	if got := diskChecks("/h/.qooq", engineReport{state: engineNotRunning}); len(got) != 1 {
		t.Errorf("engine down: %+v", got)
	}

	withHostOS(t, "darwin")
	if got := diskChecks("/h/.qooq", running); len(got) != 2 || got[1].path != "" || !strings.Contains(got[1].note, "VM") {
		t.Errorf("mac: %+v", got)
	}

	for ep, local := range map[string]bool{
		"": true, "unix:///var/run/docker.sock": true, "unix:///run/user/1000/docker.sock": true,
		"unix:///home/u/.colima/default/docker.sock": false, "tcp://10.0.0.2:2375": false,
	} {
		if localEngineEndpoint(ep) != local {
			t.Errorf("localEngineEndpoint(%q) = %v", ep, !local)
		}
	}
}

// Below the threshold the disk line is marked and followed by the shared
// warning, naming the path, the free space and the cleanup.
func TestStatusWarnsOnLowDisk(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("free space is not measured on windows")
	}
	dir := t.TempDir()
	var out bytes.Buffer
	// A threshold no disk is under, then one every disk is under.
	printDisk(&out, []diskCheck{{label: "qooq state", path: dir}}, func(string) string { return "1" })
	if strings.Contains(out.String(), "LOW") || !strings.Contains(out.String(), "free") {
		t.Errorf("1-byte threshold:\n%s", out.String())
	}
	out.Reset()
	printDisk(&out, []diskCheck{{label: "qooq state", path: filepath.Join(dir, "not", "yet")}}, func(string) string { return "1000000TiB" })
	for _, w := range []string{"LOW", "warning: low disk space", "on " + filepath.Join(dir, "not", "yet"), "docker system prune", "qooq image rm"} {
		if !strings.Contains(out.String(), w) {
			t.Errorf("output lacks %q:\n%s", w, out.String())
		}
	}
	out.Reset()
	printDisk(&out, []diskCheck{{label: "qooq state", path: dir}}, func(string) string { return "0" })
	if strings.Contains(out.String(), "LOW") {
		t.Errorf("threshold 0 is off:\n%s", out.String())
	}
}

// The warning qooqd puts at the top of a build's output reaches the person
// running `qooq deploy`; the project's own output below it does not.
func TestPrintBuildWarningsTakesOnlyTheLeadingLines(t *testing.T) {
	var out bytes.Buffer
	printBuildWarnings(&out, "qooq: warning: low disk space: 1.0 GiB free on /x\nStep 1/2 : FROM alpine\nqooq: warning: from the project\n")
	if got := out.String(); got != "warning: low disk space: 1.0 GiB free on /x\n" {
		t.Errorf("got %q", got)
	}
	out.Reset()
	printBuildWarnings(&out, "Step 1/2 : FROM alpine\n")
	if out.Len() != 0 {
		t.Errorf("got %q", out.String())
	}
}

// A remote engine or a Colima context gets advice for where the engine is,
// not systemctl or Docker Desktop.
func TestStatusAdviceForRemoteAndColimaEngines(t *testing.T) {
	down := "if [ \"$1\" = context ]; then echo \"$CTX\"; exit 0; fi\nprintf 'Cannot connect to the Docker daemon\\n' >&2\nexit 1\n"
	for _, tc := range []struct {
		name, dockerHost, ctx string
		want                  []string
	}{
		{"DOCKER_HOST over tcp", "tcp://10.0.0.5:2375", "", []string{"engine at tcp://10.0.0.5:2375 is not answering", "docker said: Cannot connect"}},
		{"context over ssh", "", "remote|ssh://builder", []string{"engine at ssh://builder is not answering"}},
		{"colima", "", "colima|unix:///home/u/.colima/default/docker.sock", []string{"colima start\n"}},
		{"colima profile", "", "colima-work|unix:///home/u/.colima/work/docker.sock", []string{"colima start work"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeDocker(t, down)
			t.Setenv("DOCKER_HOST", tc.dockerHost)
			t.Setenv("CTX", tc.ctx)
			withHostOS(t, "linux")
			r := probeEngine(os.Getenv)
			if r.state != engineNotRunning {
				t.Fatalf("state = %q", r.state)
			}
			for _, w := range tc.want {
				if !strings.Contains(r.advice.Error(), w) {
					t.Errorf("advice lacks %q:\n%v", w, r.advice)
				}
			}
			for _, nw := range []string{"systemctl", "Docker Desktop"} {
				if strings.Contains(r.advice.Error(), nw) {
					t.Errorf("advice mentions %q:\n%v", nw, r.advice)
				}
			}
		})
	}
}

// One deadline covers every command the check runs.
func TestStatusEngineCheckSharesOneDeadline(t *testing.T) {
	fakeDocker(t, "exec /bin/sleep 10\n")
	withHostOS(t, "linux")
	saved := engineProbeTimeout
	engineProbeTimeout = 400 * time.Millisecond
	t.Cleanup(func() { engineProbeTimeout = saved })
	start := time.Now()
	probeEngine(os.Getenv)
	if took := time.Since(start); took > 400*time.Millisecond+time.Second {
		t.Errorf("context inspect and info took %s together; the deadline is shared", took)
	}
}
