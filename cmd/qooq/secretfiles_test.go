package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const saKey = `{"type": "service_account", "project_id": "p", "private_key": "-----BEGIN PRIVATE KEY-----\nabc\n-----END PRIVATE KEY-----\n"}`

// Each class of secret file is left out of a plain directory and reported,
// while ordinary files that merely look similar are still sent.
func TestNonGitDirectorySkipsSecretFileClasses(t *testing.T) {
	secrets := map[string]string{
		"server.pem": "x", "tls/site.key": "x", "cert.p12": "x", "cert.pfx": "x",
		"id_rsa": "x", "id_rsa.pub": "x", "keys/id_ed25519": "x", "id_ecdsa": "x",
		".npmrc": "x", ".pypirc": "x", ".netrc": "x",
		"kubeconfig": "x", "dev.kubeconfig": "x",
		"deploy/sa.json": saKey,
		"UPPER.PEM":      "x",
	}
	normal := map[string]string{
		"package.json": `{"name":"x"}`, "data.json": `{"type":"city","rows":[1,2]}`,
		"keyboard.js": "k", "monkey.txt": "m", "src/key.go": "k",
		// Right type, no private key: not a credential.
		"public.json": `{"type":"service_account","client_email":"a@b"}`,
		"npmrc.md":    "doc", "index.html": "hi",
	}
	dir := t.TempDir()
	writeFiles(t, dir, secrets)
	writeFiles(t, dir, normal)
	set, err := listFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	for name := range secrets {
		if !contains(set.SecretSkipped, name) {
			t.Errorf("%s was not reported as skipped: %v", name, set.SecretSkipped)
		}
		if contains(set.Files, name) {
			t.Errorf("%s would be uploaded", name)
		}
	}
	for name := range normal {
		if !contains(set.Files, name) {
			t.Errorf("%s was left out", name)
		}
		if contains(set.SecretSkipped, name) {
			t.Errorf("%s reported as a secret", name)
		}
	}
	if len(set.SecretWarned) != 0 || len(set.EnvSkipped) != 0 {
		t.Errorf("warned=%v env=%v", set.SecretWarned, set.EnvSkipped)
	}
}

// A big JSON file is not read to decide: the check has a size cap.
func TestServiceAccountSniffIsCapped(t *testing.T) {
	dir := t.TempDir()
	pad := strings.Repeat("x", maxSecretSniffBytes)
	writeFiles(t, dir, map[string]string{"big.json": `{"type":"service_account","private_key":"k","pad":"` + pad + `"}`})
	if isServiceAccountKey(dir, "big.json") {
		t.Error("a file over the cap was sniffed")
	}
	writeFiles(t, dir, map[string]string{"bad.json": `{not json`})
	if isServiceAccountKey(dir, "bad.json") {
		t.Error("invalid JSON matched")
	}
}

// In a git repository .gitignore decides: a secret-looking file that is not
// ignored is still sent, with a warning; an ignored one is simply absent.
func TestGitDirectoryWarnsAboutSecretFilesButSendsThem(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	writeFiles(t, dir, map[string]string{
		".gitignore": "ignored.pem\n",
		"app.js":     "a", "server.pem": "x", "sa.json": saKey, "ignored.pem": "x", "package.json": "{}",
	})
	set, err := listFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(set.Files, ","), ".gitignore,app.js,package.json,sa.json,server.pem"; got != want {
		t.Errorf("files = %s, want %s", got, want)
	}
	if got, want := strings.Join(set.SecretWarned, ","), "sa.json,server.pem"; got != want {
		t.Errorf("warned = %s, want %s", got, want)
	}
	if len(set.SecretSkipped) != 0 {
		t.Errorf("skipped in a git repo: %v", set.SecretSkipped)
	}
}

