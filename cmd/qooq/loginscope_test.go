package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/qooqapp/qooq/pkg/controlclient"
)

func parse(t *testing.T, args map[string]string, scopes ...string) (loginRequest, error) {
	t.Helper()
	p, pok := args["preset"]
	a, aok := args["actions"]
	e, eok := args["expires"]
	return parseLoginRequest(p, pok, a, aok, scopes, e, eok)
}

func TestLoginFlagsAreCheckedBeforeTheBrowserOpens(t *testing.T) {
	bad := []struct {
		name   string
		args   map[string]string
		scopes []string
	}{
		{"preset and actions", map[string]string{"preset": "admin", "actions": "project.read"}, nil},
		{"unknown preset", map[string]string{"preset": "custom"}, nil},
		{"empty preset", map[string]string{"preset": ""}, nil},
		{"empty actions", map[string]string{"actions": ""}, nil},
		{"empty action item", map[string]string{"actions": "project.read,,project.deploy"}, nil},
		{"trailing comma", map[string]string{"actions": "project.read,"}, nil},
		{"not an action", map[string]string{"actions": "deploy"}, nil},
		{"zero days", map[string]string{"expires": "0d"}, nil},
		{"negative days", map[string]string{"expires": "-1d"}, nil},
		{"signed days", map[string]string{"expires": "+30d"}, nil},
		{"zero-padded days", map[string]string{"expires": "030d"}, nil},
		{"too many days", map[string]string{"expires": "366d"}, nil},
		{"no unit", map[string]string{"expires": "30"}, nil},
		{"hours", map[string]string{"expires": "24h"}, nil},
		{"empty expiry", map[string]string{"expires": ""}, nil},
		{"empty scope", nil, []string{""}},
		{"empty scope item", nil, []string{"account,"}},
		{"bare namespace", nil, []string{"prod"}},
		{"project without name", nil, []string{"project:prod"}},
		{"project empty name", nil, []string{"project:prod/"}},
		{"upper case", nil, []string{"namespace:Prod"}},
	}
	for _, c := range bad {
		if _, err := parse(t, c.args, c.scopes...); err == nil {
			t.Errorf("%s: accepted", c.name)
		}
	}

	for _, edge := range []struct {
		in   string
		days int
	}{{"1d", 1}, {"365d", 365}} {
		if r, err := parse(t, map[string]string{"expires": edge.in}); err != nil || r.days != edge.days {
			t.Errorf("%s: %+v %v", edge.in, r, err)
		}
	}

	r, err := parse(t, nil)
	if err != nil || r.asked || r.days != 90 {
		t.Fatalf("no flags: %+v %v", r, err)
	}
	q := url.Values{}
	r.query(q)
	if len(q) != 0 {
		t.Errorf("no flags sends nothing, so the server's defaults apply: %v", q)
	}

	r, err = parse(t, map[string]string{"preset": "viewer", "expires": "never"}, "project:prod/*,project:*/api", "namespace:staging", "project:prod/*")
	if err != nil {
		t.Fatal(err)
	}
	q = url.Values{}
	r.query(q)
	if q.Get("preset") != "viewer" || q.Get("expires_in_days") != "never" ||
		strings.Join(q["scope"], " ") != "project:prod/* project:*/api namespace:staging" {
		t.Errorf("query: %v", q)
	}

	r, _ = parse(t, map[string]string{"actions": "project.read, project.deploy,project.read", "expires": "30d"})
	q = url.Values{}
	r.query(q)
	if q.Get("actions") != "project.read,project.deploy" || q.Get("expires_in_days") != "30" || q.Has("preset") {
		t.Errorf("actions query: %v", q)
	}
}

