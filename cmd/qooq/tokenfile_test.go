package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func useTokenFile(t *testing.T, path string) {
	t.Helper()
	old := tokenFile
	tokenFile = path
	t.Cleanup(func() { tokenFile = old; maskFiles = nil })
}

func writeTok(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "tok")
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	return p
}

// --token-file beats QOOQ_CONTROL_TOKEN and a stored login; whitespace is trimmed.
func TestTokenFilePrecedence(t *testing.T) {
	srv := httptest.NewServer(&fakeControl{lists: []string{list(proj("success", 1, "", ""))}})
	defer srv.Close()
	t.Setenv("QOOQ_HOME", t.TempDir())
	t.Setenv(envControlToken, "wrong-env-token")
	t.Setenv(envAccount, "acme")
	if err := saveLogin(srv.URL, storedLogin{Token: "revoked", Account: "other"}); err != nil {
		t.Fatal(err)
	}
	tf := writeTok(t, "  tok\n", 0o600)
	useTokenFile(t, tf)
	creds, err := resolveCloudCtx(context.Background(), srv.URL, "")
	if err != nil || creds.token != "tok" || creds.account != "acme" || !creds.fromEnv || !creds.fromFile {
		t.Fatalf("creds %v token=%q err=%v", creds, creds.token, err)
	}
	out, _, err := runProject(t, srv, "ls", "--token-file", tf)
	if err != nil || !strings.Contains(out, "web") {
		t.Fatalf("ls: %q %v", out, err)
	}
	if strings.Contains(creds.String(), "tok\n") || !strings.Contains(creds.String(), "--token-file") {
		t.Fatalf("String(): %s", creds)
	}
}

// Without an account, a file token needs one like an env token does.
func TestTokenFileNeedsAccount(t *testing.T) {
	t.Setenv("QOOQ_HOME", t.TempDir())
	t.Setenv(envAccount, "")
	useTokenFile(t, writeTok(t, "tok", 0o600))
	old := httptest.NewServer(http.NotFoundHandler())
	defer old.Close()
	if _, err := resolveCloudCtx(context.Background(), old.URL, ""); !errors.Is(err, errNoAccount) {
		t.Fatalf("err = %v", err)
	}
	if c, err := resolveCloudCtx(context.Background(), "http://x.test", "acme"); err != nil || c.account != "acme" {
		t.Fatalf("--account: %v %v", c, err)
	}
}

func TestTokenFileFromStdin(t *testing.T) {
	r, w, _ := os.Pipe()
	w.WriteString("stdin-token\n")
	w.Close()
	old := os.Stdin
	os.Stdin = r
	stdinTokenOnce = sync.Once{}
	t.Cleanup(func() { os.Stdin = old; stdinTokenOnce = sync.Once{} })
	t.Setenv("QOOQ_HOME", t.TempDir())
	useTokenFile(t, "-")
	c, err := resolveCloudCtx(context.Background(), "http://x.test", "acme")
	if err != nil || c.token != "stdin-token" {
		t.Fatalf("%v %v", c, err)
	}
	// Read once: a second resolve reuses it rather than hitting EOF.
	if c, err = resolveCloudCtx(context.Background(), "http://x.test", "acme"); err != nil || c.token != "stdin-token" {
		t.Fatalf("second: %v %v", c, err)
	}
}

func TestTokenFileRejections(t *testing.T) {
	if _, err := readTokenFile(writeTok(t, " \n\t", 0o600)); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Errorf("empty: %v", err)
	}
	if _, err := readTokenFile(writeTok(t, strings.Repeat("a", 4097), 0o600)); err == nil || !strings.Contains(err.Error(), "larger") {
		t.Errorf("large: %v", err)
	}
	if _, err := readTokenFile(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("missing file accepted")
	}
	if _, err := readTokenFile(t.TempDir()); err == nil {
		t.Error("a directory was accepted")
	}
	if runtime.GOOS == "windows" {
		return
	}
	p := writeTok(t, "secret-token-value", 0o644)
	os.Chmod(p, 0o644)
	_, err := readTokenFile(p)
	if err == nil || !strings.Contains(err.Error(), "chmod 600") || strings.Contains(err.Error(), "secret-token-value") {
		t.Errorf("mode 644: %v", err)
	}
}

// A token from a file is masked in error text exactly like the env token.
func TestTokenFileIsMasked(t *testing.T) {
	useTokenFile(t, writeTok(t, "file-token-0123456789", 0o600))
	if _, err := readTokenFile(tokenFile); err != nil {
		t.Fatal(err)
	}
	got := maskToken(errors.New("upstream said bad file-token-0123456789 here")).Error()
	if strings.Contains(got, "file-token") || !strings.Contains(got, "***") {
		t.Fatalf("not masked: %s", got)
	}
}