// What the person sees on `qooq deploy`: the skipped files with the reason,
// and in a git repo the warning.
func TestDeployReportsSkippedAndWarnedSecretFiles(t *testing.T) {
	for _, tc := range []struct {
		name  string
		git   bool
		wants []string
	}{
		{"plain", false, []string{"not uploading 1 secret file(s): server.pem"}},
		{"git", true, []string{"warning: uploading 1 file(s) that look like secrets: server.pem"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.git {
				git(t, dir, "init", "-q")
			}
			writeFiles(t, dir, map[string]string{"index.html": "hi", "server.pem": "x", "qooq.yaml": "version: 1\napp: site\n"})
			f := &fakeUploadControl{queued: true, gens: []string{
				uploadProj("success", 6, "2026-11-03T10:00:00Z", `,"endpoints":["http://1.2.3.4:19000"],"phase":"Running"`),
			}}
			srv := httptest.NewServer(f)
			defer srv.Close()
			signIn(t, srv)
			_, errs, err := runDeployCmd(t, srv, dir)
			if err != nil {
				t.Fatalf("deploy: %v\n%s", err, errs)
			}
			for _, w := range tc.wants {
				if !strings.Contains(errs, w) {
					t.Errorf("stderr lacks %q:\n%s", w, errs)
				}
			}
			sent := contains(f.uploads[0], "server.pem")
			if sent != tc.git {
				t.Errorf("server.pem sent=%v, want %v (%v)", sent, tc.git, f.uploads[0])
			}
		})
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func mode(t *testing.T, p string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

func noTempLeft(t *testing.T, dir string) {
	t.Helper()
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("temporary file left behind: %s", e.Name())
		}
	}
}

func TestWriteSecretFileReplacesAndTightensMode(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "backup.db")
	if err := os.WriteFile(p, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeSecretFile(p, func(w io.Writer) error { _, err := w.Write([]byte("new")); return err }); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != "new" {
		t.Errorf("content = %q", b)
	}
	if runtime.GOOS != "windows" && mode(t, p) != 0o600 {
		t.Errorf("mode = %v, want 0600", mode(t, p))
	}
	noTempLeft(t, dir)
}

func TestWriteSecretFileRefusesASymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on windows")
	}
	dir := t.TempDir()
	dest := filepath.Join(dir, "victim")
	if err := os.WriteFile(dest, []byte("untouched"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "backup.db")
	if err := os.Symlink(dest, link); err != nil {
		t.Fatal(err)
	}
	called := false
	err := writeSecretFile(link, func(w io.Writer) error { called = true; return nil })
	if err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("err = %v", err)
	}
	if called {
		t.Error("fill ran before the symlink was refused")
	}
	if b, _ := os.ReadFile(dest); string(b) != "untouched" {
		t.Errorf("link destination changed: %q", b)
	}
	if fi, _ := os.Lstat(link); fi.Mode()&os.ModeSymlink == 0 {
		t.Error("the link was replaced")
	}
	noTempLeft(t, dir)
}

// A failing writer leaves the earlier file exactly as it was, and no temp.
func TestWriteSecretFileFailureLeavesNothingPartial(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "backup.db")
	if err := os.WriteFile(p, []byte("earlier"), 0o600); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("stream cut")
	err := writeSecretFile(p, func(w io.Writer) error { w.Write([]byte("half")); return boom })
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if b, _ := os.ReadFile(p); string(b) != "earlier" {
		t.Errorf("target = %q", b)
	}
	noTempLeft(t, dir)

	// And with no earlier file there is nothing at all afterwards.
	q := filepath.Join(dir, "fresh.db")
	_ = writeSecretFile(q, func(w io.Writer) error { return boom })
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if e.Name() == "fresh.db" || strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("left behind: %s", e.Name())
		}
	}
}

// Concurrent writers never share a temporary file: every result is one
// complete document.
func TestWriteSecretFileConcurrentWritersDoNotClobber(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "auth.json")
	done := make(chan error, 8)
	for i := 0; i < 8; i++ {
		go func() { done <- writeSecretBytes(p, bytes.Repeat([]byte("a"), 4096)) }()
	}
	for i := 0; i < 8; i++ {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	if b, _ := os.ReadFile(p); len(b) != 4096 {
		t.Errorf("len = %d", len(b))
	}
	noTempLeft(t, dir)
}

