package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func runValidate(t *testing.T, files map[string]string) error {
	t.Helper()
	t.Setenv("QOOQ_HOME", t.TempDir()) // no custom detectors from this machine
	dir := t.TempDir()
	writeFiles(t, dir, files)
	cmd := manifestValidateCmd()
	var out, errs bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errs)
	cmd.SetArgs([]string{filepath.Join(dir, "qooq.yaml")})
	return cmd.Execute()
}

// validate must fail for what the deploy would fail for: before, all three of
// these said "qooq.yaml: ok" and the deploy then failed or silently dropped
// the database.
func TestValidateCatchesWhatTheDeployWouldFailOn(t *testing.T) {
	for _, tc := range []struct {
		name     string
		manifest string
		extra    map[string]string
		want     string
	}{
		{"misspelled section", "version: 1\napp: x\nservcies:\n  db:\n    type: postgres\n",
			map[string]string{"index.html": "x"}, `did you mean "services"`},
		{"misspelled service type", "version: 1\napp: x\nservices:\n  db:\n    type: postgress\n",
			map[string]string{"index.html": "x"}, `did you mean "postgres"`},
		{"misspelled nested key", "version: 1\napp: x\nbuild:\n  templte: static-nginx\n",
			map[string]string{"index.html": "x"}, `unknown key "build.templte"`},
		{"misspelled key under a service", "version: 1\napp: x\nservices:\n  db:\n    type: postgres\n    vesion: \"16\"\n",
			map[string]string{"index.html": "x"}, `did you mean "version"`},
		{"nothing to build", "version: 1\napp: x\nservices:\n  db:\n    type: postgres\n",
			map[string]string{"notes.txt": "x"}, "no build: section"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{"qooq.yaml": tc.manifest}
			for k, v := range tc.extra {
				files[k] = v
			}
			err := runValidate(t, files)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

// A services-only qooq.yaml next to a Node app is fine: detection builds it.
func TestValidateAcceptsServicesOnlyNextToADetectableApp(t *testing.T) {
	err := runValidate(t, map[string]string{
		"qooq.yaml":    "version: 1\napp: notes\nservices:\n  db:\n    type: postgres\n",
		"package.json": `{"name":"notes","scripts":{"start":"node server.js"}}`,
	})
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
}
