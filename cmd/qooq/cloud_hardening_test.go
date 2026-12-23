package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const leak = "qct_must-not-leak-0123"

// QOOQ_ACCOUNT goes with the env token only: a stored login keeps its own
// account, so `auth status` and the calls agree.
func TestQOOQ_ACCOUNTIgnoredForAStoredLogin(t *testing.T) {
	t.Setenv("QOOQ_HOME", t.TempDir())
	t.Setenv("QOOQ_CONTROL_ADDR", "http://control.test")
	t.Setenv(envAccount, "other")
	if err := saveLogin("http://control.test", storedLogin{Token: "x", Account: "acme"}); err != nil {
		t.Fatal(err)
	}
	c, err := resolveCloudCtx(context.Background(), "", "")
	if err != nil || c.account != "acme" || c.fromEnv {
		t.Fatalf("stored login: %+v %v", c, err)
	}
	if c, _ := resolveCloudCtx(context.Background(), "", "flag"); c.account != "flag" {
		t.Errorf("--account ignored: %q", c.account)
	}
	t.Setenv(envControlToken, leak)
	if c, _ := resolveCloudCtx(context.Background(), "", ""); c.account != "other" || !c.fromEnv {
		t.Errorf("env token: %+v", c)
	}
}

func TestCloudCredsNeverPrintTheToken(t *testing.T) {
	c := cloudCreds{addr: "https://x.test", token: leak, account: "acme", fromEnv: true}
	for _, s := range []string{fmt.Sprint(c), fmt.Sprintf("%v %+v %#v %s", c, c, c, c)} {
		if strings.Contains(s, leak) {
			t.Errorf("token printed: %s", s)
		}
	}
}

// Nothing qooq starts gets the qooq Cloud credentials: the daemons (whose
// process runtime runs repository code), git, and the MCP local tools.
func TestCloudCredentialsAreNotPassedOn(t *testing.T) {
	t.Setenv(envControlToken, leak)
	t.Setenv(envAccount, "acme")
	has := func(env []string) bool {
		for _, kv := range env {
			if strings.HasPrefix(kv, envControlToken+"=") || strings.HasPrefix(kv, envAccount+"=") {
				return true
			}
		}
		return false
	}
	env := daemonEnv(os.Environ(), []string{"QOOQ_TOKEN=local"}, []string{"X=1"})
	if has(env) || !strings.Contains(strings.Join(env, "\n"), "QOOQ_TOKEN=local") {
		t.Errorf("daemon env: %v", env)
	}
	if has(gitCmd(t.TempDir(), "status").Env) {
		t.Error("git gets the token")
	}

	// A local MCP tool, through the real subprocess path.
	p := filepath.Join(t.TempDir(), "qooq")
	if err := os.WriteFile(p, []byte("#!/bin/sh\nenv\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	text, isErr := runTool(context.Background(), p, mcpTool{args: func(mcpArgs) ([]string, string, func(), error) {
		return []string{"status"}, "", nil, nil
	}}, mcpArgs{})
	if isErr || strings.Contains(text, leak) || strings.Contains(text, envAccount+"=") || !strings.Contains(text, "PATH=") {
		t.Errorf("MCP subprocess env:\n%s", text)
	}
}

func TestServiceUnitsDoNotCarryTheCloudToken(t *testing.T) {
	t.Setenv(envControlToken, leak)
	for _, d := range []daemon{qooqdDaemon(nil), watcherDaemon()} {
		if s := launchdPlist("/home/u/.qooq", d, "/bin/x", "", nil); strings.Contains(s, leak) {
			t.Errorf("%s plist carries the token", d.name)
		}
		if strings.Contains(strings.Join(serviceEnv("/home/u/.qooq", d, ""), "\n"), leak) {
			t.Errorf("%s unit env carries the token", d.name)
		}
	}
}