func TestWriteConfigFileKeepsModeAndFollowsLinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("modes and symlinks differ on windows")
	}
	dir := t.TempDir()
	// New file: 0600, because it may hold other servers' tokens.
	p := filepath.Join(dir, "mcp.json")
	if err := writeConfigFile(p, []byte("{}\n")); err != nil || mode(t, p) != 0o600 {
		t.Fatalf("new file: err=%v mode=%v", err, mode(t, p))
	}
	// Existing file: the owner's mode survives.
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeConfigFile(p, []byte("{\"a\":1}\n")); err != nil || mode(t, p) != 0o644 {
		t.Fatalf("existing: err=%v mode=%v", err, mode(t, p))
	}
	// A symlinked config stays a link; its target changes.
	real := filepath.Join(dir, "dotfiles-mcp.json")
	os.WriteFile(real, []byte("old"), 0o600)
	link := filepath.Join(dir, "linked.json")
	os.Symlink(real, link)
	if err := writeConfigFile(link, []byte("new")); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Lstat(link); fi.Mode()&os.ModeSymlink == 0 {
		t.Error("link replaced")
	}
	if b, _ := os.ReadFile(real); string(b) != "new" {
		t.Errorf("target = %q", b)
	}
}

func TestProjectCreateReadsSecretsFromFileAndStdin(t *testing.T) {
	f := &fakeControl{lists: []string{list(proj("never", 0, "", ""))}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	signIn(t, srv)

	tokFile := filepath.Join(t.TempDir(), "tok")
	os.WriteFile(tokFile, []byte("ghp_fromfile\n"), 0o600)
	if _, errOut, err := runProject(t, srv, "create", "web", "--repo", "https://g/x", "--auth-token", "@"+tokFile); err != nil {
		t.Fatalf("%v %s", err, errOut)
	}
	if !strings.Contains(f.createBody, `"ghp_fromfile"`) || strings.Contains(f.createBody, tokFile) {
		t.Errorf("body = %s", f.createBody)
	}

	run := func(stdin string, args ...string) error {
		cmd := projectCmd()
		cmd.SetIn(strings.NewReader(stdin))
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(append(args, "--addr", srv.URL))
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		return cmd.ExecuteContext(context.Background())
	}
	if err := run("ghp_stdin\n", "create", "web", "--repo", "https://g/x", "--auth-token", "-"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.createBody, `"ghp_stdin"`) {
		t.Errorf("body = %s", f.createBody)
	}
	if err := run("user:pw\n", "create", "web", "--image", "nginx", "--registry-auth", "-"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.createBody, "user:pw") {
		t.Errorf("body = %s", f.createBody)
	}
	// A missing file names the flag, not just the path.
	err := run("", "create", "web", "--repo", "https://g/x", "--auth-token", "@/nonexistent/tok")
	if err == nil || !strings.Contains(err.Error(), "--auth-token") {
		t.Errorf("err = %v", err)
	}
}

// Both backup commands stream through the helper: a good stream replaces an
// older, looser file with a 0600 one; a failed stream leaves the older file
// alone and nothing else behind.
func TestBackupCommandsWriteSafely(t *testing.T) {
	t.Setenv("QOOQ_HOME", t.TempDir())
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "SNAPSHOT") }))
	defer good.Close()
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"boom"}`, 500)
	}))
	defer bad.Close()

	runners := map[string]func(srv *httptest.Server, file string) error{
		"system": func(srv *httptest.Server, file string) error {
			root := newRootCmd()
			root.SetOut(io.Discard)
			root.SetErr(io.Discard)
			root.SetArgs([]string{"--addr", srv.URL, "system", "backup", file})
			return root.ExecuteContext(context.Background())
		},
		"watch": func(srv *httptest.Server, file string) error {
			_, err := runWatch(t, srv.URL, "backup", file)
			return err
		},
	}
	for name, run := range runners {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(dir, "snap.db")
			os.WriteFile(file, []byte("older backup"), 0o644)
			if err := run(bad, file); err == nil {
				t.Fatal("a failed stream reported success")
			}
			if b, _ := os.ReadFile(file); string(b) != "older backup" {
				t.Errorf("earlier backup damaged: %q", b)
			}
			noTempLeft(t, dir)
			if err := run(good, file); err != nil {
				t.Fatal(err)
			}
			if b, _ := os.ReadFile(file); string(b) != "SNAPSHOT" {
				t.Errorf("content = %q", b)
			}
			if runtime.GOOS != "windows" && mode(t, file) != 0o600 {
				t.Errorf("mode = %v", mode(t, file))
			}
			noTempLeft(t, dir)
		})
	}
}
