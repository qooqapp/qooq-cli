package main

import (
	"fmt"
	"os/exec"
	"runtime"
	"strings"
)

// The container engine qooq runs apps on is Docker or Podman. The daemons
// talk to either through the Docker API (Podman serves a compatible one), so
// they only need to be told where its socket is. The CLI also runs a few
// engine commands itself (exec for snapshots, ps for the ingress port, compose)
// and needs to know which program to call.

// containerCLI is the engine's command-line program: docker when it is
// installed, podman when only podman is. Docker wins when both are: someone
// with both has usually set Docker up as the one their tools use, and Podman
// can be put first with DOCKER_HOST plus the podman-docker shim.
var containerCLI = func() string {
	if _, err := exec.LookPath("docker"); err == nil {
		return "docker"
	}
	if _, err := exec.LookPath("podman"); err == nil {
		return "podman"
	}
	return ""
}

// engineCmd runs the engine's CLI with args.
func engineCmd(args ...string) *exec.Cmd {
	cli := containerCLI()
	if cli == "" {
		cli = "docker" // fails with "not found", which is the truth
	}
	return exec.Command(cli, args...)
}

// podmanEndpoint is the Docker-API socket of the local Podman, as a
// DOCKER_HOST value.
//
// On a Mac (and Windows) containers run in a podman machine VM; `podman info`
// there reports the socket's path inside the VM, which does not exist on this
// machine. The machine's forwarded socket on this side is what the daemons
// need. On Linux the socket is local, but rootless Podman only serves it once
// podman.socket is enabled, which a fresh install does not do.
func podmanEndpoint() (string, error) {
	if runtime.GOOS != "linux" {
		out, err := exec.Command("podman", "machine", "inspect", "--format", "{{.ConnectionInfo.PodmanSocket.Path}}").Output()
		path := strings.TrimSpace(string(out))
		if err != nil || path == "" {
			return "", fmt.Errorf("could not find the podman machine's socket — is a machine set up? (podman machine init && podman machine start)")
		}
		return unixURL(path), nil
	}
	out, err := exec.Command("podman", "info", "--format", "{{.Host.RemoteSocket.Path}} {{.Host.RemoteSocket.Exists}}").Output()
	if err != nil {
		return "", fmt.Errorf("podman info failed: %v", err)
	}
	return parsePodmanSocket(string(out))
}

// parsePodmanSocket reads "<path> <exists>" from podman info.
func parsePodmanSocket(s string) (string, error) {
	fields := strings.Fields(s)
	if len(fields) != 2 || fields[0] == "" {
		return "", fmt.Errorf("podman info did not report its API socket (got %q)", strings.TrimSpace(s))
	}
	if fields[1] != "true" {
		return "", fmt.Errorf("podman's API socket is not running, and qooq talks to podman through it.\n" +
			"  Turn it on once (it then starts at login):\n" +
			"    systemctl --user enable --now podman.socket")
	}
	return unixURL(fields[0]), nil
}

func unixURL(path string) string {
	if strings.Contains(path, "://") {
		return path
	}
	return "unix://" + path
}
