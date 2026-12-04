package main

import (
	"os"
	"strings"
	"testing"
)

func TestDBKindFromImage(t *testing.T) {
	cases := map[string]dbKind{
		"postgres:16-alpine":                        dbPostgres,
		"docker.io/library/postgres:15":             dbPostgres,
		"localhost:5000/team/postgres:16@sha256:ab": dbPostgres,
		"mysql:8":      dbMySQL,
		"mariadb:11.4": dbMariaDB,
		"mongo:7":      dbMongo,
		"MONGO":        dbMongo,
	}
	for img, want := range cases {
		got, ok := dbKindFromImage(img)
		if !ok || got != want {
			t.Errorf("%s: got %q ok=%v, want %q", img, got, ok, want)
		}
	}
	for _, img := range []string{"redis:7-alpine", "nginx:alpine", "myapp/postgres-exporter:1", ""} {
		if _, ok := dbKindFromImage(img); ok {
			t.Errorf("%q should not be supported", img)
		}
	}
}

func TestSnapshotCommandsHaveNoPasswordLiteral(t *testing.T) {
	for _, k := range []dbKind{dbPostgres, dbMySQL, dbMariaDB, dbMongo} {
		for _, stdin := range []bool{false, true} {
			script := k.dumpScript()
			if stdin {
				script = k.restoreScript()
			}
			args := dockerExecArgs("abc123", script, stdin)
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "-p") && k != dbPostgres && strings.Contains(joined, " -p") {
				t.Errorf("%s: uses -p: %s", k, joined)
			}
			if !strings.Contains(joined, "PASSWORD") {
				t.Errorf("%s: password must come from the container env: %s", k, joined)
			}
			// every password must be an env reference, never a literal
			for _, w := range strings.Fields(script) {
				if strings.Contains(w, "PASSWORD=") && !strings.Contains(w, "=\"$") {
					t.Errorf("%s: literal password in %q", k, w)
				}
			}
			if stdin != (args[1] == "-i") {
				t.Errorf("%s: -i should be set exactly for restore: %v", k, args)
			}
		}
	}
	if !strings.Contains(dbPostgres.dumpScript(), "--clean --if-exists") {
		t.Error("postgres dump must use --clean --if-exists")
	}
	if !strings.Contains(dbMongo.restoreScript(), "--drop") || !strings.Contains(dbMongo.dumpScript(), "--archive") {
		t.Error("mongo must use --archive and --drop")
	}
	if !strings.Contains(dbMariaDB.dumpScript(), "mariadb-dump") {
		t.Error("mariadb dump must try mariadb-dump")
	}
}

func TestRestoreRefusedWithoutYesOnNonTTY(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "stdin")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := confirmRestore(false, f, os.Stderr, "x"); err != errNeedYes {
		t.Fatalf("want errNeedYes, got %v", err)
	}
	if err := confirmRestore(true, f, os.Stderr, "x"); err != nil {
		t.Fatalf("--yes must pass: %v", err)
	}
}

func TestRestoreRefusedOnDevNull(t *testing.T) {
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := confirmRestore(false, f, os.Stderr, "x"); err != errNeedYes {
		t.Fatalf("want errNeedYes, got %v", err)
	}
}
