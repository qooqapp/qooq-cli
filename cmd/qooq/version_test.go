package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The daemons come from another repo with their own numbers: --version shows
// qooqd's when one answers, and only the CLI's when none does.
func TestVersionShowsTheDaemonToo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"version":"9.9.9","runtime":"docker","api_version":"v1"}`))
	}))
	defer srv.Close()

	run := func(a string) string {
		t.Setenv("QOOQ_ADDR", a)
		root := newRootCmd()
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetArgs([]string{"--version"})
		if err := root.Execute(); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if got := run(srv.URL); !strings.Contains(got, "qooqd version 9.9.9") || !strings.HasPrefix(got, "qooq version ") {
		t.Errorf("with a daemon: %q", got)
	}
	srv.Close()
	if got := run(srv.URL); strings.Contains(got, "qooqd") {
		t.Errorf("without a daemon: %q", got)
	}
}