func TestIssuedTokenIsCheckedAgainstTheRequest(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	in := func(days int) *time.Time { v := now.Add(time.Duration(days) * 24 * time.Hour); return &v }
	deployer := func() *controlclient.CLITokenResponse {
		return &controlclient.CLITokenResponse{Preset: "deployer", Actions: []string{"project.deploy"},
			Scopes: []string{"account"}, ExpiresAt: in(90)}
	}
	noFlags, _ := parse(t, nil)
	if m := noFlags.mismatch(deployer(), now); m != "" {
		t.Errorf("the default is what was asked for: %s", m)
	}
	old := &controlclient.CLITokenResponse{Token: "x"}
	if m := noFlags.mismatch(old, now); !strings.Contains(m, "admin") {
		t.Errorf("old server: %q", m)
	}
	admin, _ := parse(t, map[string]string{"preset": "admin"})
	if m := admin.mismatch(deployer(), now); m == "" {
		t.Error("asked admin, got deployer: not noticed")
	}
	scoped, _ := parse(t, nil, "project:prod/*")
	if m := scoped.mismatch(deployer(), now); !strings.Contains(m, "scoped to account") {
		t.Errorf("scope: %q", m)
	}
	ok := deployer()
	ok.Scopes = []string{"project:prod/*"}
	if m := scoped.mismatch(ok, now); m != "" {
		t.Errorf("scope honoured: %s", m)
	}
	never, _ := parse(t, map[string]string{"expires": "never"})
	if m := never.mismatch(deployer(), now); m == "" {
		t.Error("asked never, got 90 days: not noticed")
	}
	immortal := deployer()
	immortal.ExpiresAt = nil
	if m := noFlags.mismatch(immortal, now); m == "" {
		t.Error("asked 90 days, got never: not noticed")
	}
	late := deployer()
	late.ExpiresAt = in(92)
	if m := noFlags.mismatch(late, now); m == "" {
		t.Error("two days off: not noticed")
	}
	acts, _ := parse(t, map[string]string{"actions": "project.read,project.deploy"})
	got := &controlclient.CLITokenResponse{Preset: "custom", Actions: []string{"project.deploy", "project.read"},
		Scopes: []string{"account"}, ExpiresAt: in(90)}
	if m := acts.mismatch(got, now); m != "" {
		t.Errorf("same actions in another order: %s", m)
	}
	got.Actions = append(got.Actions, "project.delete")
	if m := acts.mismatch(got, now); m == "" {
		t.Error("an extra action: not noticed")
	}
}

func TestLoginSummarySaysWhatTheTokenCannotDo(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	exp := now.Add(90 * 24 * time.Hour)
	out := &controlclient.CLITokenResponse{User: "A", Account: "acme", Name: "CLI on box", Preset: "deployer",
		Actions: presetActions["deployer"], EffectiveActions: presetActions["deployer"],
		Scopes: []string{"account"}, ExpiresAt: &exp}
	var b bytes.Buffer
	printLoginSummary(&b, out, now)
	s := b.String()
	for _, want := range []string{
		"token    CLI on box (deployer)",
		"scope    account",
		"can      deploy, roll back, stop/start, pause/resume, create services",
		"cannot   see GitHub App installations, remove services, delete service data, manage members or tokens",
		"expires  2027-03-23 (in 90 days)",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in:\n%s", want, s)
		}
	}
	// Half a group is listed action by action; an action this CLI has no
	// words for is still shown.
	out.EffectiveActions = []string{"project.stop", "project.future"}
	b.Reset()
	printLoginSummary(&b, out, now)
	if s := b.String(); !strings.Contains(s, "can      project.stop, project.future\n") || !strings.Contains(s, "project.start") {
		t.Errorf("partial:\n%s", s)
	}
}

func TestStoredLoginRefusalSuggestsSigningInAgain(t *testing.T) {
	o := projectOpts{creds: cloudCreds{addr: "http://x", account: "acme"}}
	cases := []struct{ body, want string }{
		{`{"error":{"code":"token_forbidden","action":"project.delete","target":"prod/api","missing":"action"}}`,
			"or sign in again with more: qooq auth login --preset admin"},
		{`{"error":{"code":"token_forbidden","action":"project.deploy","target":"prod/api","missing":"action"}}`,
			"--preset deployer"},
		{`{"error":{"code":"token_forbidden","action":"project.logs.read","target":"prod/api","missing":"action"}}`,
			"--preset viewer"},
		{`{"error":{"code":"token_forbidden","action":"project.deploy","target":"prod/api","missing":"scope"}}`,
			"--scope 'project:prod/api'"},
		{`{"error":{"code":"token_forbidden","action":"namespace.create","target":"staging","missing":"scope"}}`,
			"--scope namespace:staging"},
		{`{"error":{"code":"token_forbidden","action":"usage.read","target":"acme","missing":"scope"}}`,
			"--scope account"},
		{`{"error":{"code":"token_forbidden","action":"project.deploy","target":"prod/api","missing":"creator"}}`,
			"or sign in again: qooq auth login"},
		{`{"error":{"code":"user_required","message":"x"}}`, "only a signed-in person can do this"},
	}
	for _, c := range cases {
		if got := o.explain(forbidden(c.body)).Error(); !strings.Contains(got, c.want) {
			t.Errorf("got %q, want it to contain %q", got, c.want)
		}
	}
}

