package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/qooqapp/qooq/pkg/diskwarn"
)

// engineProbeTimeout bounds the engine check in `qooq status`. A wedged
// docker daemon can leave `docker info` hanging for minutes, and a status
// command that hangs answers nothing. A var so tests can shorten it.
var engineProbeTimeout = 3 * time.Second

// engineReport is what `qooq status` knows about the container engine.
type engineReport struct {
	cli      string
	state    string // one of the engine* states
	version  string
	rootDir  string // docker's data root, as the engine reports it
	endpoint string // where the docker CLI connects; "" = its default socket
	advice   error  // what to do, for every state but running
}

// probeEngine asks the engine whether it answers, the same question
// checkDocker asks, through the docker CLI so the active docker context
// (OrbStack, Colima, Rancher Desktop) is honoured the way it is for every
// other docker command the user runs. Every command it runs shares one
// deadline, engineProbeTimeout, so the whole check stays within it.
func probeEngine(getenv func(string) string) engineReport {
	cli := containerCLI()
	if cli == "" {
		return engineReport{state: engineNotInstalled, advice: noEngineError()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), engineProbeTimeout)
	defer cancel()
	endpoint, ctxName := engineTarget(ctx, cli, getenv)

	format := "{{.ServerVersion}}|{{.DockerRootDir}}"
	if cli == "podman" {
		format = "{{.Version.Version}}|{{.Store.GraphRoot}}"
	}
	// Kept apart: on failure docker still renders the template to stdout
	// ("|" with both fields empty), and the reason is on stderr.
	stdout, stderr, err := runBounded(ctx, cli, "info", "--format", format)
	r := engineReport{cli: cli, endpoint: endpoint}
	if ctx.Err() != nil {
		said := fmt.Sprintf("no answer within %s", engineProbeTimeout)
		r.state, r.advice = engineNotRunning, engineDownAdvice(cli, hostOS, said, endpoint, ctxName)
		return r
	}
	if err != nil {
		said := stderr
		if strings.TrimSpace(said) == "" {
			said = stdout
		}
		r.state, r.advice = engineDownState(cli, hostOS, said), engineDownAdvice(cli, hostOS, said, endpoint, ctxName)
		return r
	}
	r.state = engineRunning
	r.version, r.rootDir, _ = strings.Cut(strings.TrimSpace(firstLine(stdout)), "|")
	return r
}

// runBounded runs a command under ctx. WaitDelay because the engine's CLI may
// leave a helper holding the output pipe after it is killed, and Wait would
// otherwise block on that helper past the deadline.
func runBounded(ctx context.Context, name string, args ...string) (stdout, stderr string, err error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = 300 * time.Millisecond
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err = cmd.Run()
	return o.String(), e.String(), err
}

// engineTarget is where the docker CLI connects (DOCKER_HOST, or the active
// context's endpoint) and the context's name. Both are "" when they cannot be
// told, which means the default local socket.
func engineTarget(ctx context.Context, cli string, getenv func(string) string) (endpoint, ctxName string) {
	if h := getenv("DOCKER_HOST"); h != "" {
		return h, ""
	}
	if cli != "docker" {
		return "", ""
	}
	out, _, err := runBounded(ctx, "docker", "context", "inspect", "--format", "{{.Name}}|{{.Endpoints.docker.Host}}")
	if err != nil {
		return "", ""
	}
	name, ep, ok := strings.Cut(strings.TrimSpace(firstLine(out)), "|")
	if !ok {
		return "", ""
	}
	return ep, name
}

// printEngine writes the engine line of `qooq status`, with the advice
// indented under it when the engine is not usable.
func printEngine(w io.Writer, r engineReport) {
	name := r.cli
	if name == "" {
		name = "docker"
	}
	line := r.state
	if r.version != "" {
		line += " (" + r.version + ")"
	}
	fmt.Fprintf(w, "%-14s %s\n", name, line)
	if r.advice != nil {
		for _, l := range strings.Split(r.advice.Error(), "\n") {
			fmt.Fprintf(w, "  %s\n", strings.TrimPrefix(l, "  "))
		}
	}
}

// diskCheck is one path `qooq status` measures.
type diskCheck struct {
	label, path string
	note        string // set instead of measuring, saying why not
}

// diskChecks lists what to measure: qooq's own state, and docker's data root
// when it is a directory on this machine. On a Mac (and Windows) docker keeps
// its data inside a VM, so the path it reports is not one this machine can
// measure; the same goes for an engine reached over tcp or ssh, or through a
// context whose socket belongs to a VM.
func diskChecks(home string, r engineReport) []diskCheck {
	checks := []diskCheck{{label: "qooq state", path: home}}
	if r.state != engineRunning || r.rootDir == "" {
		return checks
	}
	switch {
	case hostOS != "linux":
		checks = append(checks, diskCheck{label: "docker data", note: "inside the " + r.cli + " VM, not measured here (`" + r.cli + " system df` shows what uses it)"})
	case !localEngineEndpoint(r.endpoint):
		checks = append(checks, diskCheck{label: "docker data", note: "the engine runs elsewhere, not measured here"})
	default:
		checks = append(checks, diskCheck{label: "docker data", path: r.rootDir})
	}
	return checks
}

// localEngineEndpoint reports whether an endpoint is a docker running on this
// machine: the system socket, or a rootless one under /run/user. A socket
// elsewhere (Colima's in ~/.colima, a VM tool's) is a daemon in a VM whose
// data root is not a path here.
func localEngineEndpoint(ep string) bool {
	if ep == "" {
		return true
	}
	for _, p := range []string{"unix:///var/run/docker.sock", "unix:///run/docker.sock", "unix:///run/user/", "unix:///var/run/podman/", "unix:///run/podman/"} {
		if strings.HasPrefix(ep, p) {
			return true
		}
	}
	return false
}

// printDisk writes one line per measured path, and the low-disk warning
// (with what to clean up) under any path below the threshold. It never
// deletes anything.
func printDisk(w io.Writer, checks []diskCheck, getenv func(string) string) {
	threshold, err := diskwarn.ParseSize(getenv(diskwarn.EnvVar))
	if err != nil {
		fmt.Fprintf(w, "%-14s %s: %v; using the default %s\n", "disk", diskwarn.EnvVar, err, diskwarn.Human(diskwarn.DefaultThreshold))
		threshold = diskwarn.DefaultThreshold
	}
	for _, c := range checks {
		if c.note != "" {
			fmt.Fprintf(w, "%-14s %s: %s\n", "disk", c.label, c.note)
			continue
		}
		free, err := diskwarn.Free(existingAncestor(c.path))
		if err != nil {
			if !errors.Is(err, diskwarn.ErrUnsupported) {
				fmt.Fprintf(w, "%-14s %s (%s): cannot measure: %v\n", "disk", c.label, c.path, err)
			}
			continue
		}
		mark := ""
		if diskwarn.Low(free, threshold) {
			mark = "  LOW"
		}
		fmt.Fprintf(w, "%-14s %s (%s): %s free%s\n", "disk", c.label, c.path, diskwarn.Human(free), mark)
		if mark != "" {
			fmt.Fprintf(w, "  warning: %s\n", diskwarn.Message(c.path, free, threshold))
		}
	}
}

// existingAncestor is path, or its nearest parent that exists: before the
// first `qooq up` there is no ~/.qooq yet, and the disk it will live on is
// still the one worth measuring.
func existingAncestor(path string) string {
	for p := path; ; p = filepath.Dir(p) {
		if _, err := os.Stat(p); err == nil || filepath.Dir(p) == p {
			return p
		}
	}
}
