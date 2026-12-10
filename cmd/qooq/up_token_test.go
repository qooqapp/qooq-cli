package main

import (
	"context"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func envOf(kv map[string]string) func(string) string {
	return func(k string) string { return kv[k] }
}

// T5: tokens the caller exported keep winning; the local token only fills
// what is unset. With no local token the result is what `qooq up` did before
// the local token existed.
func TestDaemonAuthEnvKeepsExplicitTokens(t *testing.T) {
	cases := []struct {
		name  string
		d     daemon
		kv    map[string]string
		local string
		want  []string
	}{
		// Before the local token (local == ""): unchanged behavior.
		{"watcher gets qooqd's token", watcherDaemon(), map[string]string{"QOOQ_TOKEN": "s3cret"}, "",
			[]string{"QOOQ_WATCHER_QOOQD_TOKEN=s3cret"}},
		{"explicit watcher qooqd token wins", watcherDaemon(), map[string]string{"QOOQ_TOKEN": "s3cret", "QOOQ_WATCHER_QOOQD_TOKEN": "other"}, "",
			[]string{"QOOQ_WATCHER_QOOQD_TOKEN=other"}},
		{"no token anywhere, nothing added", watcherDaemon(), map[string]string{}, "", nil},
		{"qooqd keeps the exported token", qooqdDaemon(nil), map[string]string{"QOOQ_TOKEN": "s3cret"}, "",
			[]string{"QOOQ_TOKEN=s3cret"}},

		// With a local token, exported values still win.
		{"exported QOOQ_TOKEN beats the local token", qooqdDaemon(nil), map[string]string{"QOOQ_TOKEN": "s3cret"}, "local",
			[]string{"QOOQ_TOKEN=s3cret"}},
		{"watcher calls qooqd with the exported token", watcherDaemon(), map[string]string{"QOOQ_TOKEN": "s3cret"}, "local",
			[]string{"QOOQ_WATCHER_QOOQD_TOKEN=s3cret", "QOOQ_WATCHER_HTTP_TOKEN=local"}},
		{"exported watcher tokens win", watcherDaemon(), map[string]string{"QOOQ_WATCHER_QOOQD_TOKEN": "q", "QOOQ_WATCHER_HTTP_TOKEN": "h"}, "local",
			[]string{"QOOQ_WATCHER_QOOQD_TOKEN=q", "QOOQ_WATCHER_HTTP_TOKEN=h"}},
		// A QOOQ_WATCHER_TOKEN exported for the CLI is what the CLI sends,
		// so the watcher must expect that one, not the local token.
		{"CLI's watcher token becomes the watcher's", watcherDaemon(), map[string]string{"QOOQ_WATCHER_TOKEN": "w"}, "local",
			[]string{"QOOQ_WATCHER_QOOQD_TOKEN=local", "QOOQ_WATCHER_HTTP_TOKEN=w"}},
		{"nothing exported: local token everywhere", watcherDaemon(), map[string]string{}, "local",
			[]string{"QOOQ_WATCHER_QOOQD_TOKEN=local", "QOOQ_WATCHER_HTTP_TOKEN=local"}},
	}
	for _, c := range cases {
		if got := daemonAuthEnv(c.d, envOf(c.kv), c.local); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

// T2: the daemon definitions `qooq up` starts create the token on first use,
// 0600, give it to all three variables, and reuse it on the next run.
func TestUpDaemonsGetALocalToken(t *testing.T) {
	home := t.TempDir()
	t.Setenv("QOOQ_HOME", home)
	none := envOf(nil)

	qEnv, err := daemonLaunchEnv(home, qooqdDaemon(nil), none)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(home, "token"))
	if err != nil {
		t.Fatalf("no token file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("token file mode = %o, want 600", perm)
	}
	tok, err := readLocalToken(home)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := hex.DecodeString(tok); err != nil || len(b) < 32 {
		t.Errorf("token is not >= 32 random bytes in hex (len %d)", len(tok))
	}

	wEnv, err := daemonLaunchEnv(home, watcherDaemon(), none)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"QOOQ_TOKEN=" + tok} {
		if !slices.Contains(qEnv, want) {
			t.Errorf("qooqd is not started with the local token in %s", strings.SplitN(want, "=", 2)[0])
		}
	}
	for _, want := range []string{"QOOQ_WATCHER_HTTP_TOKEN=" + tok, "QOOQ_WATCHER_QOOQD_TOKEN=" + tok} {
		if !slices.Contains(wEnv, want) {
			t.Errorf("the watcher is not started with the local token in %s", strings.SplitN(want, "=", 2)[0])
		}
	}
	// Its own paths are still there: the token was added, nothing replaced.
	if !slices.Contains(wEnv, "QOOQ_WATCHER_SQLITE_PATH="+filepath.Join(home, "watcher.db")) {
		t.Error("the watcher lost its own environment")
	}

	// Second run: same token, file untouched.
	again, err := ensureLocalToken(home)
	if err != nil {
		t.Fatal(err)
	}
	if again != tok {
		t.Error("a second run replaced the token")
	}
	if entries, _ := os.ReadDir(home); len(entries) != 1 {
		t.Errorf("temporary files left behind: %d entries in QOOQ_HOME", len(entries))
	}
}

// T3: the local token goes only to loopback addresses.
func TestLocalTokenOnlyGoesToLoopback(t *testing.T) {
	home := t.TempDir()
	t.Setenv("QOOQ_HOME", home)
	tok, err := ensureLocalToken(home)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"http://127.0.0.1:7777", "http://localhost:7778", "http://[::1]:7777", "http://127.0.0.1:7777/"} {
		if tokenFor(u, "") != tok {
			t.Errorf("%s: local token not used", u)
		}
	}
	for _, u := range []string{"http://203.0.113.10:7777", "https://qooq.example.com", "http://127.0.0.1.example.com:7777",
		"http://127.0.0.1@example.com:7777", "http://0.0.0.0:7777", "not a url"} {
		if tokenFor(u, "") != "" {
			t.Errorf("%s: local token sent to a non-loopback address", u)
		}
	}
	if tokenFor("http://127.0.0.1:7777", "explicit") != "explicit" {
		t.Error("an explicit token must win over the local one")
	}
	if tokenFor("http://203.0.113.10:7777", "explicit") != "explicit" {
		t.Error("an explicit token must still go to a remote address")
	}
}

// T3, wired: the clients the commands use send it.
func TestClientsSendTheLocalTokenToLoopback(t *testing.T) {
	home := t.TempDir()
	t.Setenv("QOOQ_HOME", home)
	tok, err := ensureLocalToken(home)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/v1/targets") {
			_, _ = w.Write([]byte("[]"))
			return
		}
		_, _ = w.Write([]byte(`{"version":"test"}`))
	}))
	defer srv.Close()

	oldAddr, oldTok, oldWAddr, oldWTok := addr, token, watcherAddr, watcherToken
	defer func() { addr, token, watcherAddr, watcherToken = oldAddr, oldTok, oldWAddr, oldWTok }()
	addr, token, watcherAddr, watcherToken = srv.URL, "", srv.URL, ""

	if _, err := newClient().Version(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := newWatcherClient().ListTargets(context.Background()); err != nil {
		t.Fatal(err)
	}
	for i, h := range got {
		if h != "Bearer "+tok {
			t.Errorf("request %d did not carry the local token", i)
		}
	}
	if len(got) != 2 {
		t.Fatalf("want 2 requests, got %d", len(got))
	}
}
