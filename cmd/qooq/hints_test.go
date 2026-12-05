package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/qooqapp/qooq/pkg/client"
	"github.com/qooqapp/qooq/pkg/watcherclient"
)

// `component ls` marks a stale row; the note under the table says what to run.
func TestStaleAddrNoteNamesTheCommand(t *testing.T) {
	fresh := client.ComponentResponse{Name: "a"}
	stale := client.ComponentResponse{Name: "b", AdvertiseHostAtDeploy: "192.0.2.1"}
	if got := staleAddrNote([]client.ComponentResponse{fresh}); got != "" {
		t.Fatalf("no stale app, got a note: %q", got)
	}
	one := staleAddrNote([]client.ComponentResponse{fresh, stale})
	if !strings.Contains(one, "1 app was") || !strings.Contains(one, "qooq watch redeploy --stale-addr") {
		t.Fatalf("one stale app: %q", one)
	}
	two := staleAddrNote([]client.ComponentResponse{stale, stale})
	if !strings.Contains(two, "2 apps were") {
		t.Fatalf("two stale apps: %q", two)
	}
}

// On a terminal the deploy result leaves out url:, because deployed: on
// stderr names the same addresses right below. Piped, it keeps it.
func TestDeployResultPrintsTheURLOnceOnATerminal(t *testing.T) {
	res := &watcherclient.TargetResponse{ComponentName: "site", LastBuildStatus: "success", Endpoints: []string{"http://h:19001"}}
	old := isTerminal
	t.Cleanup(func() { isTerminal = old })

	isTerminal = func(io.Writer) bool { return true }
	var tty bytes.Buffer
	_ = printLocal(&tty, "", res)
	if strings.Contains(tty.String(), "url:") {
		t.Errorf("on a terminal the result repeats the URL:\n%s", tty.String())
	}

	isTerminal = func(io.Writer) bool { return false }
	var piped bytes.Buffer
	_ = printLocal(&piped, "", res)
	if !strings.Contains(piped.String(), "url:      http://h:19001") {
		t.Errorf("piped, the result lost its url: line:\n%s", piped.String())
	}
}

// The note is printed by `component ls` itself, not only built by the helper.
func TestComponentLsPrintsTheStaleAddrNote(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]client.ComponentResponse{
			{ID: "01A", Name: "web", Phase: "Running", AdvertiseHostAtDeploy: "192.0.2.1"},
		})
	}))
	defer srv.Close()
	old := addr
	addr = srv.URL
	t.Cleanup(func() { addr = old })

	var errs bytes.Buffer
	cmd := lsCmd()
	cmd.SetErr(&errs)
	cmd.SetArgs(nil)
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errs.String(), "qooq watch redeploy --stale-addr") {
		t.Fatalf("component ls with a stale app does not say what to run; stderr:\n%s", errs.String())
	}
}