// A missing account prints nothing on stdout: a script reading the status
// must not see an address and take it for a half-working login.
func TestEnvAuthStatusWithoutAccountPrintsNothing(t *testing.T) {
	t.Setenv(envControlToken, leak)
	t.Setenv(envAccount, "")
	old := httptest.NewServer(http.NotFoundHandler())
	defer old.Close()
	var out bytes.Buffer
	err := envAuthStatus(context.Background(), &out, old.URL, "")
	if err == nil || !strings.Contains(err.Error(), envAccount) || out.Len() != 0 {
		t.Fatalf("err=%v out=%q", err, out.String())
	}
}

func TestUploadableDirRefusesHomeAndCredentials(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home", "u")
	project := filepath.Join(home, "code", "site")
	ssh := filepath.Join(home, ".ssh")
	for _, d := range []string{project, ssh, filepath.Join(home, "code", ".hidden-project")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(root, "innocent")
	if err := os.Symlink(ssh, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)

	for _, bad := range []string{"/", home, filepath.Dir(home), root, ssh, link} {
		if _, err := uploadableDir(bad); err == nil || !strings.Contains(err.Error(), "refusing") {
			t.Errorf("%s: err=%v, want a refusal", bad, err)
		}
	}
	for _, ok := range []string{project, filepath.Join(home, "code", ".hidden-project")} {
		if _, err := uploadableDir(ok); err != nil {
			t.Errorf("%s refused: %v", ok, err)
		}
	}

	// The tool says so, as a tool error, before anything is packed.
	t.Setenv(envControlToken, leak)
	t.Setenv(envAccount, "acme")
	msgs := mcpSession(t, fakeSelf(t), call("qooq_cloud_deploy", `{"path":"`+home+`"}`))
	if text, isErr := callText(t, msgs[0]); !isErr || !strings.Contains(text, "home directory") {
		t.Errorf("isError=%v %q", isErr, text)
	}
}

// A long call does not hold the line: ping is answered while it runs, and
// notifications/cancelled stops it (with no response, as MCP says).
func TestMCPPingDuringACallAndCancel(t *testing.T) {
	started, stopped := make(chan struct{}), make(chan error, 1)
	slow := mcpTool{Name: "slow", InputSchema: schema(nil, map[string]any{}), exclusive: true, timeout: time.Minute,
		run: func(ctx context.Context, _ mcpArgs) (string, bool) {
			close(started)
			<-ctx.Done()
			stopped <- ctx.Err()
			return "stopped", true
		}}
	pr, pw := io.Pipe()
	var out syncBuffer
	done := make(chan error, 1)
	go func() { done <- serveMCPTools(context.Background(), pr, &out, "", []mcpTool{slow}) }()

	fmt.Fprintln(pw, `{"jsonrpc":"2.0","id":"call-1","method":"tools/call","params":{"name":"slow","arguments":{}}}`)
	<-started
	fmt.Fprintln(pw, `{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(out.String(), `"id":2`) {
		if time.Now().After(deadline) {
			t.Fatalf("ping not answered while a call runs; output %q", out.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	fmt.Fprintln(pw, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"call-1","reason":"user"}}`)
	select {
	case err := <-stopped:
		if err != context.Canceled {
			t.Errorf("call ended with %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("notifications/cancelled did not cancel the call")
	}
	pw.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), `"call-1"`) {
		t.Errorf("a cancelled call was answered: %s", out.String())
	}
}

func TestCleanFieldDropsControlsAndBidiAndCountsRunes(t *testing.T) {
	in := "ok\x1b[31m\u0085\u009b‮evil⁦x⁩ é"
	if got := cleanField(in, 0); got != "ok[31mevilx é" {
		t.Errorf("cleanField = %q", got)
	}
	if got := cleanField("ééééé", 3); got != "ééé…" {
		t.Errorf("rune truncation = %q", got)
	}
}

// syncBuffer is a bytes.Buffer safe to read while the server writes it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