// fakeSignIn plays qooq Cloud's side of the browser sign-in: the start page
// sends the browser back to the CLI's loopback with a code, the exchange
// checks the verifier, and the done page and self-revocation are recorded.
type fakeSignIn struct {
	t          *testing.T
	exchange   string // response body; "" = 403 permissions_exceed_role
	refuse     string // error= the start page redirects with
	revokeOK   bool
	exchanging chan struct{} // closed when the exchange starts; then it waits for release
	release    chan struct{}

	mu        sync.Mutex
	query     url.Values
	revoked   bool
	doneToken string
}

func (f *fakeSignIn) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/auth/cli/token" && f.exchanging != nil {
		close(f.exchanging)
		<-f.release
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == "/auth/cli/start":
		f.query = r.URL.Query()
		back := "http://127.0.0.1:" + f.query.Get("port") + "/callback?"
		if f.refuse != "" {
			back += "error=" + f.refuse
		} else {
			back += "code=one-time"
		}
		http.Redirect(w, r, back, http.StatusFound)
	case r.URL.Path == "/auth/cli/token":
		var body struct{ Code, Verifier string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		sum := sha256.Sum256([]byte(body.Verifier))
		if body.Code != "one-time" || base64.RawURLEncoding.EncodeToString(sum[:]) != f.query.Get("challenge") {
			w.WriteHeader(400)
			return
		}
		if f.exchange == "" {
			w.WriteHeader(403)
			_, _ = w.Write([]byte(`{"error":{"code":"permissions_exceed_role","message":"no"}}`))
			return
		}
		_, _ = w.Write([]byte(f.exchange))
	case r.URL.Path == "/apis/v1/token" && r.Method == http.MethodDelete:
		if r.Header.Get("Authorization") != "Bearer fake-issued-tok" || !f.revokeOK {
			w.WriteHeader(404)
			return
		}
		f.revoked = true
		_, _ = w.Write([]byte(`{"ok":true}`))
	case r.URL.Path == "/auth/cli/done":
		f.doneToken = r.URL.Query().Get("token")
		_, _ = w.Write([]byte("signed in"))
	default:
		w.WriteHeader(404)
	}
}

func runBrowserLogin(t *testing.T, f *fakeSignIn, req loginRequest, tty bool, answer string) error {
	t.Helper()
	return runBrowserLoginCtx(context.Background(), t, f, req, tty, answer)
}

func runBrowserLoginCtx(ctx context.Context, t *testing.T, f *fakeSignIn, req loginRequest, tty bool, answer string) error {
	t.Helper()
	t.Setenv("QOOQ_HOME", t.TempDir())
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	browserDone := make(chan struct{})
	oldOpen, oldIn, oldTTY := openBrowserFn, loginStdin, stdinIsTerminal
	t.Cleanup(func() { openBrowserFn, loginStdin, stdinIsTerminal = oldOpen, oldIn, oldTTY })
	openBrowserFn = func(u string) error {
		go func() {
			defer close(browserDone)
			if resp, err := http.Get(u); err == nil {
				resp.Body.Close()
			}
		}()
		return nil
	}
	loginStdin = strings.NewReader(answer)
	stdinIsTerminal = func() bool { return tty }
	err := loginViaBrowser(ctx, srv.URL, "", req)
	<-browserDone
	return err
}

func storedToken(t *testing.T) string {
	t.Helper()
	store, err := loadStore()
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range store.Logins {
		return l.Token
	}
	return ""
}

const newServerDeployer = `{"token":"fake-issued-tok","account":"acme","user":"A","token_id":"tok-1","name":"CLI","preset":"deployer",` +
	`"actions":["project.deploy"],"scopes":["account"],"expires_at":"%s","effective_actions":["project.deploy"]}`

func TestBrowserLoginDefaultEndsOnTheDonePage(t *testing.T) {
	exp := time.Now().Add(90 * 24 * time.Hour).UTC().Format(time.RFC3339)
	f := &fakeSignIn{t: t, exchange: strings.Replace(newServerDeployer, "%s", exp, 1)}
	req, _ := parse(t, nil)
	if err := runBrowserLogin(t, f, req, false, ""); err != nil {
		t.Fatal(err)
	}
	if storedToken(t) != "fake-issued-tok" {
		t.Error("token not stored")
	}
	if f.doneToken != "tok-1" {
		t.Errorf("browser should end on /auth/cli/done?token=tok-1, got %q", f.doneToken)
	}
	if f.query.Has("preset") || f.query.Has("expires_in_days") {
		t.Errorf("no flags sends no permission parameters: %v", f.query)
	}
}

