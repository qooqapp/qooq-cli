package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// "-" sends the snapshot to stdout and nothing else: a "written to" line in
// the same stream would corrupt the backup being piped.
func TestBackupToStdout(t *testing.T) {
	t.Setenv("QOOQ_HOME", t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "SNAPSHOT") }))
	defer srv.Close()

	root := newRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(io.Discard)
	root.SetArgs([]string{"--addr", srv.URL, "system", "backup", "-"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if out.String() != "SNAPSHOT" {
		t.Errorf("system backup stdout = %q, want only the snapshot", out.String())
	}

	got, err := runWatch(t, srv.URL, "backup", "-")
	if err != nil {
		t.Fatal(err)
	}
	if got != "SNAPSHOT" {
		t.Errorf("watch backup stdout = %q, want only the snapshot", got)
	}
}

// One stdin, two flags asking for it: the second would get an empty value and
// fail later as a bad credential; say so here instead.
func TestProjectCreateRefusesAnEmptyStdinSecret(t *testing.T) {
	f := &fakeControl{lists: []string{list(proj("never", 0, "", ""))}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	signIn(t, srv)

	for _, tc := range []struct {
		name, stdin string
		args        []string
	}{
		{"nothing piped", "", []string{"create", "web", "--repo", "https://g/x", "--auth-token", "-"}},
		{"both flags", "ghp_x\n", []string{"create", "web", "--image", "nginx", "--registry-auth", "-", "--auth-token", "-"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := projectCmd()
			cmd.SetIn(strings.NewReader(tc.stdin))
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SetArgs(append(tc.args, "--addr", srv.URL))
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			err := cmd.ExecuteContext(context.Background())
			if err == nil || !strings.Contains(err.Error(), "nothing on stdin") {
				t.Fatalf("err = %v, want the empty-stdin error", err)
			}
		})
	}
}

// The local `qooq deploy` path skips and reports secret files too, not only
// the cloud one.
func TestLocalDeploySkipsSecretFiles(t *testing.T) {
	f := &fakeUploadWatcher{}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"index.html": "<h1>hi</h1>", "server.pem": "x"})

	_, errs, err := runLocalDeployCmd(t, srv.URL, dir, "--name", "site", "--timeout", "2s")
	if err != nil {
		t.Fatalf("deploy: %v\n%s", err, errs)
	}
	if joined := strings.Join(f.uploaded, ","); strings.Contains(joined, "server.pem") || !strings.Contains(joined, "index.html") {
		t.Fatalf("uploaded %v: want index.html and never server.pem", f.uploaded)
	}
	if !strings.Contains(errs, "not uploading 1 secret file(s): server.pem") {
		t.Fatalf("the skipped secret file is not mentioned: %s", errs)
	}
}
