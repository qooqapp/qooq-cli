package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/spf13/cobra"
)

// Coverage for the cloud-token surface: which token a command sends, how the
// account is found, and that the token never comes back out.

type recReq struct{ method, path, query, auth string }

// recSrv records every request and answers any token. /apis/v1/token answers
// tokenCode/tokenBody (default: 200 naming account "auto"). next, when set,
// serves everything else.
type recSrv struct {
	mu        sync.Mutex
	reqs      []recReq
	tokenHits int
	tokenCode int
	tokenBody string
	next      http.Handler
}

func (s *recSrv) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.reqs = append(s.reqs, recReq{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization")})
	isToken := r.URL.Path == "/apis/v1/token"
	if isToken {
		s.tokenHits++
	}
	code, body := s.tokenCode, s.tokenBody
	s.mu.Unlock()
	switch {
	case isToken:
		if code == 0 {
			code, body = 200, `{"account":"auto"}`
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	case s.next != nil:
		s.next.ServeHTTP(w, r)
	case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/projects"):
		_, _ = w.Write([]byte(list(proj("success", 1, "", ""))))
	case r.Method == "GET" && strings.Contains(r.URL.Path, "/accounts/") && !strings.Contains(r.URL.Path, "/projects"):
		_, _ = w.Write([]byte(`{"slug":"x","kind":"org"}`))
	case strings.HasSuffix(r.URL.Path, "/logs") || strings.HasSuffix(r.URL.Path, "/build-log"):
		_, _ = w.Write([]byte("hello\n"))
	default:
		w.WriteHeader(202)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}
}

func (s *recSrv) snapshot() []recReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]recReq(nil), s.reqs...)
}

func (s *recSrv) hits() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tokenHits
}

func newRecSrv(t *testing.T) (*recSrv, *httptest.Server) {
	t.Helper()
	s := &recSrv{}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return s, srv
}

func runCobra(cmd *cobra.Command, args ...string) (string, string, error) {
	var o, e bytes.Buffer
	cmd.SetOut(&o)
	cmd.SetErr(&e)
	cmd.SetArgs(args)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	err := cmd.ExecuteContext(context.Background())
	return o.String(), e.String(), err
}

func resetTokenGlobals(t *testing.T) {
	t.Helper()
	accountCache.Range(func(k, _ any) bool { accountCache.Delete(k); return true })
	t.Cleanup(func() {
		tokenFile = ""
		maskFiles = nil
		accountCache.Range(func(k, _ any) bool { accountCache.Delete(k); return true })
	})
}

// wantAll fails unless there was at least one request and every one of them
// (except the token lookup) carried bearer and named account in its path.
func wantAll(t *testing.T, label string, reqs []recReq, bearer, account string) {
	t.Helper()
	n := 0
	for _, r := range reqs {
		if r.path == "/apis/v1/token" {
			continue
		}
		n++
		if r.auth != "Bearer "+bearer {
			t.Errorf("%s: %s %s sent %q, want Bearer %s", label, r.method, r.path, r.auth, bearer)
		}
		if !strings.Contains(r.path, "/accounts/"+account) {
			t.Errorf("%s: %s %s does not name account %s", label, r.method, r.path, account)
		}
	}
	if n == 0 {
		t.Errorf("%s: no request reached the server", label)
	}
}

