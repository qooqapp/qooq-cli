package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestAuthRestartHintNamesTheServiceWhenOneIsInstalled(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("qooq service is darwin/linux only")
	}
	t.Setenv("HOME", t.TempDir())
	ds := []daemon{{name: "qooqd"}}
	if got := authRestartHint(ds); got != "qooq down && qooq up" {
		t.Fatalf("no service installed: got %q", got)
	}
	p, err := serviceUnitPath(ds[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := authRestartHint(ds); got != "qooq service uninstall && qooq service install" {
		t.Fatalf("service installed: got %q", got)
	}
}

// A newcomer who has never signed in is pointed at qooq Cloud, not at the
// development server the CLI defaults to.
func TestNotSignedInNamesQooqCloudForNewcomers(t *testing.T) {
	msg := notSignedIn(defaultControlAddr).Error()
	if !strings.Contains(msg, cloudAddr) || strings.Contains(msg, "127.0.0.1") {
		t.Errorf("message = %q, want it to name %s", msg, cloudAddr)
	}
	// Someone who chose another server keeps being told about that one.
	if msg := notSignedIn("https://qooq.example.com").Error(); !strings.Contains(msg, "--control-addr https://qooq.example.com") {
		t.Errorf("message = %q", msg)
	}
}
