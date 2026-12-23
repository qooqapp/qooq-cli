package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/qooqapp/qooq/pkg/controlclient"
)

// Credentials for qooq Cloud without a sign-in.
//
// An agent, a CI job or a container has no browser and no auth.json, and
// should not need one: QOOQ_CONTROL_TOKEN carries an API token from the
// console, and it wins over anything stored. The token is only ever held in
// memory — never printed, never written — and any error that happens to
// contain it has it masked.

const (
	envControlToken = "QOOQ_CONTROL_TOKEN"
	envAccount      = "QOOQ_ACCOUNT"
)

// envToken is QOOQ_CONTROL_TOKEN, or "" when it is unset or blank.
func envToken() string { return strings.TrimSpace(os.Getenv(envControlToken)) }

// tokenFile is --token-file: a file (or "-" for stdin) holding an API token
// for this command only. It wins over QOOQ_CONTROL_TOKEN. The token is never
// a flag value, so it is not in argv, the process list or shell history.
var tokenFile string

const maxTokenFileBytes = 4 << 10

var (
	stdinTokenOnce sync.Once
	stdinToken     string
	stdinTokenErr  error

	maskMu    sync.Mutex
	maskFiles []string // tokens read from --token-file, masked in errors
)

// explicitToken reports whether a token was handed in (--token-file or the
// environment) rather than left to the stored login.
func explicitToken() bool { return tokenFile != "" || envToken() != "" }

// readTokenFile returns the token in path ("-" is stdin, read once). The file
// must not be readable by group or others, and is capped at 4 KiB.
func readTokenFile(path string) (string, error) {
	var tok string
	if path == "-" {
		stdinTokenOnce.Do(func() {
			stdinToken, stdinTokenErr = readTokenFrom(os.Stdin, "stdin")
		})
		tok, err := stdinToken, stdinTokenErr
		if err == nil {
			noteMasked(tok)
		}
		return tok, err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("--token-file: %w", err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("--token-file: %w", err)
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("--token-file %s is not a regular file (a <(cmd) process substitution is refused on purpose): pipe the token in with --token-file - instead", path)
	}
	if runtime.GOOS != "windows" && st.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("--token-file %s is readable by other users (mode %04o): run `chmod 600 %s`", path, st.Mode().Perm(), path)
	}
	tok, err = readTokenFrom(f, path)
	if err == nil {
		noteMasked(tok)
	}
	return tok, err
}

func readTokenFrom(r io.Reader, name string) (string, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxTokenFileBytes+1))
	if err != nil {
		return "", fmt.Errorf("--token-file: reading %s: %w", name, err)
	}
	if len(data) > maxTokenFileBytes {
		return "", fmt.Errorf("--token-file: %s is larger than %d bytes; it should hold only the token", name, maxTokenFileBytes)
	}
	tok := strings.TrimSpace(string(data))
	if tok == "" {
		return "", fmt.Errorf("--token-file: %s is empty", name)
	}
	return tok, nil
}

func noteMasked(tok string) {
	maskMu.Lock()
	defer maskMu.Unlock()
	for _, t := range maskFiles {
		if t == tok {
			return
		}
	}
	maskFiles = append(maskFiles, tok)
}

// cloudCreds is what a call to qooq Cloud authenticates with.
type cloudCreds struct {
	addr, token, account string
	// fromEnv: the token was handed in (QOOQ_CONTROL_TOKEN or --token-file)
	// rather than a stored login, which changes what an error should tell the
	// reader to do. fromFile says which of the two.
	fromEnv, fromFile bool
}

// errNoAccount is what is left when nothing names the account: no flag, no
// QOOQ_ACCOUNT, and the server could not say (an old server without
// GET /apis/v1/token, a login-session token, or an empty answer). A rejected
// token or an unreachable server is reported as itself, not as this.
var errNoAccount = errors.New("an API token is given but no account is named: set " + envAccount +
	"=<account slug> or pass --account (this server could not name the token's account)")

// accountCache remembers the account a server named for a token, so one
// process (an MCP session, a deploy that resolves twice) asks once.
var accountCache sync.Map