// --token-file > QOOQ_CONTROL_TOKEN > stored login, for every command that
// takes the token.
func TestTokenPrecedenceForEveryCloudCommand(t *testing.T) {
	resetTokenGlobals(t)
	t.Setenv("QOOQ_HOME", t.TempDir())
	rec, srv := newRecSrv(t)
	if err := saveLogin(srv.URL, storedLogin{Token: "stored-tok", Account: "storedacct"}); err != nil {
		t.Fatal(err)
	}
	tf := writeTok(t, "file-tok\n", 0o600)

	projectCmds := [][]string{
		{"ls"}, {"get", "web"}, {"deploy", "web"}, {"logs", "web"}, {"logs", "web", "--build"},
		{"rm", "web", "--yes"}, {"rollback", "web"},
	}
	type tier struct {
		name, bearer, account string
		env, acct             string
		withFile              bool
	}
	for _, tr := range []tier{
		{"file wins over env and stored", "file-tok", "envacct", "env-tok", "envacct", true},
		{"env wins over stored", "env-tok", "envacct", "env-tok", "envacct", false},
		{"stored login", "stored-tok", "storedacct", "", "", false},
	} {
		t.Setenv(envControlToken, tr.env)
		t.Setenv(envAccount, tr.acct)
		for _, args := range projectCmds {
			rec.mu.Lock()
			rec.reqs = nil
			rec.mu.Unlock()
			full := append([]string{}, args...)
			full = append(full, "--addr", srv.URL)
			if tr.withFile {
				full = append(full, "--token-file", tf)
			}
			_, _, _ = runCobra(projectCmd(), full...)
			wantAll(t, tr.name+": project "+strings.Join(args, " "), rec.snapshot(), tr.bearer, tr.account)
		}
		// auth status
		rec.mu.Lock()
		rec.reqs = nil
		rec.mu.Unlock()
		full := []string{"status", "--control-addr", srv.URL}
		if tr.withFile {
			full = append(full, "--token-file", tf)
		}
		_, _, _ = runCobra(authCmd(), full...)
		wantAll(t, tr.name+": auth status", rec.snapshot(), tr.bearer, tr.account)
	}
}

func TestDeployCloudTokenPrecedence(t *testing.T) {
	resetTokenGlobals(t)
	t.Setenv("QOOQ_HOME", t.TempDir())
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"index.html": "hi", "qooq.yaml": "version: 1\napp: site\n"})
	up := &fakeUploadControl{queued: true, gens: []string{
		uploadProj("success", 6, "2026-11-03T10:00:00Z", `,"endpoints":["https://site.example.test"],"phase":"Running"`),
	}}
	rec := &recSrv{next: up}
	srv := httptest.NewServer(rec)
	defer srv.Close()
	if err := saveLogin(srv.URL, storedLogin{Token: "stored-tok", Account: "storedacct"}); err != nil {
		t.Fatal(err)
	}
	tf := writeTok(t, "file-tok", 0o600)
	for _, c := range []struct {
		name, env, bearer, account string
		file                       bool
	}{
		{"file", "env-tok", "file-tok", "envacct", true},
		{"env", "env-tok", "env-tok", "envacct", false},
		{"stored", "", "stored-tok", "storedacct", false},
	} {
		t.Setenv(envControlToken, c.env)
		t.Setenv(envAccount, map[bool]string{true: "envacct"}[c.env != ""])
		rec.mu.Lock()
		rec.reqs = nil
		rec.mu.Unlock()
		args := []string{dir, "--cloud", "--addr", srv.URL}
		if c.file {
			args = append(args, "--token-file", tf)
		}
		pollEvery = 5 * 1000 * 1000
		if _, errs, err := runCobra(deployDirCmd(), args...); err != nil {
			t.Fatalf("%s: %v\n%s", c.name, err, errs)
		}
		wantAll(t, "deploy --cloud "+c.name, rec.snapshot(), c.bearer, c.account)
	}
}

// The MCP server follows the same precedence, for the token and the account.
func TestMCPCloudTokenPrecedence(t *testing.T) {
	resetTokenGlobals(t)
	rec, srv := newRecSrv(t)
	t.Setenv("QOOQ_HOME", t.TempDir())
	t.Setenv("QOOQ_CONTROL_ADDR", srv.URL)
	t.Setenv(envControlToken, "env-tok")
	t.Setenv(envAccount, "envacct")
	useTokenFile(t, writeTok(t, "file-tok", 0o600))
	msgs := mcpSession(t, fakeSelf(t), call("qooq_cloud_list", `{}`), call("qooq_cloud_status", `{"name":"web"}`))
	for i := range msgs {
		if text, isErr := callText(t, msgs[i]); isErr {
			t.Fatalf("call %d: %s", i, text)
		}
	}
	wantAll(t, "mcp file", rec.snapshot(), "file-tok", "envacct")
	// And an --account style override is per call.
	tokenFile = ""
	rec.mu.Lock()
	rec.reqs = nil
	rec.mu.Unlock()
	mcpSession(t, fakeSelf(t), call("qooq_cloud_list", `{"account":"other"}`))
	wantAll(t, "mcp env + account arg", rec.snapshot(), "env-tok", "other")
}

