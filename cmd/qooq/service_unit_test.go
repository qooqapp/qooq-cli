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
	u := systemdUnit("/home/q/.qooq", watcherDaemon(), "/usr/local/bin/qooq-watcher", "", "", "/etc/qooq/node.env")
	i := strings.Index(u, "EnvironmentFile=/etc/qooq/node.env\n")
	if i < 0 {
		t.Fatalf("no EnvironmentFile= line:\n%s", u)
	}
	if j := strings.LastIndex(u, "Environment="+"QOOQ"); j > i {
		t.Errorf("an Environment= line comes after EnvironmentFile=; the file must be last:\n%s", u)
	}
	if strings.Contains(systemdUnit("/home/q/.qooq", watcherDaemon(), "/usr/local/bin/qooq-watcher", "", "", ""), "EnvironmentFile") {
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
	u := systemdUnit("/home/q/.qooq", d, "/bin/qooqd", "", "", env)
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
	plain := systemdUnit("/home/q/.qooq", d, "/bin/qooqd", "", "", "")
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

// T4: the service units carry the tokens, readable by the owner only.
func TestServiceUnitsKeepTokensPrivate(t *testing.T) {
	const secret = "unit-test-token"
	secrets := daemonAuthEnv(watcherDaemon(), envOf(nil), secret)

	t.Run("launchd", func(t *testing.T) {
		home := t.TempDir()
		path := filepath.Join(home, "app.qooq.qooq-watcher.plist")
		// An older install wrote it world-readable; the new one must not stay so.
		if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := writeServiceUnit("darwin", home, watcherDaemon(), "/bin/qooq-watcher", "", "", path, secrets); err != nil {
			t.Fatal(err)
		}
		assertMode(t, path, 0o600)
		data, _ := os.ReadFile(path)
		for _, k := range []string{"QOOQ_WATCHER_HTTP_TOKEN", "QOOQ_WATCHER_QOOQD_TOKEN"} {
			if !strings.Contains(string(data), "<key>"+k+"</key>\n    <string>"+secret+"</string>") {
				t.Errorf("plist does not carry %s", k)
			}
		}
	})

	t.Run("systemd", func(t *testing.T) {
		home := t.TempDir()
		path := filepath.Join(home, "qooq-watcher.service")
		if err := writeServiceUnit("linux", home, watcherDaemon(), "/bin/qooq-watcher", "", "/etc/qooq/node.env", path, secrets); err != nil {
			t.Fatal(err)
		}
		unit, _ := os.ReadFile(path)
		if strings.Contains(string(unit), secret) {
			t.Error("the token is in the world-readable unit file")
		}
		envPath := serviceSecretsPath(home, watcherDaemon())
		assertMode(t, envPath, 0o600)
		// The secrets file is loaded before the operator's, so the operator's wins.
		i := strings.Index(string(unit), "EnvironmentFile="+envPath+"\n")
		j := strings.Index(string(unit), "EnvironmentFile=/etc/qooq/node.env\n")
		if i < 0 || j < 0 || i > j {
			t.Errorf("want the token file loaded, then the operator's:\n%s", unit)
		}
		got := readEnvFile(envPath)
		if got["QOOQ_WATCHER_HTTP_TOKEN"] != secret || got["QOOQ_WATCHER_QOOQD_TOKEN"] != secret {
			t.Error("the token file does not carry both watcher tokens")
		}
	})

	t.Run("env file quoting", func(t *testing.T) {
		body, err := systemdEnvFile([]string{"A=plain-1.2_x", "B=has space$x"})
		if err != nil {
			t.Fatal(err)
		}
		if body != "A=plain-1.2_x\nB='has space$x'\n" {
			t.Errorf("got %q", body)
		}
		if _, err := systemdEnvFile([]string{"C=it's"}); err == nil {
			t.Error("a quote that cannot be written was accepted")
		}
	})
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Errorf("%s mode = %o, want %o", filepath.Base(path), got, want)
	}
}