// resolveCloudCtx picks the credentials for qooq Cloud: QOOQ_CONTROL_TOKEN when
// set, else the login stored for the address. The account is flagAccount,
// else QOOQ_ACCOUNT with the env token, else the one the server names for the
// token (GET /apis/v1/token), or the account signed in with for a stored
// login. QOOQ_ACCOUNT belongs to the env token only: applied to a
// stored login too, `auth status` (which shows the login's account) and the
// calls themselves could name two different accounts.
func resolveCloudCtx(ctx context.Context, flagAddr, flagAccount string) (cloudCreds, error) {
	addr := controlAddr(flagAddr)
	acct := strings.TrimSpace(flagAccount)
	tok, fromFile := envToken(), false
	if tokenFile != "" {
		t, err := readTokenFile(tokenFile)
		if err != nil {
			return cloudCreds{}, err
		}
		tok, fromFile = t, true
	}
	if tok != "" {
		if acct == "" {
			acct = strings.TrimSpace(os.Getenv(envAccount))
		}
		if acct == "" {
			// The token knows its own account on a current server.
			key := addr + "\x00" + tok
			if v, ok := accountCache.Load(key); ok {
				acct = v.(string)
			} else {
				cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				info, err := controlclient.New(addr, controlclient.WithToken(tok), controlclient.WithUserAgent(cliUserAgent())).Token(cctx)
				cancel()
				switch code := controlclient.StatusCode(err); {
				case err == nil:
					acct = strings.TrimSpace(info.Account)
					if acct != "" {
						accountCache.Store(key, acct)
					}
				case code == http.StatusUnauthorized:
					return cloudCreds{}, explainCloud(err, cloudCreds{addr: addr, token: tok, fromEnv: true, fromFile: fromFile})
				case code == http.StatusBadRequest || code == http.StatusNotFound:
					// A login-session token or an old server: cannot say.
				default:
					return cloudCreds{}, maskToken(err)
				}
			}
		}
		if acct == "" {
			return cloudCreds{}, errNoAccount
		}
		return cloudCreds{addr: addr, token: tok, account: acct, fromEnv: true, fromFile: fromFile}, nil
	}
	login, ok, err := loadLogin(addr)
	if err != nil {
		return cloudCreds{}, err
	}
	if !ok || login.Token == "" {
		return cloudCreds{}, notSignedIn(addr)
	}
	if acct == "" {
		acct = login.Account
	}
	return cloudCreds{addr: addr, token: login.Token, account: acct}, nil
}

// String never shows the token, so a cloudCreds printed by mistake (%v, a
// log line) does not leak it. Looks unused; it is the guard, and
// TestCloudCredsNeverPrintTheToken fails if it goes.
func (c cloudCreds) String() string {
	from := "stored login"
	switch {
	case c.fromFile:
		from = "--token-file"
	case c.fromEnv:
		from = envControlToken
	}
	return fmt.Sprintf("qooq Cloud %s, account %s, token from %s (***)", c.addr, c.account, from)
}

// GoString covers %#v, which would otherwise print the fields.
func (c cloudCreds) GoString() string { return c.String() }

// cloudEnvVars are the qooq Cloud credentials in the environment. They are
// for this CLI's own calls, and are taken out of the environment of anything
// it starts: the daemons (whose process runtime runs repository code), git
// (which runs hooks and fsmonitor commands from a repository's config), and
// the MCP server's local tool subprocesses.
var cloudEnvVars = []string{envControlToken, envAccount}

// withoutCloudEnv is env minus cloudEnvVars.
func withoutCloudEnv(env []string) []string {
	out := make([]string, 0, len(env))
next:
	for _, kv := range env {
		for _, k := range cloudEnvVars {
			if strings.HasPrefix(kv, k+"=") {
				continue next
			}
		}
		out = append(out, kv)
	}
	return out
}

// tokenName is how an error calls the token in use.
func tokenName(c cloudCreds) string {
	if c.fromFile {
		return "the token from --token-file"
	}
	return envControlToken
}

func (c cloudCreds) client() *controlclient.Client {
	return controlclient.New(c.addr, controlclient.WithToken(c.token), controlclient.WithUserAgent(cliUserAgent()))
}

// maskToken replaces QOOQ_CONTROL_TOKEN, and any token read from --token-file, wherever it appears in err's text.
// Nothing is known to echo it; this is so that nothing can. A value shorter
// than minMaskLen is no issued token, and masking it would garble ordinary
// words ("tok" inside "token").
func maskToken(err error) error {
	if err == nil {
		return nil
	}
	maskMu.Lock()
	toks := append([]string{envToken()}, maskFiles...)
	maskMu.Unlock()
	text, changed := err.Error(), false
	for _, tok := range toks {
		if len(tok) >= minMaskLen && strings.Contains(text, tok) {
			text, changed = strings.ReplaceAll(text, tok, "***"), true
		}
	}
	if !changed {
		return err
	}
	return errors.New(text)
}

