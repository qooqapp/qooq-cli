//go:build !windows

package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A path that is not a regular file — a named pipe, or a link to one such as
// /dev/stdout — is written to as it is, the way backups were piped before.
func TestBackupToAPipeAndALinkToOne(t *testing.T) {
	t.Setenv("QOOQ_HOME", t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "SNAPSHOT") }))
	defer srv.Close()

	dir := t.TempDir()
	fifo := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip("mkfifo:", err)
	}
	link := filepath.Join(dir, "stdout-like")
	if err := os.Symlink(fifo, link); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{fifo, link} {
		got := make(chan string, 1)
		go func() {
			f, err := os.Open(fifo)
			if err != nil {
				got <- "open: " + err.Error()
				return
			}
			b, _ := io.ReadAll(f)
			f.Close()
			got <- string(b)
		}()
		root := newRootCmd()
		root.SetOut(io.Discard)
		root.SetErr(io.Discard)
		root.SetArgs([]string{"--addr", srv.URL, "system", "backup", target})
		if err := root.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("%s: %v", target, err)
		}
		select {
		case s := <-got:
			if s != "SNAPSHOT" {
				t.Errorf("%s: read %q", target, s)
			}
		case <-time.After(5 * time.Second):
			// The reader is still waiting: the snapshot went somewhere other
			// than the pipe (a file renamed over it).
			t.Fatalf("%s: nothing arrived on the pipe", target)
		}
	}
	// The pipe is still a pipe: nothing was renamed over it.
	if fi, err := os.Lstat(fifo); err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
		t.Errorf("pipe replaced: %v %v", fi, err)
	}
}