// The account comes from GET /apis/v1/token when nothing names it.
func TestAccountAutoFillFromTheTokenEndpoint(t *testing.T) {
	t.Setenv("QOOQ_HOME", t.TempDir())
	t.Setenv(envAccount, "")
	t.Setenv(envControlToken, "fake-tok-0123456789")

	cases := []struct {
		name, body string
		code       int
		wantAcct   string // "" = errNoAccount
		wantErr    string // substring of another error
	}{
		{name: "200 with an account", code: 200, body: `{"account":" acme-co "}`, wantAcct: "acme-co"},
		{name: "200 without one", code: 200, body: `{}`},
		{name: "400 login-session token", code: 400, body: `{"error":{"code":"token_required","message":"x"}}`},
		{name: "404 old server", code: 404, body: `nope`},
		{name: "401 rejected", code: 401, body: `{"error":{"code":"unauthorized","message":"no"}}`, wantErr: "not accepted"},
		{name: "500 is not a missing account", code: 500, body: `{"error":{"code":"boom","message":"fake-tok-0123456789 exploded"}}`, wantErr: "***"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resetTokenGlobals(t)
			rec, srv := newRecSrv(t)
			rec.tokenCode, rec.tokenBody = c.code, c.body
			creds, err := resolveCloudCtx(context.Background(), srv.URL, "")
			switch {
			case c.wantAcct != "":
				if err != nil || creds.account != c.wantAcct {
					t.Fatalf("creds %v err %v", creds, err)
				}
				// The calls that follow use that account.
				_, _, _ = runCobra(projectCmd(), "ls", "--addr", srv.URL)
				var saw bool
				for _, r := range rec.snapshot() {
					if r.path == "/apis/v1/accounts/"+c.wantAcct+"/projects" {
						saw = true
					}
				}
				if !saw {
					t.Errorf("no request for account %s: %v", c.wantAcct, rec.snapshot())
				}
			case c.wantErr != "":
				if err == nil || errorsIsNoAccount(err) || !strings.Contains(err.Error(), c.wantErr) || strings.Contains(err.Error(), "fake-tok-0123456789") {
					t.Fatalf("err = %v", err)
				}
			default:
				if !errorsIsNoAccount(err) {
					t.Fatalf("err = %v, want errNoAccount", err)
				}
			}
		})
	}

	t.Run("transport error is masked and not a missing account", func(t *testing.T) {
		resetTokenGlobals(t)
		_, srv := newRecSrv(t)
		url := srv.URL
		srv.Close()
		_, err := resolveCloudCtx(context.Background(), url, "")
		if err == nil || errorsIsNoAccount(err) || strings.Contains(err.Error(), "fake-tok-0123456789") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("explicit account skips the call", func(t *testing.T) {
		resetTokenGlobals(t)
		rec, srv := newRecSrv(t)
		if c, err := resolveCloudCtx(context.Background(), srv.URL, "flagacct"); err != nil || c.account != "flagacct" {
			t.Fatalf("%v %v", c, err)
		}
		t.Setenv(envAccount, "envacct")
		if c, err := resolveCloudCtx(context.Background(), srv.URL, ""); err != nil || c.account != "envacct" {
			t.Fatalf("%v %v", c, err)
		}
		if rec.hits() != 0 {
			t.Errorf("GET /token called %d times although an account was named", rec.hits())
		}
	})

	t.Run("asked once per process", func(t *testing.T) {
		resetTokenGlobals(t)
		rec, srv := newRecSrv(t)
		for i := 0; i < 3; i++ {
			if c, err := resolveCloudCtx(context.Background(), srv.URL, ""); err != nil || c.account != "auto" {
				t.Fatalf("%v %v", c, err)
			}
		}
		if rec.hits() != 1 {
			t.Errorf("GET /token called %d times, want 1", rec.hits())
		}
	})

	t.Run("an empty answer is not cached", func(t *testing.T) {
		resetTokenGlobals(t)
		rec, srv := newRecSrv(t)
		rec.tokenBody = `{}`
		rec.tokenCode = 200
		_, _ = resolveCloudCtx(context.Background(), srv.URL, "")
		_, _ = resolveCloudCtx(context.Background(), srv.URL, "")
		if rec.hits() != 2 {
			t.Errorf("hits = %d, want 2 (nothing to remember)", rec.hits())
		}
	})
}

func errorsIsNoAccount(err error) bool { return err != nil && err.Error() == errNoAccount.Error() }

// Two MCP deploys in one session ask the server for the account once.
func TestMCPDeployResolvesTheAccountOnce(t *testing.T) {
	resetTokenGlobals(t)
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"index.html": "hi", "qooq.yaml": "version: 1\napp: site\n"})
	up := &fakeUploadControl{queued: true, gens: []string{
		uploadProj("success", 6, "2026-11-03T10:00:00Z", `,"endpoints":["https://site.example.test"],"phase":"Running"`),
	}}
	rec := &recSrv{next: up}
	srv := httptest.NewServer(rec)
	defer srv.Close()
	pollEvery = 5 * 1000 * 1000
	t.Setenv("QOOQ_HOME", t.TempDir())
	t.Setenv("QOOQ_CONTROL_ADDR", srv.URL)
	t.Setenv(envControlToken, "fake-tok-0123456789")
	t.Setenv(envAccount, "")
	msgs := mcpSession(t, fakeSelf(t),
		call("qooq_cloud_deploy", `{"path":"`+dir+`"}`),
		call("qooq_cloud_deploy", `{"path":"`+dir+`"}`),
	)
	for i, m := range msgs {
		if text, isErr := callText(t, m); isErr {
			t.Fatalf("deploy %d: %s", i, text)
		}
	}
	if rec.hits() != 1 {
		t.Errorf("GET /token called %d times for two deploys, want 1", rec.hits())
	}
}

