package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestALoginUnderTheOldCloudAddressMovesToTheNewOne(t *testing.T) {
	home := t.TempDir()
	t.Setenv("QOOQ_HOME", home)
	t.Setenv("QOOQ_CONTROL_ADDR", "")
	old := storedLogin{Token: "tok-old", SignedInAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	raw, _ := json.Marshal(authStore{Logins: map[string]storedLogin{"https://qooqapp.com/": old}})
	if err := os.WriteFile(filepath.Join(home, "auth.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	if got := controlAddr(""); got != cloudAddr {
		t.Fatalf("controlAddr = %q, want %q", got, cloudAddr)
	}
	for _, addr := range []string{cloudAddr, "https://qooqapp.com", "https://QOOQAPP.com/"} {
		l, ok, err := loadLogin(addr)
		if err != nil || !ok || l.Token != "tok-old" {
			t.Errorf("loadLogin(%q) = %+v %v %v, want the old token", addr, l, ok, err)
		}
	}
	b, err := os.ReadFile(filepath.Join(home, "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	var st authStore
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Logins) != 1 || st.Logins[cloudAddr].Token != "tok-old" {
		t.Errorf("stored logins = %+v, want only %s", st.Logins, cloudAddr)
	}
}

func TestTheNewerOfTwoCloudLoginsWins(t *testing.T) {
	older := storedLogin{Token: "a", SignedInAt: time.Unix(100, 0)}
	newer := storedLogin{Token: "b", SignedInAt: time.Unix(200, 0)}
	for _, tc := range []struct {
		oldL, newL storedLogin
		want       string
	}{
		{older, newer, "b"},
		{newer, older, "b"},
	} {
		st := authStore{Logins: map[string]storedLogin{oldCloudAddr: tc.oldL, cloudAddr: tc.newL}}
		if !migrateMovedLogins(&st) {
			t.Fatal("no change reported")
		}
		if len(st.Logins) != 1 || st.Logins[cloudAddr].Token != tc.want {
			t.Errorf("logins = %+v, want token %s", st.Logins, tc.want)
		}
	}
	st := authStore{Logins: map[string]storedLogin{"http://localhost:8080": older}}
	if migrateMovedLogins(&st) || len(st.Logins) != 1 {
		t.Errorf("a local login must be left alone: %+v", st.Logins)
	}
}

func TestAnExplicitOldCloudAddressIsTheNewOne(t *testing.T) {
	t.Setenv("QOOQ_HOME", t.TempDir())
	if got := controlAddr("https://qooqapp.com/"); got != cloudAddr {
		t.Errorf("flag: %q", got)
	}
	t.Setenv("QOOQ_CONTROL_ADDR", "https://www.qooqapp.com")
	if got := controlAddr(""); got != cloudAddr {
		t.Errorf("env: %q", got)
	}
	if got := controlAddr("https://staging.example.com"); got != "https://staging.example.com" {
		t.Errorf("other address changed: %q", got)
	}
}
