package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qooqapp/qooq/pkg/manifest"
)

// What `detector new` writes has to load as it is: a skeleton that fails its
// own checks would greet everyone with an error before they typed anything.
func TestDetectorNewWritesALoadableType(t *testing.T) {
	home := t.TempDir()
	t.Setenv("QOOQ_HOME", home)
	t.Cleanup(func() { manifest.UseDetectors(nil) })

	if err := detectorNewCmd().RunE(nil, []string{"elixir"}); err != nil {
		t.Fatal(err)
	}
	set := useLocalDetectors(io.Discard)
	if len(set.Errors) != 0 || len(set.Detectors) != 1 || set.Detectors[0].Name != "elixir" {
		t.Fatalf("loaded %+v", set)
	}
	if err := detectorNewCmd().RunE(nil, []string{"elixir"}); err == nil {
		t.Fatal("overwrote an existing type")
	}
}

// init and the watcher must agree: a repo matching a custom type gets it from
// init too, and the result validates here.
func TestInitUsesCustomTypes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("QOOQ_HOME", home)
	t.Cleanup(func() { manifest.UseDetectors(nil) })
	dir := filepath.Join(home, "detectors", "deno")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "detector.yaml"), []byte("match:\n  any: [deno.json]\nport: 8000\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "Dockerfile.tmpl"), []byte("FROM denoland/deno\nEXPOSE {{.port}}\n"), 0o644)

	repo := t.TempDir()
	os.WriteFile(filepath.Join(repo, "deno.json"), []byte("{}"), 0o644)
	cmd := initCmd()
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{repo})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(repo, "qooq.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "template: deno") {
		t.Fatalf("qooq.yaml:\n%s", data)
	}
	if strings.Contains(string(data), home) {
		t.Fatal("the generated file names the local detectors directory")
	}
}

func TestUpTellsTheWatcherWhereTypesAre(t *testing.T) {
	env := strings.Join(watcherDaemon().env("/h"), "\n")
	if !strings.Contains(env, "QOOQ_WATCHER_DETECTORS_DIR=/h/detectors") {
		t.Fatalf("env:\n%s", env)
	}
}

func TestDetectorNewRefusesANameThatIsAPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("QOOQ_HOME", home)
	if err := detectorNewCmd().RunE(nil, []string{"../x"}); err == nil {
		t.Fatal("accepted ../x")
	}
	if _, err := os.Stat(filepath.Join(home, "x")); err == nil {
		t.Fatal("created a directory outside detectors/")
	}
}