// The token must not come back out of any failure: stdout, stderr or the
// error, for a file token and an env token, whatever the server echoes.
func TestTokenNeverAppearsInAnyFailure(t *testing.T) {
	const secret = "qct_never-print-me-0123456789"
	echo := func(code int, body string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
			_, _ = w.Write([]byte(strings.ReplaceAll(body, "SECRET", secret)))
		})
	}
	failures := []struct {
		name string
		h    http.Handler
	}{
		{"401", echo(401, `{"error":{"code":"unauthorized","message":"bad SECRET"}}`)},
		{"401 plain text", echo(401, `Bearer SECRET rejected`)},
		{"403 session", echo(403, `{"error":{"code":"forbidden","message":"SECRET may not"}}`)},
		{"403 scoped detail", echo(403, `{"error":{"code":"token_forbidden","message":"SECRET is outside","action":"project.list","target":"acme","missing":"action"}}`)},
		{"403 scoped fields", echo(403, `{"error":{"code":"token_forbidden","action":"SECRET","target":"SECRET","missing":"action"}}`)},
		{"404 named project", echo(404, `{"error":{"code":"not_found","message":"no SECRET here"}}`)},
		{"500", echo(500, `{"error":{"code":"boom","message":"SECRET exploded"}}`)},
		{"500 plain", echo(500, `SECRET`)},
		{"garbage 200", echo(200, `SECRET`)},
	}
	check := func(t *testing.T, label, out, errs string, err error) {
		t.Helper()
		all := out + "\n" + errs
		if err != nil {
			all += "\n" + err.Error()
		}
		if strings.Contains(all, secret) {
			t.Errorf("%s leaked the token:\n%s", label, all)
		}
	}
	for _, f := range failures {
		for _, via := range []string{"env", "file"} {
			t.Run(f.name+"/"+via, func(t *testing.T) {
				resetTokenGlobals(t)
				t.Setenv("QOOQ_HOME", t.TempDir())
				srv := httptest.NewServer(f.h)
				defer srv.Close()
				t.Setenv(envAccount, "acme")
				t.Setenv(envControlToken, "")
				base := []string{"--addr", srv.URL}
				if via == "env" {
					t.Setenv(envControlToken, secret)
				} else {
					base = append(base, "--token-file", writeTok(t, secret, 0o600))
				}
				for _, args := range [][]string{{"ls"}, {"get", "web"}, {"deploy", "web"}, {"logs", "web"}, {"rm", "web", "--yes"}} {
					o, e, err := runCobra(projectCmd(), append(append([]string{}, args...), base...)...)
					check(t, "project "+strings.Join(args, " "), o, e, err)
				}
				// auth status and the account lookup
				status := []string{"status", "--control-addr", srv.URL}
				if via == "file" {
					status = append(status, "--token-file", writeTok(t, secret, 0o600))
				}
				o, e, err := runCobra(authCmd(), status...)
				check(t, "auth status", o, e, err)
				t.Setenv(envAccount, "")
				_, err = resolveCloudCtx(context.Background(), srv.URL, "")
				check(t, "resolve", "", "", err)
				// MCP
				t.Setenv("QOOQ_CONTROL_ADDR", srv.URL)
				t.Setenv(envAccount, "acme")
				msgs := mcpSession(t, fakeSelf(t), call("qooq_cloud_list", `{}`), call("qooq_cloud_status", `{"name":"web"}`), call("qooq_cloud_logs", `{"name":"web"}`))
				raw, _ := json.Marshal(msgs)
				check(t, "mcp", string(raw), "", nil)
			})
		}
	}
	// A token file read error never prints the file's content.
	t.Run("bad token file", func(t *testing.T) {
		resetTokenGlobals(t)
		p := writeTok(t, secret, 0o644)
		_ = os.Chmod(p, 0o644)
		_, e, err := runCobra(projectCmd(), "ls", "--addr", "http://x.test", "--token-file", p)
		check(t, "mode 644", "", e, err)
	})
	// Registration files and argv carry a path, not the value.
	t.Run("registration", func(t *testing.T) {
		resetTokenGlobals(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		t.Setenv(envControlToken, secret)
		t.Setenv(envAccount, "acme")
		p := writeTok(t, secret, 0o600)
		if _, _, err := runCobra(mcpInstallCmd(), "--agent", "cursor", "--cloud-token-file", p); err != nil {
			t.Fatal(err)
		}
		data, _ := os.ReadFile(filepath.Join(home, ".cursor", "mcp.json"))
		if strings.Contains(string(data), secret) {
			t.Errorf("cursor registration:\n%s", data)
		}
	})
}

