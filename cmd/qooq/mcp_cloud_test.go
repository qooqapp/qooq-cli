package main

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// requireToken refuses any request without the bearer, so a passing test
// proves the tool sent QOOQ_CONTROL_TOKEN.
func requireToken(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+envTok {
			w.WriteHeader(401)
			w.Write([]byte(`{"error":{"code":"unauthorized","message":"no"}}`))
			return
		}
		h.ServeHTTP(w, r)
	})
}

func cloudEnv(t *testing.T, srv *httptest.Server) {
	t.Helper()
	t.Setenv("QOOQ_HOME", t.TempDir())
	t.Setenv(envControlToken, envTok)
	t.Setenv(envAccount, "acme")
	t.Setenv("QOOQ_CONTROL_ADDR", srv.URL)
}

var callID int

// call is one tools/call request with an id of its own.
func call(name, args string) string {
	callID++
	return `{"jsonrpc":"2.0","id":` + strconv.Itoa(callID) + `,"method":"tools/call","params":{"name":"` + name + `","arguments":` + args + `}}`
}

func TestMCPCloudToolsAreListed(t *testing.T) {
	msgs := mcpSession(t, fakeSelf(t), `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	names := map[string]bool{}
	for _, x := range msgs[0]["result"].(map[string]any)["tools"].([]any) {
		names[x.(map[string]any)["name"].(string)] = true
	}
	for _, want := range []string{"qooq_cloud_deploy", "qooq_cloud_status", "qooq_cloud_logs", "qooq_cloud_list"} {
		if !names[want] {
			t.Errorf("tool %s missing", want)
		}
	}
}

func TestMCPCloudListStatusLogsWithEnvToken(t *testing.T) {
	f := &fakeControl{lists: []string{list(proj("success", 3, "", `,"endpoints":["https://web.example.test"],"phase":"Running"`))}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	cloudEnv(t, srv)

	msgs := mcpSession(t, fakeSelf(t),
		call("qooq_cloud_list", `{}`),
		call("qooq_cloud_status", `{"name":"web"}`),
		call("qooq_cloud_logs", `{"name":"web","tail":25}`),
	)
	for i, want := range []string{"web", "https://web.example.test", "app says hello"} {
		text, isErr := callText(t, msgs[i])
		if isErr || !strings.Contains(text, want) {
			t.Errorf("call %d: isError=%v, want %q in:\n%s", i, isErr, want, text)
		}
	}
	if len(f.logQueries) != 1 || f.logQueries[0] != "tail=25" {
		t.Errorf("logs: queries %v, want a single non-follow tail=25", f.logQueries)
	}
}

func TestMCPCloudDeployUploadsWithEnvToken(t *testing.T) {
	pollEvery = 5 * time.Millisecond
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"index.html": "hi", "qooq.yaml": "version: 1\napp: site\n"})
	f := &fakeUploadControl{queued: true, gens: []string{
		uploadProj("success", 6, "2026-11-03T10:00:00Z", `,"endpoints":["https://site.example.test"],"phase":"Running"`),
	}}
	srv := httptest.NewServer(requireToken(f))
	defer srv.Close()
	cloudEnv(t, srv)

	msgs := mcpSession(t, fakeSelf(t),
		call("qooq_cloud_deploy", `{"path":"`+dir+`","force":true}`),
		call("qooq_cloud_deploy", `{"path":"relative/dir"}`),
	)
	text, isErr := callText(t, msgs[0])
	if isErr || !strings.Contains(text, "https://site.example.test") {
		t.Fatalf("deploy: isError=%v\n%s", isErr, text)
	}
	if len(f.uploads) != 1 || !f.forceSeen {
		t.Errorf("uploads=%v force=%v", f.uploads, f.forceSeen)
	}
	if text, isErr := callText(t, msgs[1]); !isErr || !strings.Contains(text, "absolute") {
		t.Errorf("relative path: isError=%v %q", isErr, text)
	}
}

// Without QOOQ_CONTROL_TOKEN or a stored login every cloud tool says what to
// do, as a tool error, and nothing is sent.
func TestMCPCloudToolsWithoutCredentials(t *testing.T) {
	hit := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit = true }))
	defer srv.Close()
	t.Setenv("QOOQ_HOME", t.TempDir())
	t.Setenv("QOOQ_CONTROL_ADDR", srv.URL)
	dir := t.TempDir()

	msgs := mcpSession(t, fakeSelf(t),
		call("qooq_cloud_list", `{}`),
		call("qooq_cloud_status", `{"name":"web"}`),
		call("qooq_cloud_logs", `{"name":"web"}`),
		call("qooq_cloud_deploy", `{"path":"`+dir+`"}`),
	)
	for i, m := range msgs {
		text, isErr := callText(t, m)
		if !isErr || !strings.Contains(text, "QOOQ_CONTROL_TOKEN") || !strings.Contains(text, "qooq auth login") {
			t.Errorf("call %d: isError=%v %q", i, isErr, text)
		}
	}
	if hit {
		t.Error("a request reached qooq Cloud without credentials")
	}

	// A token no one can name an account for (old server) names the missing variable.
	old := httptest.NewServer(http.NotFoundHandler())
	defer old.Close()
	t.Setenv("QOOQ_CONTROL_ADDR", old.URL)
	t.Setenv(envControlToken, envTok)
	msgs = mcpSession(t, fakeSelf(t), call("qooq_cloud_list", `{}`))
	if text, isErr := callText(t, msgs[0]); !isErr || !strings.Contains(text, "QOOQ_ACCOUNT") || strings.Contains(text, envTok+" ") {
		t.Errorf("no account: isError=%v %q", isErr, text)
	}
}

// A scoped token's refusal reaches the agent in the same plain words.
func TestMCPCloudScopedTokenRefusal(t *testing.T) {
	srv := httptest.NewServer(requireToken(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		w.Write([]byte(`{"error":{"code":"token_forbidden","action":"project.list","target":"acme","missing":"action"}}`))
	})))
	defer srv.Close()
	cloudEnv(t, srv)
	msgs := mcpSession(t, fakeSelf(t), call("qooq_cloud_list", `{}`))
	text, isErr := callText(t, msgs[0])
	if !isErr || !strings.Contains(text, "this token isn't allowed to project.list on acme") {
		t.Errorf("isError=%v %q", isErr, text)
	}
}
