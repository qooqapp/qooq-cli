package main

import (
	"os"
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
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