// 403 rendering with hostile server strings: no terminal control, bounded.
func TestScopedRefusalCleansHostileServerStrings(t *testing.T) {
	hostile := "\x1b[31mred\x1b]0;title\x07‮evil⁦x⁩\u0085\u009b" + strings.Repeat("A", 5000)
	dirty := func(s string) bool {
		return strings.ContainsAny(s, "\x1b\x07‮⁦⁩\u0085\u009b\u007f")
	}
	cases := map[string]string{
		"detail":  `{"error":{"code":"token_forbidden","message":` + jsonStr(hostile) + `}}`,
		"action":  `{"error":{"code":"token_forbidden","action":` + jsonStr(hostile) + `,"target":"prod/api","missing":"action"}}`,
		"target":  `{"error":{"code":"token_forbidden","action":"project.deploy","target":` + jsonStr(hostile) + `,"missing":"scope"}}`,
		"creator": `{"error":{"code":"token_forbidden","action":` + jsonStr(hostile) + `,"target":` + jsonStr(hostile) + `,"missing":"creator"}}`,
		"session": `{"error":{"code":"forbidden","message":` + jsonStr(hostile) + `}}`,
	}
	var o projectOpts
	for name, body := range cases {
		got := o.explain(forbidden(body)).Error()
		if dirty(got) {
			t.Errorf("%s: control characters survive: %q", name, got)
		}
		if n := utf8.RuneCountInString(got); n > 2100 {
			t.Errorf("%s: %d runes, unbounded", name, n)
		}
		if name != "session" && utf8.RuneCountInString(got) > 600 {
			t.Errorf("%s: scoped refusal is %d runes, want <= 600", name, utf8.RuneCountInString(got))
		}
		if !strings.Contains(got, "AAAA") {
			t.Errorf("%s: lost the readable part: %q", name, got)
		}
	}
}

