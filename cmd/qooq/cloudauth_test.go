package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qooqapp/qooq/pkg/controlclient"
)

const envTok = "tok" // what fakeControl accepts

// QOOQ_CONTROL_TOKEN wins over a stored login for the same server, and nothing
// is written to disk.
func TestEnvTokenTakesPrecedenceOverStoredLogin(t *testing.T) {
	srv := httptest.NewServer(&fakeControl{lists: []string{list(proj("success", 1, "", ""))}})
	defer srv.Close()
	home := t.TempDir()
	t.Setenv("QOOQ_HOME", home)
	if err := saveLogin(srv.URL, storedLogin{Token: "revoked", Account: "acme"}); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(home, "auth.json"))

	// The stored token alone is refused…
	if _, _, err := runProject(t, srv, "ls"); err == nil {
		t.Fatal("the revoked stored token was accepted; the fake is not checking")
	}
	// …the environment's is used instead.
	t.Setenv(envControlToken, envTok)
	t.Setenv(envAccount, "acme")
	out, _, err := runProject(t, srv, "ls")
	if err != nil || !strings.Contains(out, "web") {
		t.Fatalf("ls with %s: %q %v", envControlToken, out, err)
	}
	after, _ := os.ReadFile(filepath.Join(home, "auth.json"))
	if !bytes.Equal(before, after) || bytes.Contains(after, []byte(`"`+envTok+`"`)) {
		t.Fatalf("auth.json changed:\n%s", after)
	}
}

// With the token in the environment the address defaults to qooq Cloud, not
// to the development server or the last sign-in; the flag and
// QOOQ_CONTROL_ADDR still win.
func TestEnvTokenDefaultsToQooqCloud(t *testing.T) {
	t.Setenv("QOOQ_HOME", t.TempDir())
	_ = saveLogin("http://127.0.0.1:9", storedLogin{Token: "x", Account: "a"})
	t.Setenv(envControlToken, "secret-value")
	if got := controlAddr(""); got != cloudAddr {
		t.Errorf("controlAddr = %q, want %q", got, cloudAddr)
	}
	t.Setenv("QOOQ_CONTROL_ADDR", "http://example.test")
	if got := controlAddr(""); got != "http://example.test" {
		t.Errorf("QOOQ_CONTROL_ADDR ignored: %q", got)
	}
	if got := controlAddr("http://flag.test"); got != "http://flag.test" {
		t.Errorf("flag ignored: %q", got)
	}
}

func TestEnvTokenWithoutAccountNamesQOOQ_ACCOUNT(t *testing.T) {
	srv := httptest.NewServer(&fakeControl{lists: []string{list("")}})
	defer srv.Close()
	t.Setenv("QOOQ_HOME", t.TempDir())
	t.Setenv(envControlToken, envTok)
	_, _, err := runProject(t, srv, "ls")
	if err == nil || !strings.Contains(err.Error(), "QOOQ_ACCOUNT") {
		t.Fatalf("err = %v, want one naming QOOQ_ACCOUNT", err)
	}
	// --account is enough.
	if _, _, err := runProject(t, srv, "ls", "--account", "acme"); err != nil {
		t.Fatalf("--account: %v", err)
	}
}

func TestEnvTokenIsMaskedAndNeverPrinted(t *testing.T) {
	const secret = "qct_very-secret-123"
	t.Setenv("QOOQ_HOME", t.TempDir())
	t.Setenv(envControlToken, secret)
	t.Setenv(envAccount, "acme")

	if got := maskToken(errors.New("dial https://x?t=" + secret + ": refused")).Error(); strings.Contains(got, secret) || !strings.Contains(got, "***") {
		t.Errorf("maskToken = %q", got)
	}

	// A rejected token: the explanation names the variable, not its value.
	srv := httptest.NewServer(&fakeControl{lists: []string{list("")}})
	defer srv.Close()
	_, _, err := runProject(t, srv, "ls")
	if err == nil || strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), envControlToken) {
		t.Fatalf("401 with the env token: %v", err)
	}

	// auth status says the variable is in use, never its value.
	acct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+secret || r.URL.Path != "/apis/v1/accounts/acme" {
			w.WriteHeader(401)
			return
		}
		w.Write([]byte(`{"slug":"acme","kind":"org","display_name":"Acme"}`))
	}))
	defer acct.Close()
	var out bytes.Buffer
	if err := envAuthStatus(context.Background(), &out, acct.URL, ""); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "using    "+envControlToken) || !strings.Contains(out.String(), "acme (Acme, org)") || strings.Contains(out.String(), secret) {
		t.Errorf("auth status:\n%s", out.String())
	}
}

