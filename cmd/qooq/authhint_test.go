package main

import (
	"os"
	"path/filepath"
	"runtime"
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