func jsonStr(s string) string { b, _ := json.Marshal(s); return string(b) }

// auth status: a rejected token is reported as such, for env, file and stored.
func TestAuthStatusRejectedToken(t *testing.T) {
	status := func(t *testing.T, h http.HandlerFunc, args ...string) string {
		t.Helper()
		resetTokenGlobals(t)
		t.Setenv("QOOQ_HOME", t.TempDir())
		t.Setenv(envAccount, "acme")
		srv := httptest.NewServer(h)
		defer srv.Close()
		out, _, err := runCobra(authCmd(), append([]string{"status", "--control-addr", srv.URL}, args...)...)
		if err != nil {
			t.Fatalf("status: %v", err)
		}
		return out
	}
	reject := func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(401) }
	t.Setenv(envControlToken, "fake-tok")
	if out := status(t, reject); !strings.Contains(out, "not accepted") || !strings.Contains(out, envControlToken) || strings.Contains(out, "fake-tok") {
		t.Errorf("env 401:\n%s", out)
	}
	t.Setenv(envControlToken, "")
	tf := writeTok(t, "fake-tok", 0o600)
	if out := status(t, reject, "--token-file", tf); !strings.Contains(out, "not accepted") || !strings.Contains(out, "--token-file") {
		t.Errorf("file 401:\n%s", out)
	}
	// 403 token_forbidden on the account, then 401 on /token: rejected, not "cannot read".
	scoped := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/apis/v1/token" {
			w.WriteHeader(401)
			return
		}
		w.WriteHeader(403)
		_, _ = w.Write([]byte(`{"error":{"code":"token_forbidden","message":"x"}}`))
	}
	if out := status(t, scoped, "--token-file", tf); !strings.Contains(out, "not accepted") || strings.Contains(out, "cannot read") {
		t.Errorf("403 then 401:\n%s", out)
	}
	// A server error on /token (not 401) is an error, not a status line.
	broken := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/apis/v1/token" {
			w.WriteHeader(500)
			return
		}
		w.WriteHeader(403)
		_, _ = w.Write([]byte(`{"error":{"code":"token_forbidden","message":"x"}}`))
	}
	resetTokenGlobals(t)
	srv := httptest.NewServer(http.HandlerFunc(broken))
	defer srv.Close()
	t.Setenv("QOOQ_HOME", t.TempDir())
	t.Setenv(envAccount, "acme")
	if _, _, err := runCobra(authCmd(), "status", "--control-addr", srv.URL, "--token-file", tf); err == nil {
		t.Error("a 500 from /token was swallowed")
	}
	// Stored login, rejected.
	resetTokenGlobals(t)
	home := t.TempDir()
	t.Setenv("QOOQ_HOME", home)
	rej := httptest.NewServer(http.HandlerFunc(reject))
	defer rej.Close()
	if err := saveLogin(rej.URL, storedLogin{Token: "stored-tok", Account: "acme"}); err != nil {
		t.Fatal(err)
	}
	r, w, _ := os.Pipe()
	old := os.Stdout
	os.Stdout = w
	err := authStatus(context.Background(), rej.URL)
	w.Close()
	os.Stdout = old
	var b bytes.Buffer
	_, _ = b.ReadFrom(r)
	if err != nil || !strings.Contains(b.String(), "no longer accepted") || strings.Contains(b.String(), "stored-tok") {
		t.Errorf("stored 401: %v\n%s", err, b.String())
	}
}

