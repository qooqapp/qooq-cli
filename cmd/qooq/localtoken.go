package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// The local API token.
//
// qooqd's API runs any image with any host path mounted, so whoever can call
// it owns the machine. Bound to loopback with no token, the only guard was a
// Host-header check that stops browsers and nothing else — and on Docker
// Desktop and OrbStack the containers qooq deploys can reach the host's
// loopback through host.docker.internal. So `qooq up` gives both daemons a
// token on first run and keeps it in $QOOQ_HOME/token, where every later CLI
// call on this machine picks it up.
//
// The daemons get it through the environment variables they already read
// (QOOQ_TOKEN, QOOQ_WATCHER_HTTP_TOKEN, QOOQ_WATCHER_QOOQD_TOKEN), not new
// flags, so this CLI still starts daemon binaries that predate it.

const localTokenFile = "token"

func localTokenPath(home string) string { return filepath.Join(home, localTokenFile) }

// readLocalToken returns the token `qooq up` stored, or "" when there is none.
func readLocalToken(home string) (string, error) {
	data, err := os.ReadFile(localTokenPath(home))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// ensureLocalToken returns the stored token, creating it on first use: 32
// random bytes, hex, mode 0600.
//
// Written to a temporary file and then linked into place: a reader never sees
// a half-written token, and two `qooq up` racing each other cannot replace
// the token the first one already handed to a daemon — the loser's link
// fails and it reads the winner's.
func ensureLocalToken(home string) (string, error) {
	if tok, err := readLocalToken(home); err != nil || tok != "" {
		return tok, err
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate API token: %w", err)
	}
	tok := hex.EncodeToString(buf)

	path := localTokenPath(home)
	tmp, err := os.CreateTemp(home, ".token-*")
	if err != nil {
		return "", fmt.Errorf("write %s: %w", path, err)
	}
	defer os.Remove(tmp.Name())
	// CreateTemp already uses 0600; said again so it does not depend on that.
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return "", fmt.Errorf("write %s: %w", path, err)
	}
	if _, err := tmp.WriteString(tok + "\n"); err != nil {
		tmp.Close()
		return "", fmt.Errorf("write %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Link(tmp.Name(), path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return readLocalToken(home)
		}
		// A filesystem without hard links: rename, which is still atomic.
		if err := os.Rename(tmp.Name(), path); err != nil {
			return "", fmt.Errorf("write %s: %w", path, err)
		}
	}
	return tok, nil
}

// isLoopbackURL reports whether a daemon base URL points at this machine.
// Only then may the local token go with a request: it is this machine's
// secret, and sending it to whatever QOOQ_ADDR names would hand it out.
func isLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// tokenFor is the bearer token a request to baseURL carries: the explicit one
// (--token / --watcher-token / the env var) when given, else the local token
// for a loopback address, else none.
func tokenFor(baseURL, explicit string) string {
	if explicit != "" {
		return explicit
	}
	if !isLoopbackURL(baseURL) {
		return ""
	}
	home, err := qooqHome()
	if err != nil {
		return ""
	}
	tok, _ := readLocalToken(home)
	return tok
}

// daemonAuthEnv is the token environment a daemon is started with, from the
// caller's environment and the local token.
//
// Values the caller set explicitly win, so a setup that already exported
// QOOQ_TOKEN keeps the token it chose; the local token fills only what is
// unset. It also keeps the pair agreeing: the watcher's token for calling
// qooqd is whatever qooqd ends up with, and a QOOQ_WATCHER_TOKEN exported for
// the CLI becomes the watcher's own token rather than one the CLI does not
// send.
func daemonAuthEnv(d daemon, getenv func(string) string, localToken string) []string {
	qooqdToken := firstNonEmpty(getenv("QOOQ_TOKEN"), localToken)
	var env []string
	switch d.name {
	case "qooqd":
		if qooqdToken != "" {
			env = append(env, "QOOQ_TOKEN="+qooqdToken)
		}
	case "qooq-watcher":
		if t := firstNonEmpty(getenv("QOOQ_WATCHER_QOOQD_TOKEN"), qooqdToken); t != "" {
			env = append(env, "QOOQ_WATCHER_QOOQD_TOKEN="+t)
		}
		if t := firstNonEmpty(getenv("QOOQ_WATCHER_HTTP_TOKEN"), getenv("QOOQ_WATCHER_TOKEN"), localToken); t != "" {
			env = append(env, "QOOQ_WATCHER_HTTP_TOKEN="+t)
		}
	}
	return env
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// writePrivateFile replaces path with data, readable by its owner only. The
// file is never visible with looser permissions, even when an older copy was.
func writePrivateFile(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
