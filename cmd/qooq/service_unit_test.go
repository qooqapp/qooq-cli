package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A qooq Cloud node's settings reach the units through EnvironmentFile=, after the
// generated Environment= lines so systemd lets the file win; without it
// there is nowhere to put them that the next install would not overwrite.
func TestSystemdUnitLoadsTheEnvFile(t *testing.T) {
	u := systemdUnit("/home/q/.qooq", watcherDaemon(), "/usr/local/bin/qooq-watcher", "", "/etc/qooq/node.env")
	i := strings.Index(u, "EnvironmentFile=/etc/qooq/node.env\n")
	if i < 0 {
		t.Fatalf("no EnvironmentFile= line:\n%s", u)
	}
	if j := strings.LastIndex(u, "Environment="+"QOOQ"); j > i {
		t.Errorf("an Environment= line comes after EnvironmentFile=; the file must be last:\n%s", u)
	}
	if strings.Contains(systemdUnit("/home/q/.qooq", watcherDaemon(), "/usr/local/bin/qooq-watcher", "", ""), "EnvironmentFile") {
		t.Error("EnvironmentFile= written without --env-file")
	}
}

func writeEnv(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "node.env")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// qooqd lets a flag beat its environment variable, so a generated flag whose
// variable the env file sets would silently defeat the file.
func TestSystemdUnitEnvFileWinsOverGeneratedFlags(t *testing.T) {
	env := writeEnv(t, "# node\nQOOQ_INGRESS_HTTP_PORT=18080\nexport QOOQ_X=1\nQOOQ_BUILD_CACHE_MAX=\"50g\"\n")
	d := qooqdDaemon([]string{"-ingress", "-ingress-http-port", "80", "-ingress-bind-ip", "10.0.0.1"})
	u := systemdUnit("/home/q/.qooq", d, "/bin/qooqd", "", env)
	for _, bad := range []string{`"-ingress-http-port"`, `"-build-cache-max"`, `"80"`, `"10g"`} {
		if strings.Contains(u, bad) {
			t.Errorf("ExecStart still carries %s, which would override the env file:\n%s", bad, u)
		}
	}
	for _, keep := range []string{`"-ingress"`, `"-ingress-bind-ip" "10.0.0.1"`, `"-listen"`} {
		if !strings.Contains(u, keep) {
			t.Errorf("ExecStart lost %s:\n%s", keep, u)
		}
	}
	// without an env file nothing changes
	plain := systemdUnit("/home/q/.qooq", d, "/bin/qooqd", "", "")
	if !strings.Contains(plain, `"-ingress-http-port" "80"`) || !strings.Contains(plain, `"-build-cache-max" "10g"`) {
		t.Errorf("flags dropped without --env-file:\n%s", plain)
	}
}

func TestWatcherHealthCheckFollowsEnvFile(t *testing.T) {
	d := watcherAtEnvAddress(watcherDaemon(), readEnvFile(writeEnv(t, "QOOQ_WATCHER_HTTP_HOST=10.0.0.5\nQOOQ_WATCHER_HTTP_PORT=9000\n")))
	if d.host != "10.0.0.5" || d.port != 9000 {
		t.Errorf("got %s:%d", d.host, d.port)
	}
	w := watcherAtEnvAddress(watcherDaemon(), map[string]string{"QOOQ_WATCHER_HTTP_HOST": "0.0.0.0"})
	if w.host != "" || w.port != 7778 {
		t.Errorf("wildcard should stay on loopback: %s:%d", w.host, w.port)
	}
}
