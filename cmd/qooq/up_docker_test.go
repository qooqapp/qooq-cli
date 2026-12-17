package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// fakeDockerInfo puts a `docker` on PATH whose `info` fails the way the real
// one does: an empty line, then the reason, on stderr.
func fakeDockerInfo(t *testing.T, reason string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as a stand-in docker")
	}
	dir := t.TempDir()
	script := "#!/bin/sh\nprintf '\\n%s\\n' '" + reason + "' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("DOCKER_HOST", "")
}

func TestCheckDockerGivesAdviceForThisOS(t *testing.T) {
	for _, tc := range []struct {
		name, goos, reason string
		want               []string
		notWant            string
	}{
		{"linux, not in the docker group", "linux",
			"permission denied while trying to connect to the docker API at unix:///var/run/docker.sock",
			[]string{"sudo usermod -aG docker $USER", "log out and back in", "newgrp docker", "docker said: permission denied"}, "with sudo"},
		{"linux, service stopped", "linux",
			"Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?",
			[]string{"sudo systemctl start docker", "docker said: Cannot connect"}, "Docker Desktop"},
		{"mac", "darwin",
			"Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?",
			[]string{"start Docker Desktop or OrbStack", "docker said: Cannot connect"}, "systemctl"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeDockerInfo(t, tc.reason)
			saved := hostOS
			hostOS = tc.goos
			t.Cleanup(func() { hostOS = saved })

			_, err := checkDocker()
			if err == nil {
				t.Fatal("a docker that does not answer must be an error")
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("message lacks %q:\n%v", w, err)
				}
			}
			if strings.Contains(err.Error(), tc.notWant) {
				t.Errorf("message should not mention %q here:\n%v", tc.notWant, err)
			}
			if strings.HasSuffix(strings.TrimSpace(err.Error()), "said:") {
				t.Errorf("the engine's reason is empty:\n%v", err)
			}
		})
	}
}

func TestFirstLineSkipsBlankLines(t *testing.T) {
	if got := firstLine("\n  \nreal reason\nmore"); got != "real reason" {
		t.Errorf("firstLine = %q", got)
	}
	if got := firstLine(""); got != "" {
		t.Errorf("firstLine(\"\") = %q", got)
	}
}