func TestBrowserLoginRevokesWhatAnOldServerIssued(t *testing.T) {
	f := &fakeSignIn{t: t, exchange: `{"token":"fake-issued-tok","account":"acme","user":"A"}`, revokeOK: true}
	req, _ := parse(t, map[string]string{"preset": "deployer"}, "project:prod/*")
	err := runBrowserLogin(t, f, req, false, "")
	if err == nil || !strings.Contains(err.Error(), "did not honour") || !strings.Contains(err.Error(), "was revoked") {
		t.Fatalf("err = %v", err)
	}
	if !f.revoked || storedToken(t) != "" || f.doneToken != "" {
		t.Errorf("revoked=%v stored=%q done=%q", f.revoked, storedToken(t), f.doneToken)
	}
	if f.query.Get("preset") != "deployer" || f.query.Get("scope") != "project:prod/*" {
		t.Errorf("start URL: %v", f.query)
	}

	// A server that cannot revoke either: say to do it by hand.
	f = &fakeSignIn{t: t, exchange: `{"token":"fake-issued-tok","account":"acme","user":"A"}`}
	err = runBrowserLogin(t, f, req, false, "")
	if err == nil || !strings.Contains(err.Error(), "could not be revoked automatically") {
		t.Fatalf("err = %v", err)
	}
}

func TestBrowserLoginWithNoFlagsOnAnOldServer(t *testing.T) {
	old := `{"token":"fake-issued-tok","account":"acme","user":"A"}`
	req, _ := parse(t, nil)
	// No terminal to ask: kept, after the warning.
	f := &fakeSignIn{t: t, exchange: old, revokeOK: true}
	if err := runBrowserLogin(t, f, req, false, ""); err != nil {
		t.Fatal(err)
	}
	if storedToken(t) != "fake-issued-tok" || f.revoked {
		t.Error("non-interactive: should be kept")
	}
	// A terminal, and the answer is no (or nothing): revoked, not stored.
	f = &fakeSignIn{t: t, exchange: old, revokeOK: true}
	if err := runBrowserLogin(t, f, req, true, "\n"); err == nil || !f.revoked || storedToken(t) != "" {
		t.Errorf("declined: err=%v revoked=%v", err, f.revoked)
	}
	f = &fakeSignIn{t: t, exchange: old, revokeOK: true}
	if err := runBrowserLogin(t, f, req, true, "y\n"); err != nil || f.revoked || storedToken(t) == "" {
		t.Errorf("kept: err=%v revoked=%v", err, f.revoked)
	}
}

func TestBrowserLoginRefusals(t *testing.T) {
	req, _ := parse(t, map[string]string{"preset": "admin"})
	f := &fakeSignIn{t: t, refuse: "invalid_permissions"}
	if err := runBrowserLogin(t, f, req, false, ""); err == nil || !strings.Contains(err.Error(), "rejected the requested permissions") {
		t.Errorf("invalid_permissions: %v", err)
	}
	f = &fakeSignIn{t: t, refuse: "permissions_exceed_role"}
	if err := runBrowserLogin(t, f, req, false, ""); err == nil || !strings.Contains(err.Error(), "more than your own role") {
		t.Errorf("callback permissions_exceed_role: %v", err)
	}
	f = &fakeSignIn{t: t} // the exchange answers 403 permissions_exceed_role
	if err := runBrowserLogin(t, f, req, false, ""); err == nil || !strings.Contains(err.Error(), "more than your own role") || storedToken(t) != "" {
		t.Errorf("exchange permissions_exceed_role: %v", err)
	}
}

// Cancelled while the exchange is under way: the token it issues is revoked
// before the command returns, not left live with nobody holding it.
func TestBrowserLoginRevokesATokenIssuedAfterCancelling(t *testing.T) {
	exp := time.Now().Add(90 * 24 * time.Hour).UTC().Format(time.RFC3339)
	f := &fakeSignIn{t: t, exchange: strings.Replace(newServerDeployer, "%s", exp, 1), revokeOK: true,
		exchanging: make(chan struct{}), release: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-f.exchanging
		cancel()
		time.Sleep(50 * time.Millisecond)
		close(f.release)
	}()
	req, _ := parse(t, nil)
	err := runBrowserLoginCtx(ctx, t, f, req, false, "")
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("err = %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.revoked || storedToken(t) != "" {
		t.Errorf("revoked=%v stored=%q", f.revoked, storedToken(t))
	}
}

func TestEveryAdminActionGetsTheWarningWhateverThePreset(t *testing.T) {
	var all []string
	for _, g := range actionGroups {
		all = append(all, g.actions...)
	}
	if !holdsEveryAdminAction(all) || holdsEveryAdminAction(presetActions["deployer"]) {
		t.Error("holdsEveryAdminAction")
	}
}
