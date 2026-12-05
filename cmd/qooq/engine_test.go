package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPodmanSocketFromInfo(t *testing.T) {
	got, err := parsePodmanSocket("/run/user/1000/podman/podman.sock true\n")
	if err != nil || got != "unix:///run/user/1000/podman/podman.sock" {
		t.Fatalf("got %q, %v", got, err)
	}
	// Some podman versions already report a URL.
	got, err = parsePodmanSocket("unix:///run/podman/podman.sock true")
	if err != nil || got != "unix:///run/podman/podman.sock" {
		t.Fatalf("got %q, %v", got, err)
	}
}

// A fresh rootless install has the socket path but nothing serving it. The
// daemons would start and fail to connect a second later; say how to turn it
// on instead.
func TestPodmanSocketNotRunningSaysHowToStartIt(t *testing.T) {
	_, err := parsePodmanSocket("/run/user/1000/podman/podman.sock false")
	if err == nil || !strings.Contains(err.Error(), "systemctl --user enable --now podman.socket") {
		t.Fatalf("err = %v", err)
	}
	if _, err := parsePodmanSocket(""); err == nil {
		t.Fatal("empty info output accepted")
	}
}

// The Ports column looks the same in docker ps and podman ps.
func TestPublishesReadsThePortsColumn(t *testing.T) {
	for _, c := range []struct {
		ports string
		port  int
		want  bool
	}{
		{"0.0.0.0:80->80/tcp", 80, true},
		{"127.0.0.1:2019->2019/tcp, 0.0.0.0:80->80/tcp", 80, true},
		{"0.0.0.0:8080->80/tcp", 80, false},
		{"0.0.0.0:180->80/tcp", 80, false},
		{"", 80, false},
	} {
		if got := publishes(c.ports, c.port); got != c.want {
			t.Errorf("publishes(%q, %d) = %v, want %v", c.ports, c.port, got, c.want)
		}
	}
}

func TestEngineCLIPrefersDocker(t *testing.T) {
	dir := t.TempDir()
	writeExe(t, dir, "podman")
	t.Setenv("PATH", dir)
	if got := containerCLI(); got != "podman" {
		t.Fatalf("only podman installed: got %q", got)
	}
	writeExe(t, dir, "docker")
	if got := containerCLI(); got != "docker" {
		t.Fatalf("both installed: got %q", got)
	}
	t.Setenv("PATH", t.TempDir())
	if got := containerCLI(); got != "" {
		t.Fatalf("neither installed: got %q", got)
	}
}

func writeExe(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}
