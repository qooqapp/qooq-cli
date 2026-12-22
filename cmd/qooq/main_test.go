package main

import (
	"errors"
	"os"
	"strings"
	"testing"
)

// TestMain points QOOQ_HOME at an empty directory for the whole package: the
// clients read $QOOQ_HOME/token for loopback addresses, and the httptest
// servers these tests talk to are on loopback. Without this, a test run would
// read the token of whatever qooq is installed on the machine running it.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "qooq-cli-test-home-")
	if err != nil {
		panic(err)
	}
	os.Setenv("QOOQ_HOME", dir)
	// The developer's own qooq Cloud credentials must not reach a test.
	for _, k := range []string{"QOOQ_CONTROL_TOKEN", "QOOQ_ACCOUNT", "QOOQ_CONTROL_ADDR"} {
		os.Unsetenv(k)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func TestUnreachableHintOnlyForLocalDaemons(t *testing.T) {
	local := errors.New(`GET /v1/targets: Get "http://127.0.0.1:7778/v1/targets": dial tcp 127.0.0.1:7778: connect: connection refused`)
	if h := unreachableHint(local); !strings.Contains(h, "qooq up") {
		t.Errorf("hint = %q, want it to name qooq up", h)
	}
	remote := errors.New(`dial tcp 203.0.113.9:443: connect: connection refused`)
	if h := unreachableHint(remote); h != "" {
		t.Errorf("a remote server refusing is not fixed by qooq up: %q", h)
	}
	already := errors.New("qooq is not running on this machine (nothing answered at http://127.0.0.1:7778, connection refused): start it with `qooq up`")
	if h := unreachableHint(already); h != "" {
		t.Errorf("the message already says it: %q", h)
	}
}