// logout acts on the stored address even when an explicit token is in the environment.
func TestLogoutUsesTheStoredAddressWithAnExplicitToken(t *testing.T) {
	resetTokenGlobals(t)
	t.Setenv("QOOQ_HOME", t.TempDir())
	t.Setenv("QOOQ_CONTROL_ADDR", "")
	t.Setenv(envControlToken, "fake-tok")
	const dev = "http://dev.example.test:9"
	if err := saveLogin(dev, storedLogin{Token: "stored-tok", Account: "acme"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCobra(authCmd(), "logout"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := loadLogin(dev); ok {
		t.Error("logout left the stored login behind (it went to the qooq Cloud address instead)")
	}
}

// login --with-token stores under the stored/dev address, not qooq Cloud, and
// is not affected by an explicit token.
func TestLoginWithTokenUsesTheStoredAddressWithAnExplicitToken(t *testing.T) {
	resetTokenGlobals(t)
	t.Setenv("QOOQ_HOME", t.TempDir())
	t.Setenv("QOOQ_CONTROL_ADDR", "")
	t.Setenv(envControlToken, "env-tok")
	_, srv := newRecSrv(t)
	if err := saveLogin(srv.URL, storedLogin{Token: "old", Account: "acme"}); err != nil {
		t.Fatal(err)
	}
	r, w, _ := os.Pipe()
	_, _ = w.WriteString("new-stored-tok\n")
	w.Close()
	old := os.Stdin
	os.Stdin = r
	defer func() { os.Stdin = old }()
	if _, _, err := runCobra(authCmd(), "login", "--with-token", "--account", "acme"); err != nil {
		t.Fatal(err)
	}
	l, ok, _ := loadLogin(srv.URL)
	if !ok || l.Token != "new-stored-tok" {
		t.Errorf("login at the stored address: %+v ok=%v", l, ok)
	}
	if _, ok, _ := loadLogin(cloudAddr); ok {
		t.Error("login was written under the qooq Cloud address")
	}
}

// `qooq mcp --token-file`: stdin is the protocol, and a bad file stops it before serving.
func TestMCPServerRejectsAStdinOrBadTokenFile(t *testing.T) {
	resetTokenGlobals(t)
	_, _, err := runCobra(mcpCmd(), "--token-file", "-")
	if err == nil || !strings.Contains(err.Error(), "stdin") {
		t.Errorf("--token-file -: %v", err)
	}
	_, _, err = runCobra(mcpCmd(), "--token-file", filepath.Join(t.TempDir(), "missing"))
	if err == nil {
		t.Error("missing token file accepted")
	}
	_, _, err = runCobra(mcpInstallCmd(), "--agent", "cursor", "--cloud-token-file", "-")
	if err == nil || !strings.Contains(err.Error(), "not stdin") {
		t.Errorf("--cloud-token-file -: %v", err)
	}
}

// fakeClaude puts a `claude` on PATH that records its arguments to a file and exits rc.
func fakeClaude(t *testing.T, rc int) (argsFile string) {
	t.Helper()
	dir := t.TempDir()
	argsFile = filepath.Join(dir, "args")
	script := "#!/bin/sh\nfor a in \"$@\"; do echo \"$a\"; done > '" + argsFile + "'\nexit " + string(rune('0'+rc)) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return argsFile
}

func TestMCPInstallClaudeRegistersThePathNotTheToken(t *testing.T) {
	if os.PathSeparator == '\\' {
		t.Skip("sh stub")
	}
	resetTokenGlobals(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	argsFile := fakeClaude(t, 0)
	tf := writeTok(t, "never-in-argv-0123456789", 0o600)
	_, errs, err := runCobra(mcpInstallCmd(), "--agent", "claude", "--cloud-token-file", tf)
	if err != nil {
		t.Fatalf("%v\n%s", err, errs)
	}
	got, _ := os.ReadFile(argsFile)
	lines := strings.Split(strings.TrimSpace(string(got)), "\n")
	joined := strings.Join(lines, " ")
	if !strings.Contains(joined, "mcp add --scope user qooq --") || !strings.HasSuffix(joined, "mcp --token-file "+tf) && !strings.Contains(joined, "--token-file") {
		t.Errorf("claude argv: %v", lines)
	}
	if strings.Contains(joined+errs, "never-in-argv") {
		t.Errorf("token value reached argv or output: %v %s", lines, errs)
	}
	// Without the flag, no --token-file at all.
	_, _, err = runCobra(mcpInstallCmd(), "--agent", "claude")
	if err != nil {
		t.Fatal(err)
	}
	got, _ = os.ReadFile(argsFile)
	if strings.Contains(string(got), "--token-file") {
		t.Errorf("plain install registered a token file: %s", got)
	}
}

func TestMCPInstallClaudeAlreadyRegisteredOrMissing(t *testing.T) {
	if os.PathSeparator == '\\' {
		t.Skip("sh stub")
	}
	resetTokenGlobals(t)
	t.Setenv("HOME", t.TempDir())
	tf := writeTok(t, "never-in-argv-0123456789", 0o600)
	// claude exits non-zero (already added): the manual command names the token file, not the token.
	fakeClaude(t, 1)
	_, errs, err := runCobra(mcpInstallCmd(), "--agent", "claude", "--cloud-token-file", tf)
	if err == nil || !strings.Contains(err.Error(), "already added") || !strings.Contains(err.Error(), "--token-file") || strings.Contains(err.Error()+errs, "never-in-argv") {
		t.Errorf("already registered: err=%v out=%s", err, errs)
	}
	// claude not installed: print the command to run elsewhere.
	t.Setenv("PATH", t.TempDir())
	_, errs, err = runCobra(mcpInstallCmd(), "--agent", "claude", "--cloud-token-file", tf)
	if err != nil || !strings.Contains(errs, "not on PATH") || !strings.Contains(errs, "--token-file") || strings.Contains(errs, "never-in-argv") {
		t.Errorf("no claude: err=%v out=%s", err, errs)
	}
}

// Cursor: an existing qooq registration is replaced (the new file applies),
// everything else in mcp.json survives.
func TestMCPInstallCursorExistingRegistration(t *testing.T) {
	resetTokenGlobals(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	path := filepath.Join(home, ".cursor", "mcp.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	old := `{"theme":"dark","mcpServers":{"other":{"command":"x"},"qooq":{"command":"/old/qooq","args":["mcp"]}}}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	tf := writeTok(t, "never-in-config-0123456789", 0o600)
	if _, _, err := runCobra(mcpInstallCmd(), "--agent", "cursor", "--cloud-token-file", tf); err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	data, _ := os.ReadFile(path)
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	servers := cfg["mcpServers"].(map[string]any)
	if cfg["theme"] != "dark" || servers["other"] == nil {
		t.Errorf("other settings lost: %s", data)
	}
	args := servers["qooq"].(map[string]any)["args"].([]any)
	if len(args) != 3 || args[1] != "--token-file" || strings.Contains(string(data), "never-in-config") {
		t.Errorf("qooq entry: %s", data)
	}
	// Codex fresh install gets the same shape.
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	if _, _, err := runCobra(mcpInstallCmd(), "--agent", "codex", "--cloud-token-file", tf); err != nil {
		t.Fatal(err)
	}
	toml, _ := os.ReadFile(filepath.Join(codexHome, "config.toml"))
	if !strings.Contains(string(toml), `"--token-file"`) || strings.Contains(string(toml), "never-in-config") {
		t.Errorf("codex config:\n%s", toml)
	}
}