func forbidden(body string) *controlclient.APIError {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		w.Write([]byte(body))
	}))
	defer srv.Close()
	err := controlclient.New(srv.URL).DeployProject(context.Background(), "acme", "prod", "api")
	var api *controlclient.APIError
	errors.As(err, &api)
	return api
}

func TestScopedTokenRefusalInPlainWords(t *testing.T) {
	// A console token (QOOQ_CONTROL_TOKEN): an admin reissues it, so no
	// sign-in hint. TestStoredLoginRefusalSuggestsSigningInAgain covers a login.
	o := projectOpts{creds: cloudCreds{addr: "http://x", fromEnv: true}}
	cases := []struct{ name, body, want string }{
		{"action", `{"error":{"code":"token_forbidden","action":"project.deploy","target":"prod/api","missing":"action"}}`,
			"this token isn't allowed to project.deploy on prod/api: ask an account admin for a token that includes project.deploy (token_forbidden)"},
		{"scope", `{"error":{"code":"token_forbidden","message":"","action":"project.deploy","target":"prod/api","missing":"scope"}}`,
			"prod/api is outside this token's scope: ask an account admin for a token whose scope includes prod/api (token_forbidden)"},
		{"creator", `{"error":{"code":"token_forbidden","action":"project.deploy","target":"prod/api","missing":"creator"}}`,
			"this token was created by someone who can no longer project.deploy on prod/api: ask for a new token (token_forbidden)"},
		{"signed-in session", `{"error":{"code":"forbidden","message":"forbidden"}}`, "forbidden (forbidden)"},
		{"server message wins", `{"error":{"code":"token_forbidden","message":"this token may only deploy to staging","action":"project.deploy","target":"prod/api","missing":"scope"}}`,
			"this token may only deploy to staging (token_forbidden)"},
		// Fallbacks: the old behaviour, the server's sentence plus the code.
		{"unknown missing", `{"error":{"code":"token_forbidden","action":"project.deploy","target":"prod/api","missing":"role:deployer"}}`,
			`{"error":{"code":"token_forbidden","action":"project.deploy","target":"prod/api","missing":"role:deployer"}}`},
		{"fields absent", `{"error":{"code":"forbidden","message":"not your project"}}`, "not your project (forbidden)"},
		{"not JSON", `Forbidden`, "Forbidden"},
	}
	for _, c := range cases {
		got := o.explain(forbidden(c.body)).Error()
		if got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
}

// A project outside a token's scope may come back as 404: say so for a named
// project, not for a list.
func TestNotFoundForANamedProjectMentionsScope(t *testing.T) {
	var o projectOpts
	named := o.explain(&controlclient.APIError{Method: "POST", Path: "/apis/v1/accounts/acme/namespaces/prod/projects/api/deploy",
		StatusCode: 404, Message: "not_found: no such project"})
	if !strings.Contains(named.Error(), scopeHint) {
		t.Errorf("named: %v", named)
	}
	listing := o.explain(&controlclient.APIError{Method: "GET", Path: "/apis/v1/accounts/acme/projects", StatusCode: 404, Message: "not_found: no such account"})
	if strings.Contains(listing.Error(), "scope") {
		t.Errorf("list: %v", listing)
	}
	if _, err := pickProject(nil, "prod", "api"); err == nil || !strings.Contains(err.Error(), scopeHint) {
		t.Errorf("pickProject: %v", err)
	}
}