func TestTokenFileAuthStatusSource(t *testing.T) {
	srv := httptest.NewServer(&fakeControl{})
	defer srv.Close()
	t.Setenv("QOOQ_HOME", t.TempDir())
	t.Setenv(envAccount, "acme")
	useTokenFile(t, writeTok(t, "tok", 0o600))
	var b strings.Builder
	_ = envAuthStatus(t.Context(), &b, srv.URL, "")
	if !strings.Contains(b.String(), "token from file") || strings.Contains(b.String(), "tok\n") {
		t.Fatalf("status:\n%s", b.String())
	}
}

// mcp install registers the path, never the token.
func TestMCPInstallTokenFileArgs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	p := writeTok(t, "never-in-config-0123456789", 0o600)
	cmd := mcpInstallCmd()
	cmd.SetArgs([]string{"--agent", "cursor", "--cloud-token-file", p})
	cmd.SetErr(&strings.Builder{})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(home, ".cursor", "mcp.json"))
	if !strings.Contains(string(data), `"--token-file"`) || !strings.Contains(string(data), filepath.ToSlash(p)) && !strings.Contains(string(data), p) {
		t.Fatalf("mcp.json lacks --token-file PATH:\n%s", data)
	}
	if strings.Contains(string(data), "never-in-config") {
		t.Fatalf("token value in registration:\n%s", data)
	}

	codex := filepath.Join(t.TempDir(), "c.toml")
	if added, err := addCodexServer(codex, "/opt/qooq", "--token-file", p); err != nil || !added {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(codex)
	if !strings.Contains(string(data), `args = ["mcp", "--token-file", `) || strings.Contains(string(data), "never-in-config") {
		t.Fatalf("config.toml:\n%s", data)
	}

	// A bad file is refused at install time.
	bad := mcpInstallCmd()
	bad.SetArgs([]string{"--agent", "cursor", "--cloud-token-file", filepath.Join(t.TempDir(), "nope")})
	bad.SetErr(&strings.Builder{})
	if bad.Execute() == nil {
		t.Fatal("missing token file accepted")
	}
}