const minMaskLen = 8

// tokenForbiddenText words a scoped token's refusal for a person. ok is false
// when the body is not one, or lacks what the wording needs: the caller then
// falls back to the server's sentence as before.
func tokenForbiddenText(api *controlclient.APIError) (string, bool) {
	if api.StatusCode != http.StatusForbidden || api.Code != "token_forbidden" {
		return "", false
	}
	// The server knows best what it refused; its own sentence wins.
	if d := cleanField(api.Detail, 300); d != "" {
		return d + " (token_forbidden)", true
	}
	action, target := cleanField(api.Action, 80), cleanField(api.Target, 120)
	switch api.Missing {
	case "action":
		if action == "" {
			return "", false
		}
		s := "this token isn't allowed to " + action
		if target != "" {
			s += " on " + target
		}
		return s + ": ask an account admin for a token that includes " + action + " (token_forbidden)", true
	case "creator":
		// The token still lists the action; the person who made it lost it.
		if action == "" {
			return "", false
		}
		s := "this token was created by someone who can no longer " + action
		if target != "" {
			s += " on " + target
		}
		return s + ": ask for a new token (token_forbidden)", true
	case "scope":
		if target == "" {
			return "", false
		}
		return target + " is outside this token's scope: ask an account admin for a token whose scope includes " + target + " (token_forbidden)", true
	}
	return "", false
}

// cleanField keeps a server-supplied value from writing control characters
// (C0, DEL, C1) or bidi overrides to the terminal or an agent, and bounds its
// length in runes. max <= 0 means no bound.
func cleanField(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r < 0x20 || r == 0x7f, r >= 0x80 && r <= 0x9f,
			r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	if r := []rune(s); max > 0 && len(r) > max {
		s = string(r[:max]) + "…"
	}
	return s
}

// namedProjectPath matches a route about one project, where a 404 may mean the
// project is outside the token's scope rather than absent.
var namedProjectPath = regexp.MustCompile(`/projects/[^/?]+`)

const scopeHint = "not found — or outside this token's scope"

// explainCloud turns a qooq Cloud error into the next step. Shared by the CLI
// (projectOpts.explain) and the MCP tools.
func explainCloud(err error, creds cloudCreds) error {
	if err == nil {
		return nil
	}
	if controlclient.StatusCode(err) == http.StatusUnauthorized {
		if creds.fromEnv {
			return fmt.Errorf("%s is not accepted by %s (expired, revoked, or for another server): create a new API token in the console", tokenName(creds), creds.addr)
		}
		return fmt.Errorf("the stored token for %s is not accepted (expired or revoked): run `qooq auth login --control-addr %s`", creds.addr, creds.addr)
	}
	var api *controlclient.APIError
	if !errors.As(err, &api) {
		return maskToken(err)
	}
	if api.StatusCode == http.StatusForbidden && api.Code == "user_required" {
		return errors.New("only a signed-in person can do this, in the console; no token can (user_required)")
	}
	if s, ok := tokenForbiddenText(api); ok {
		// A stored login's token was chosen at sign-in, so the next step is
		// signing in again with more; a console token is an admin's to reissue.
		if !creds.fromEnv {
			if h := loginForbiddenHint(api, creds.account); h != "" {
				s += "\n" + h
			}
		}
		return maskToken(errors.New(s))
	}
	hint := ""
	if api.StatusCode == http.StatusNotFound && namedProjectPath.MatchString(api.Path) {
		hint = " (" + scopeHint + ")"
	}
	// The server's sentence, without the route in front of it: "control PUT
	// /apis/v1/accounts/…/source: some_code: … (4xx)" buried the one
	// part a person (or an agent) acts on. The code stays, at the end, for
	// anything matching on it.
	if m := cleanField(api.Message, 2000); m != "" {
		msg, code := m, ""
		if i := strings.Index(msg, ": "); i > 0 && !strings.Contains(msg[:i], " ") {
			code, msg = msg[:i], msg[i+2:]
		}
		if code != "" {
			return maskToken(fmt.Errorf("%s (%s)%s", msg, code, hint))
		}
		return maskToken(errors.New(msg + hint))
	}
	if hint != "" {
		return maskToken(fmt.Errorf("%w%s", err, hint))
	}
	return maskToken(err)
}
