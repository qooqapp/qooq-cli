package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// ---- init writes through the atomic, symlink-refusing helper ----------------

func TestInitRefusesASymlinkedManifest(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on windows")
	}
	wd := initDir(t)
	victim := filepath.Join(t.TempDir(), "victim.txt")
	if err := os.WriteFile(victim, []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(wd, "qooq.yaml")); err != nil {
		t.Fatal(err)
	}
	// --force is the only way past "already exists"; it must still not follow the link.
	_, _, err := run(t, initCmd(), "--app", "demo", "--force")
	if err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("err = %v, want a refusal naming the symbolic link", err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep me" {
		t.Errorf("init wrote through the symlink: %q", b)
	}
}

func TestInitDanglingSymlinkIsRefusedToo(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on windows")
	}
	wd := initDir(t)
	target := filepath.Join(t.TempDir(), "not-there")
	if err := os.Symlink(target, filepath.Join(wd, "qooq.yaml")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := run(t, initCmd(), "--app", "demo"); err == nil {
		t.Fatal("init followed a dangling symlink")
	}
	if _, err := os.Lstat(target); err == nil {
		t.Error("init created the link's target")
	}
}

func TestInitWritesARegularFileAndKeepsTheExistsRule(t *testing.T) {
	wd := initDir(t)
	if _, _, err := run(t, initCmd(), "--app", "demo"); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(filepath.Join(wd, "qooq.yaml"))
	if err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("qooq.yaml: %v %v", fi, err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v, want 0644 as before", fi.Mode().Perm())
	}
	if _, _, err := run(t, initCmd(), "--app", "demo"); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Errorf("second init without --force: %v, want the 'already exists' refusal", err)
	}
}

// ---- MCP arguments cannot become flags ------------------------------------

func TestMCPFlagLikeArgumentsAreRefusedBeforeAnythingRuns(t *testing.T) {
	self := fakeSelf(t)
	dir := t.TempDir()
	for _, c := range []struct{ tool, args string }{
		{"qooq_remove", `{"name":"--force"}`},
		{"qooq_stop", `{"name":"-n"}`},
		{"qooq_logs", `{"name":"--yes"}`},
		{"qooq_deploy", `{"path":"` + dir + `","name":"--force"}`},
		{"qooq_deploy", `{"path":"` + dir + `","name":"ok","namespace":"--yes"}`},
		{"qooq_secret_list", `{"namespace":"-n"}`},
		{"qooq_secret_import", `{"path":"--force"}`},
		{"qooq_secret_set", `{"values":{"--force":"x"}}`},
		{"qooq_set_input", `{"name":"ok","values":{"-n":"x"}}`},
	} {
		msgs := mcpSession(t, self,
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+c.tool+`","arguments":`+c.args+`}}`)
		text, isErr := callText(t, msgs[0])
		if !isErr || !strings.Contains(text, `must not start with "-"`) && !strings.Contains(text, "names must not start") {
			t.Errorf("%s %s: isError=%v %q, want a refusal", c.tool, c.args, isErr, text)
		}
		if strings.Contains(text, "arg=") {
			t.Errorf("%s %s reached the CLI:\n%s", c.tool, c.args, text)
		}
	}
}

func TestMCPSecretValuesMayStartWithADash(t *testing.T) {
	// Values travel through files, so a PEM header is a legitimate value.
	msgs := mcpSession(t, fakeSelf(t),
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"qooq_secret_set","arguments":{"values":{"KEY":"-----BEGIN"}}}}`)
	text, isErr := callText(t, msgs[0])
	if isErr || !strings.Contains(text, "file=-----BEGIN") {
		t.Errorf("isError=%v %q", isErr, text)
	}
}

// ---- the sign-in callback server bounds a silent connection ----------------

func TestCallbackServerBoundsHeaderReads(t *testing.T) {
	srv := newCallbackServer(http.NotFoundHandler())
	if srv.ReadHeaderTimeout <= 0 {
		t.Fatal("no ReadHeaderTimeout: a silent local connection is held open for the whole sign-in")
	}
	if srv.WriteTimeout != 0 || srv.ReadTimeout != 0 {
		t.Error("a total timeout would cut off the 30s code exchange the handler waits on")
	}
}

// ---- cloud clients send the CLI's user agent -------------------------------

func uaServer(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.UserAgent())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"slug":"acme"}`))
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), got...) }
}

func TestAuthStatusSendsTheCLIUserAgent(t *testing.T) {
	t.Setenv("QOOQ_HOME", t.TempDir())
	srv, uas := uaServer(t)
	if err := saveLogin(srv.URL, storedLogin{Token: "tok", Account: "acme"}); err != nil {
		t.Fatal(err)
	}
	if err := authStatus(context.Background(), srv.URL); err != nil {
		t.Fatal(err)
	}
	got := uas()
	if len(got) == 0 || got[0] != cliUserAgent() {
		t.Errorf("User-Agent = %q, want %q", got, cliUserAgent())
	}
}

func TestLoginWithTokenSendsTheCLIUserAgent(t *testing.T) {
	t.Setenv("QOOQ_HOME", t.TempDir())
	srv, uas := uaServer(t)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.WriteString("tok\n")
	w.Close()
	old := os.Stdin
	os.Stdin = r
	defer func() { os.Stdin = old }()
	if err := loginWithToken(context.Background(), srv.URL, "acme"); err != nil {
		t.Fatal(err)
	}
	got := uas()
	if len(got) == 0 || got[0] != cliUserAgent() {
		t.Errorf("User-Agent = %q, want %q", got, cliUserAgent())
	}
}