// tokenServer answers GET /apis/v1/token like a current server (info == "")
// or, with code != 0, with that status; /accounts/{slug} always works.
func tokenServer(t *testing.T, info string, code int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fake-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.URL.Path == "/apis/v1/token":
			if code != 0 {
				w.WriteHeader(code)
				_, _ = w.Write([]byte(`{"error":{"code":"token_required","message":"x"}}`))
				return
			}
			_, _ = w.Write([]byte(info))
		case strings.HasPrefix(r.URL.Path, "/apis/v1/accounts/"):
			_, _ = w.Write([]byte(`{"slug":"acme","kind":"org"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

const tokenInfoJSON = `{"account":"acme","name":"ci\u001b[31m","preset":"deployer","scopes":["prod/*"],"effective_actions":["project.list","project.deploy"]}`

func TestAuthStatusShowsTokenInfo(t *testing.T) {
	srv := tokenServer(t, tokenInfoJSON, 0)
	t.Setenv("QOOQ_HOME", t.TempDir())
	t.Setenv(envAccount, "")
	useTokenFile(t, writeTok(t, "fake-tok", 0o600))
	var out bytes.Buffer
	// No account given: the token endpoint supplies it.
	if err := envAuthStatus(context.Background(), &out, srv.URL, ""); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"token    ci", "preset   deployer", "scopes   prod/*", "actions  project.list, project.deploy"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "\x1b") || strings.Contains(out.String(), "fake-tok") {
		t.Errorf("unsanitized or leaked: %q", out.String())
	}
}

func TestAuthStatusSkipsTokenBlockOnOldServer(t *testing.T) {
	for _, code := range []int{http.StatusNotFound, http.StatusBadRequest} {
		srv := tokenServer(t, "", code)
		t.Setenv("QOOQ_HOME", t.TempDir())
		useTokenFile(t, writeTok(t, "fake-tok", 0o600))
		var out bytes.Buffer
		if err := envAuthStatus(context.Background(), &out, srv.URL, "acme"); err != nil {
			t.Fatalf("%d: %v", code, err)
		}
		if strings.Contains(out.String(), "preset") || !strings.Contains(out.String(), "account  acme") {
			t.Errorf("%d: %q", code, out.String())
		}
		// And without an account the old error stays.
		t.Setenv(envAccount, "")
		if _, err := resolveCloudCtx(context.Background(), srv.URL, ""); !errors.Is(err, errNoAccount) {
			t.Errorf("%d: err = %v", code, err)
		}
	}
}

func TestTokenFileOnlyOnCloudCommands(t *testing.T) {
	root := newRootCmd()
	for _, args := range [][]string{{"component", "ls"}, {"watch", "ls"}, {"mcp", "install"}} {
		root.SetArgs(append(args, "--token-file", "x"))
		root.SetOut(&bytes.Buffer{})
		root.SetErr(&bytes.Buffer{})
		if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "unknown flag") {
			t.Errorf("%v: err = %v", args, err)
		}
		root = newRootCmd()
	}
	root.SetArgs([]string{"deploy", t.TempDir(), "--token-file", "x"})
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "--cloud") {
		t.Errorf("deploy: err = %v", err)
	}
}

func TestCodexExistingRegistrationReportsUnappliedTokenFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", home)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[mcp_servers.qooq]\ncommand = \"x\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := mcpInstallCmd()
	var errb bytes.Buffer
	cmd.SetErr(&errb)
	cmd.SetOut(&errb)
	cmd.SetArgs([]string{"--agent", "codex", "--cloud-token-file", writeTok(t, "fake-tok", 0o600)})
	if err := cmd.Execute(); err == nil || !strings.Contains(errb.String(), "NOT applied") || !strings.Contains(errb.String(), "--token-file") || strings.Contains(errb.String(), "fake-tok") {
		t.Fatalf("err=%v out=%s", err, errb.String())
	}
}

func TestLoginLogoutIgnoreExplicitTokenForAddress(t *testing.T) {
	t.Setenv("QOOQ_HOME", t.TempDir())
	t.Setenv("QOOQ_CONTROL_ADDR", "")
	t.Setenv(envControlToken, "fake-tok")
	if err := saveLogin("http://dev.example:9", storedLogin{Token: "t", Account: "a", SignedInAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if got := storedControlAddr(""); got != "http://dev.example:9" {
		t.Errorf("stored = %s", got)
	}
	if got := controlAddr(""); got != cloudAddr {
		t.Errorf("explicit = %s", got)
	}
}

// A revoked token is reported as not accepted, not as a missing account.
func TestResolveCloudRevokedTokenIsNotNoAccount(t *testing.T) {
	srv := tokenServer(t, tokenInfoJSON, 0)
	t.Setenv("QOOQ_HOME", t.TempDir())
	t.Setenv(envAccount, "")
	useTokenFile(t, writeTok(t, "revoked-tok", 0o600))
	_, err := resolveCloudCtx(context.Background(), srv.URL, "")
	if err == nil || errors.Is(err, errNoAccount) || !strings.Contains(err.Error(), "not accepted") || strings.Contains(err.Error(), "revoked-tok") {
		t.Fatalf("err = %v", err)
	}
}

// An unreachable server is reported as such, with the token masked.
func TestResolveCloudUnreachableIsNotNoAccount(t *testing.T) {
	srv := tokenServer(t, tokenInfoJSON, 0)
	url := srv.URL
	srv.Close()
	t.Setenv("QOOQ_HOME", t.TempDir())
	t.Setenv(envAccount, "")
	useTokenFile(t, writeTok(t, "fake-tok", 0o600))
	_, err := resolveCloudCtx(context.Background(), url, "")
	if err == nil || errors.Is(err, errNoAccount) || strings.Contains(err.Error(), "fake-tok") {
		t.Fatalf("err = %v", err)
	}
}

// A scoped token without account.read: status falls back to the token endpoint.
func TestAuthStatusScopedTokenWithoutAccountRead(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fake-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/apis/v1/token" {
			_, _ = w.Write([]byte(tokenInfoJSON))
			return
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"code":"token_forbidden","message":"x"}}`))
	}))
	defer srv.Close()
	t.Setenv("QOOQ_HOME", t.TempDir())
	t.Setenv(envAccount, "acme")
	useTokenFile(t, writeTok(t, "fake-tok", 0o600))
	var out bytes.Buffer
	if err := envAuthStatus(context.Background(), &out, srv.URL, ""); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"account  acme", "cannot read account details", "preset   deployer"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "not accepted") {
		t.Errorf("reported as rejected: %s", out.String())
	}
}

// A stored login also shows the token block when the server has one.
func TestAuthStatusStoredLoginShowsTokenInfo(t *testing.T) {
	srv := tokenServer(t, tokenInfoJSON, 0)
	t.Setenv("QOOQ_HOME", t.TempDir())
	if err := saveLogin(srv.URL, storedLogin{Token: "fake-tok", Account: "acme"}); err != nil {
		t.Fatal(err)
	}
	r, w, _ := os.Pipe()
	old := os.Stdout
	os.Stdout = w
	err := authStatus(context.Background(), srv.URL)
	w.Close()
	os.Stdout = old
	b := new(bytes.Buffer)
	_, _ = b.ReadFrom(r)
	if err != nil || !strings.Contains(b.String(), "preset   deployer") {
		t.Fatalf("%v: %s", err, b.String())
	}
}
