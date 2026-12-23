package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/qooqapp/qooq/pkg/controlclient"
)

// Signing in to qooq Cloud.
//
// The people this is for do not necessarily have a git host account or any
// interest in copying a token out of a web page, so the default is the flow
// every other developer CLI uses: a browser opens, they click the provider they
// already use, and the terminal says who they are.
//
// This is the only group of commands that talks to qooq Cloud. qooqd and
// the watcher know nothing about accounts, so none of the rest needs it — and
// running qooq on your own machine never involves signing in at all.

// defaultControlAddr matches the rest of the CLI's defaults, which all point at
// a server on this machine. qooq Cloud is invitation-only for now, so it is
// named in help (cloudAddr) rather than made the default.
const defaultControlAddr = "http://127.0.0.1:8080"

// cloudAddr is the hosted qooq Cloud, named in help so nobody has to guess it.
const cloudAddr = "https://console.qooqapp.com"

// controlAddrHelp describes the --control-addr/--addr flags. It names qooq
// Cloud first: the development default is still the default, but a newcomer
// reading help should not take a localhost address for the place to sign in.
const controlAddrHelp = "qooq Cloud address, normally " + cloudAddr + " (default: $QOOQ_CONTROL_ADDR, else " + cloudAddr + " when $QOOQ_CONTROL_TOKEN is set, else where you last signed in, else a local development server at " + defaultControlAddr + ")"

// signInHint is the sign-in command to suggest for addr. Nobody who has never
// signed in means the development default: the hint then names qooq Cloud,
// where a newcomer actually wants to go.
func signInHint(addr string) (where, command string) {
	if addr == defaultControlAddr {
		return "qooq Cloud", "qooq auth login --control-addr " + cloudAddr
	}
	return addr, "qooq auth login --control-addr " + addr
}

// oldCloudAddr is where qooq Cloud lived before it moved to its own host. That
// address now only redirects, so a login stored under it, or the address given
// in a flag or environment variable, is taken as cloudAddr: nobody has to sign
// in again because the server moved.
const oldCloudAddr = "https://qooqapp.com"

// movedAddr returns cloudAddr for any spelling of oldCloudAddr, and addr
// unchanged otherwise.
func movedAddr(addr string) string {
	if k := rawControlKey(addr); k == oldCloudAddr || k == "https://www.qooqapp.com" {
		return cloudAddr
	}
	return addr
}

// loginTimeout bounds how long the listener waits. Long enough to create an
// account with a provider on the way through, short enough that an abandoned
// login does not leave a port open all afternoon.
const loginTimeout = 5 * time.Minute

func authCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "auth", Short: "Sign in to qooq Cloud"}

	var addr, account string
	var withToken bool
	var preset, actions, expiresIn string
	var scopes []string

	login := &cobra.Command{
		Use:   "login",
		Short: "Sign in through your browser",
		Long: "Opens a page where you pick Google, GitHub or whichever provider\n" +
			"qooq Cloud offers, and stores the token it issues.\n\n" +
			"The token gets the least it needs unless you ask for more: with no\n" +
			"flags it is deployer over the whole account for 90 days, which can\n" +
			"deploy, roll back, stop and start, but not remove a service.\n" +
			"  qooq auth login --preset admin                  full permissions\n" +
			"  qooq auth login --scope 'project:prod/*' --expires-in 30d\n\n" +
			"On a machine with no browser — a server over SSH, a container —\n" +
			"use --with-token and paste a token from the console instead.\n\n" +
			"An agent or a CI job need not sign in at all: set QOOQ_CONTROL_TOKEN\n" +
			"to a token from the console and QOOQ_ACCOUNT to its account. It takes\n" +
			"precedence over any stored login, is never written to disk, and points\n" +
			"commands at " + cloudAddr + " unless QOOQ_CONTROL_ADDR says otherwise.\n\n" +
			"qooq Cloud is at " + cloudAddr + ":\n" +
			"  qooq auth login --control-addr " + cloudAddr + "\n" +
			"Later commands use the address you last signed in to.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			f := cmd.Flags()
			req, err := parseLoginRequest(preset, f.Changed("preset"), actions, f.Changed("actions"),
				scopes, expiresIn, f.Changed("expires-in"))
			if err != nil {
				return err
			}
			if withToken {
				if req.asked {
					return fmt.Errorf("--preset, --actions, --scope and --expires-in choose what a browser sign-in issues; a pasted token (--with-token) already is whatever it is")
				}
				return loginWithToken(cmd.Context(), storedControlAddr(addr), account)
			}
			return loginViaBrowser(cmd.Context(), storedControlAddr(addr), account, req)
		},
	}
	login.Flags().StringVar(&addr, "control-addr", "", strings.ReplaceAll(controlAddrHelp, " when $QOOQ_CONTROL_TOKEN is set", " never from $QOOQ_CONTROL_TOKEN here"))
	login.Flags().StringVar(&account, "account", "", "account to issue the token for (default: your personal account)")
	login.Flags().BoolVar(&withToken, "with-token", false, "read a token from stdin instead of opening a browser (needs --account)")
	login.Flags().StringVar(&preset, "preset", "", "what the token may do: viewer, deployer or admin (default deployer)")
	login.Flags().StringVar(&actions, "actions", "", "exact actions instead of a preset, comma-separated (e.g. project.read,project.deploy)")
	login.Flags().StringArrayVar(&scopes, "scope", nil, "where it may do it: account, namespace:<ns> or project:<ns>/<name>, * for a whole part (repeatable; default account)")
	login.Flags().StringVar(&expiresIn, "expires-in", "", "how long it lasts: 1d to 365d, or never (default 90d)")
	cmd.AddCommand(login)

	status := &cobra.Command{
		Use:   "status",
		Short: "Show who this machine is signed in as",
		Long: "Shows the stored login for the qooq Cloud address, or, when\n" +
			"QOOQ_CONTROL_TOKEN is set, that it is in use (never its value).",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if explicitToken() {
				return envAuthStatus(cmd.Context(), cmd.OutOrStdout(), addr, account)
			}
			return authStatus(cmd.Context(), controlAddr(addr))
		},
	}
	status.Flags().StringVar(&addr, "control-addr", "", "qooq Cloud address")
	status.Flags().StringVar(&tokenFile, "token-file", "", "qooq Cloud API token read from this file (\"-\" = stdin; mode 600); wins over QOOQ_CONTROL_TOKEN")
	status.Flags().StringVar(&account, "account", "", "with QOOQ_CONTROL_TOKEN: the token's account (default: $QOOQ_ACCOUNT)")
	cmd.AddCommand(status)

	logout := &cobra.Command{
		Use:   "logout",
		Short: "Forget the stored token",
		Long: "Removes the token from this machine. It stays valid until it is\n" +
			"revoked on the console's API token page — this is not a revocation.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return authLogout(storedControlAddr(addr))
		},
	}
	logout.Flags().StringVar(&addr, "control-addr", "", "qooq Cloud address")
	cmd.AddCommand(logout)

	return cmd
}

// controlAddr is the address for commands that use an explicit token when one
// is given: such a token comes from the console, so it is for qooq Cloud, not
// for the development default or wherever this machine last signed in.
func controlAddr(flag string) string { return resolveControlAddr(flag, explicitToken()) }

// storedControlAddr is the address for login and logout, which deal with the
// stored sign-in: an explicit token does not move them to qooq Cloud.
func storedControlAddr(flag string) string { return resolveControlAddr(flag, false) }

func resolveControlAddr(flag string, explicit bool) string {
	if flag != "" {
		return movedAddr(strings.TrimRight(flag, "/"))
	}
	if e := os.Getenv("QOOQ_CONTROL_ADDR"); e != "" {
		return movedAddr(strings.TrimRight(e, "/"))
	}
	if explicit {
		return cloudAddr
	}
	// Where you last signed in: having signed in with --control-addr, nobody
	// expects the next command to go back to the development default.
	if store, err := loadStore(); err == nil {
		if a, ok := lastLoginAddr(store); ok {
			return a
		}
	}
	return defaultControlAddr
}

// lastLoginAddr is the address of the most recent sign-in in store.
func lastLoginAddr(store authStore) (string, bool) {
	var addr string
	var at time.Time
	for k, l := range store.Logins {
		if addr == "" || l.SignedInAt.After(at) || (l.SignedInAt.Equal(at) && k < addr) {
			addr, at = k, l.SignedInAt
		}
	}
	return strings.TrimRight(addr, "/"), addr != ""
}

// --- the browser flow ---

func loginViaBrowser(ctx context.Context, addr, account string, req loginRequest) error {
	verifier, err := randomSecret()
	if err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	// Listen before opening the browser: the page's links already name this
	// port, so a listener that fails to come up afterwards would send somebody
	// through a sign-in that had nowhere to land.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("cannot listen on localhost for the sign-in to come back to: %w", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	q := url.Values{}
	q.Set("port", strconv.Itoa(port))
	q.Set("challenge", challenge)
	if account != "" {
		q.Set("account", account)
	}
	req.query(q)
	startURL := addr + "/auth/cli/start?" + q.Encode()

	client := controlclient.New(addr, controlclient.WithUserAgent(cliUserAgent()))
	// Unbuffered, with gone: a handler either hands its result to a waiting
	// caller or learns that nobody is waiting any more. A token exchanged
	// after the caller gave up (Ctrl-C, timeout, a refusal that arrived
	// first) is revoked, not left live with nobody holding it.
	results := make(chan callbackResult)
	gone := make(chan struct{})
	var claimed atomic.Bool
	var inflight sync.WaitGroup
	srv := newCallbackServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		res := callbackResult{code: r.URL.Query().Get("code"), refused: r.URL.Query().Get("error")}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch {
		case res.refused != "" && !claimed.CompareAndSwap(false, true):
			// A sign-in is already being completed: a refusal now (any
			// page can request this URL) does not get to end it.
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(browserPage("已經在登入中", "回到終端機看結果。")))
			return
		case res.refused != "":
			w.WriteHeader(http.StatusForbidden)
			title, note := refusalPage(res.refused, addr)
			_, _ = w.Write([]byte(browserPage(title, note)))
		case res.code == "":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(browserPage("登入沒有完成", "回到終端機再試一次。")))
			return
		case !claimed.CompareAndSwap(false, true):
			// A reload of the tab: the code is spent, and the first request
			// already did the exchange.
			_, _ = w.Write([]byte(browserPage("已經登入", "可以關掉這一頁，回到終端機。")))
			return
		default:
			inflight.Add(1)
			defer inflight.Done()
			// Exchange before answering, so the tab can end on qooq Cloud's
			// page describing this token. The check against what was asked
			// for happens here too: a token about to be revoked gets no
			// details page.
			ectx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			res.out, res.err = client.ExchangeCLIToken(ectx, res.code, verifier)
			cancel()
			if res.err == nil && (res.out.Actions != nil || req.asked) {
				res.mismatch = req.mismatch(res.out, time.Now())
			}
			switch {
			case res.err != nil:
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(browserPage("登入被拒絕", "原因寫在終端機裡。")))
			case res.mismatch != "":
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(browserPage("登入沒有完成", "qooq Cloud 發的權限跟要求的不一樣，原因寫在終端機裡。")))
			case res.out.TokenID != "":
				http.Redirect(w, r, addr+"/auth/cli/done?token="+url.QueryEscape(res.out.TokenID), http.StatusFound)
			default:
				_, _ = w.Write([]byte(browserPage("已經登入", "可以關掉這一頁，回到終端機。")))
			}
		}
		select {
		case results <- res:
		case <-gone:
			if res.err == nil && res.out != nil {
				_ = revokeIssued(addr, res.out, "")
			}
		}
	}))
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	// Runs before the shutdown above. An exchange still in flight is waited
	// for, so that the process does not exit before its token is revoked.
	defer func() {
		close(gone)
		finished := make(chan struct{})
		go func() { inflight.Wait(); close(finished) }()
		select {
		case <-finished:
		case <-time.After(40 * time.Second):
		}
	}()

	fmt.Fprintf(os.Stderr, "在瀏覽器裡完成登入：\n  %s\n\n", startURL)
	if err := openBrowserFn(startURL); err != nil {
		fmt.Fprintln(os.Stderr, "（開不了瀏覽器，請自己複製上面的網址）")
	}

	// Ctrl-C has to work: this waits for minutes, and a command that cannot be
	// interrupted is one people kill with -9 and then wonder about the port.
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	var res callbackResult
	select {
	case res = <-results:
	case <-time.After(loginTimeout):
		return fmt.Errorf("timed out after %s waiting for the browser", loginTimeout)
	case <-ctx.Done():
		return fmt.Errorf("cancelled")
	}
	if res.refused != "" {
		if res.refused == "permissions_exceed_role" {
			return exceedRoleError(account)
		}
		return refusalError(res.refused, addr)
	}
	if res.err != nil {
		var api *controlclient.APIError
		if errors.As(res.err, &api) && api.Code == "permissions_exceed_role" {
			return exceedRoleError(account)
		}
		return res.err
	}
	out := res.out
	if res.mismatch != "" {
		return revokeIssued(addr, out, fmt.Sprintf("qooq Cloud at %s did not honour the requested permissions (%s)", addr, res.mismatch))
	}
	if out.Actions == nil {
		// Nothing was asked for and the server is from before scoped
		// sign-ins: the token is almost certainly admin and never expires.
		fmt.Fprintf(os.Stderr, "warning: qooq Cloud at %s issued a FULL-PERMISSION token that never expires "+
			"(this server does not support scoped logins yet). Do not give it to an AI agent. "+
			"Recommended: revoke it (%s on %s/#tokens) and sign in again once the server is upgraded.\n",
			addr, tokenLabel(out), addr)
		if stdinIsTerminal() {
			fmt.Fprint(os.Stderr, "keep this token? [y/N] ")
			answer, _ := bufio.NewReader(loginStdin).ReadString('\n')
			if a := strings.ToLower(strings.TrimSpace(answer)); a != "y" && a != "yes" {
				return revokeIssued(addr, out, "not signed in: the full-permission token was not kept")
			}
		}
	}
	if err := saveLogin(addr, storedLogin{
		Token: out.Token, Account: out.Account, User: out.User, SignedInAt: time.Now().UTC(),
	}); err != nil {
		return err
	}

	printLoginSummary(os.Stdout, out, time.Now())
	fmt.Printf("token stored in %s\n", mustAuthPath())
	switch {
	case out.Actions == nil:
	case out.Preset == "admin" || holdsEveryAdminAction(out.Actions):
		fmt.Fprintln(os.Stderr, "warning: this token has full permissions, including deleting services and data. "+
			"Do not give it to an AI agent; for an agent use --preset deployer --scope …")
	case !req.asked:
		fmt.Fprintln(os.Stderr, "note: no permissions requested, so this is the least-privilege default "+
			"(deployer, whole account, 90 days). Use --preset admin for full permissions.")
	}
	return nil
}

// newCallbackServer is the loopback server the browser sign-in redirects to.
// ReadHeaderTimeout is the only bound that is safe here: any local process can
// connect to the port and send nothing, which would otherwise hold a connection
// open for as long as the sign-in runs. There is deliberately no write or total
// timeout: the handler spends up to 30s exchanging the code before it answers.
func newCallbackServer(h http.Handler) *http.Server {
	return &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
}

// revokeIssued revokes a token that is not going to be kept, and returns why,
// along with whether the revocation worked. A token nobody holds is still a
// live credential until it is revoked.
func revokeIssued(addr string, out *controlclient.CLITokenResponse, why string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := controlclient.New(addr, controlclient.WithToken(out.Token), controlclient.WithUserAgent(cliUserAgent())).RevokeToken(ctx)
	if err == nil {
		return fmt.Errorf("%s. The token was revoked", why)
	}
	return fmt.Errorf("%s. It could not be revoked automatically: revoke %s on %s/#tokens now", why, tokenLabel(out), addr)
}

func tokenLabel(out *controlclient.CLITokenResponse) string {
	if n := cleanField(out.Name, 80); n != "" {
		return strconv.Quote(n)
	}
	return "the newest token"
}

func exceedRoleError(account string) error {
	where := "this account"
	if account != "" {
		where = cleanField(account, 80)
	}
	return fmt.Errorf("you cannot give this token more than your own role in %s allows. "+
		"Request less (e.g. --preset viewer or --preset deployer), or ask an admin to change your role", where)
}

// loginWithToken is the escape hatch for a machine with no browser.
//
// The account has to be named: a token knows which account it belongs to, but
// there is no route that will tell its holder, and storing one unverified would
// mean the first real command is where the mistake surfaces.
func loginWithToken(ctx context.Context, addr, account string) error {
	if account == "" {
		return fmt.Errorf("--with-token needs --account: say which account the token belongs to")
	}
	fmt.Fprint(os.Stderr, "貼上 token（console 的 API token 頁面可以產生），然後按 Enter：\n")
	var token string
	if _, err := fmt.Fscanln(os.Stdin, &token); err != nil {
		return fmt.Errorf("no token read from stdin: %w", err)
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return fmt.Errorf("no token read from stdin")
	}

	client := controlclient.New(addr, controlclient.WithToken(token), controlclient.WithUserAgent(cliUserAgent()))
	acc, err := client.Account(ctx, account)
	if err != nil {
		return fmt.Errorf("that token does not work for account %q: %w", account, err)
	}
	if err := saveLogin(addr, storedLogin{Token: token, Account: acc.Slug, SignedInAt: time.Now().UTC()}); err != nil {
		return err
	}
	fmt.Printf("token accepted for account %s\n", acc.Slug)
	return nil
}

func authStatus(ctx context.Context, addr string) error {
	login, ok, err := loadLogin(addr)
	if err != nil {
		return err
	}
	if !ok {
		where, command := signInHint(addr)
		fmt.Printf("not signed in to %s\n", where)
		fmt.Println("run: " + command)
		return nil
	}

	client := controlclient.New(addr, controlclient.WithToken(login.Token), controlclient.WithUserAgent(cliUserAgent()))
	acc, err := client.Account(ctx, login.Account)
	if err != nil {
		// Say which it is. "Signed in" next to a token qooq Cloud has
		// revoked is worse than saying nothing.
		if code := controlclient.StatusCode(err); code == http.StatusUnauthorized || code == http.StatusForbidden {
			fmt.Printf("%s: the stored token is no longer accepted (account %s)\n", addr, login.Account)
			fmt.Println("run: qooq auth login")
			return nil
		}
		return err
	}

	name := acc.DisplayName
	if name == "" {
		name = acc.Slug
	}
	fmt.Printf("%s\n", addr)
	fmt.Printf("  account  %s (%s, %s)\n", acc.Slug, name, acc.Kind)
	if login.User != "" {
		fmt.Printf("  signed in as %s\n", login.User)
	}
	fmt.Printf("  since    %s\n", login.SignedInAt.Local().Format(time.RFC3339))
	// Token details when the server has them; a failure leaves the block out.
	if info, err := client.Token(ctx); err == nil {
		printTokenInfo(os.Stdout, info)
	}
	return nil
}

// envAuthStatus reports QOOQ_CONTROL_TOKEN: that it is in use and whether it
// works for the account, never the token itself.
func envAuthStatus(ctx context.Context, w io.Writer, flagAddr, flagAccount string) error {
	// Resolved before anything is printed: a missing account is an error
	// with nothing on stdout, not a half status a script would parse.
	creds, err := resolveCloudCtx(ctx, flagAddr, flagAccount)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "%s\n", creds.addr)
	if creds.fromFile {
		fmt.Fprintf(w, "  using    token from file (--token-file; it takes precedence over any stored login)\n")
	} else {
		fmt.Fprintf(w, "  using    %s (it takes precedence over any stored login)\n", envControlToken)
	}
	acc, err := creds.client().Account(ctx, creds.account)
	if err != nil {
		var api *controlclient.APIError
		code := controlclient.StatusCode(err)
		if errors.As(err, &api) && code == http.StatusForbidden && api.Code == "token_forbidden" {
			// A scoped token without account.read: ask the token endpoint,
			// which any valid token may call. Only a 401 means not accepted.
			info, terr := creds.client().Token(ctx)
			if terr == nil {
				fmt.Fprintf(w, "  account  %s (this token cannot read account details)\n", cleanField(creds.account, 80))
				printTokenInfo(w, info)
				return nil
			}
			if controlclient.StatusCode(terr) != http.StatusUnauthorized {
				return maskToken(terr)
			}
			code = http.StatusUnauthorized
		}
		if code == http.StatusUnauthorized || code == http.StatusForbidden {
			fmt.Fprintf(w, "  %s is not accepted for account %s (expired, revoked, or for another account or server)\n", tokenName(creds), creds.account)
			return nil
		}
		return maskToken(err)
	}
	name := acc.DisplayName
	if name == "" {
		name = acc.Slug
	}
	fmt.Fprintf(w, "  account  %s (%s, %s)\n", acc.Slug, name, acc.Kind)
	// What the token may do. An old server (404), a login session (400
	// token_required) or any other failure just leaves the block out.
	if info, err := creds.client().Token(ctx); err == nil {
		printTokenInfo(w, info)
	}
	return nil
}

func printTokenInfo(w io.Writer, info *controlclient.TokenInfo) {
	join := func(v []string) string {
		out := make([]string, 0, len(v))
		for _, x := range v {
			out = append(out, cleanField(x, 80))
		}
		return strings.Join(out, ", ")
	}
	if info.Name != "" {
		fmt.Fprintf(w, "  token    %s\n", cleanField(info.Name, 80))
	}
	if info.Preset != "" {
		fmt.Fprintf(w, "  preset   %s\n", cleanField(info.Preset, 80))
	}
	if len(info.Scopes) > 0 {
		fmt.Fprintf(w, "  scopes   %s\n", join(info.Scopes))
	}
	if len(info.EffectiveActions) > 0 {
		fmt.Fprintf(w, "  actions  %s\n", join(info.EffectiveActions))
	}
	if info.Preset != "" {
		fmt.Fprintf(w, "  expires  %s\n", expiryText(info.ExpiresAt, time.Now()))
	}
}

func authLogout(addr string) error {
	store, err := loadStore()
	if err != nil {
		return err
	}
	// Every spelling, not just this one: leaving one behind means the next
	// command is signed in again as somebody.
	key := controlKey(addr)
	removed := 0
	for k := range store.Logins {
		if controlKey(k) == key {
			delete(store.Logins, k)
			removed++
		}
	}
	// logout has no --token-file, so the environment is the only explicit
	// token it can be told about.
	envNote := func() {
		if envToken() != "" {
			fmt.Printf("note: %s is set in this environment and still in effect; unset it to stop using it\n", envControlToken)
		}
	}
	if removed == 0 {
		fmt.Printf("not signed in to %s\n", addr)
		envNote()
		return nil
	}
	if err := saveStore(store); err != nil {
		return err
	}
	fmt.Printf("forgot the token for %s\n", addr)
	fmt.Println("it is still valid until you revoke it on the console's API token page")
	envNote()
	return nil
}

// --- where the token lives ---

// storedLogin is one qooq Cloud server's credential.
type storedLogin struct {
	Token      string    `json:"token"`
	Account    string    `json:"account"`
	User       string    `json:"user,omitempty"`
	SignedInAt time.Time `json:"signed_in_at"`
}

// authStore is keyed by qooq Cloud address.
//
// A map rather than one record because signing in somewhere else must not
// silently drop the credential for the first — somebody with a local development server
// and qooq Cloud would otherwise be re-authenticating every
// time they switch.
type authStore struct {
	Logins map[string]storedLogin `json:"logins"`
}

func authPath() (string, error) {
	home, err := qooqHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "auth.json"), nil
}

func mustAuthPath() string {
	p, err := authPath()
	if err != nil {
		return "~/.qooq/auth.json"
	}
	return p
}

func loadStore() (authStore, error) {
	store := authStore{Logins: map[string]storedLogin{}}
	path, err := authPath()
	if err != nil {
		return store, err
	}
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return store, nil
	}
	if err != nil {
		return store, err
	}
	if err := json.Unmarshal(raw, &store); err != nil {
		return store, fmt.Errorf("%s is not readable as JSON; move it aside and sign in again: %w", path, err)
	}
	if store.Logins == nil {
		store.Logins = map[string]storedLogin{}
	}
	if migrateMovedLogins(&store) {
		// Best effort: if the file cannot be rewritten, the move is simply
		// applied again on the next read.
		_ = saveStore(store)
	}
	return store, nil
}

// migrateMovedLogins re-keys a login stored under the old qooq Cloud address
// to cloudAddr, keeping the token. When both exist, the most recent sign-in
// wins. It reports whether store changed.
func migrateMovedLogins(store *authStore) bool {
	changed := false
	for k, l := range store.Logins {
		if movedAddr(k) != cloudAddr || rawControlKey(k) == cloudAddr {
			continue
		}
		delete(store.Logins, k)
		changed = true
		if cur, ok := store.Logins[cloudAddr]; ok && cur.SignedInAt.After(l.SignedInAt) {
			continue
		}
		store.Logins[cloudAddr] = l
	}
	return changed
}

func saveStore(store authStore) error {
	path, err := authPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(store, "", "  ")
	if err != nil {
		return err
	}
	// 0600, and written through a temporary file: a token half-written over an
	// old one leaves a file that is neither credential.
	// The temporary name is unique per call, so two logins at once cannot
	// write into each other's file.
	return writeSecretBytes(path, append(raw, '\n'))
}

func saveLogin(addr string, l storedLogin) error {
	store, err := loadStore()
	if err != nil {
		return err
	}
	key := controlKey(addr)
	// Drop the other spellings rather than leave them behind: a stale
	// credential for the same qooq Cloud server is one a later lookup can still
	// choose.
	for k := range store.Logins {
		if k != key && controlKey(k) == key {
			delete(store.Logins, k)
		}
	}
	store.Logins[key] = l
	return saveStore(store)
}

func loadLogin(addr string) (storedLogin, bool, error) {
	store, err := loadStore()
	if err != nil {
		return storedLogin{}, false, err
	}
	l, ok := findLogin(store, addr)
	return l, ok, nil
}

// findLogin accepts any spelling, including the one an older qooq wrote when it
// stored the address exactly as typed.
//
// The most recent sign-in wins. A file can hold two spellings of one control
// plane -- every file written before this did -- and ranging a map would return
// whichever Go picked, so the credential would work on some runs and not on
// others.
func findLogin(store authStore, addr string) (storedLogin, bool) {
	key := controlKey(addr)
	var best storedLogin
	found := false
	for k, l := range store.Logins {
		if controlKey(k) != key {
			continue
		}
		if !found || l.SignedInAt.After(best.SignedInAt) {
			best, found = l, true
		}
	}
	return best, found
}

// --- small helpers ---

// cliUserAgent is what qooq Cloud names the token after.
func cliUserAgent() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		return "qooq-cli/" + version
	}
	// Strip the mDNS suffix a Mac reports, which is noise in a token list.
	host = strings.TrimSuffix(host, ".local")
	return "qooq-cli/" + version + " (" + host + ")"
}

func randomSecret() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("read random: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// openBrowser is best effort. The URL is printed first either way, so a failure
// here costs a copy and paste rather than the login.
func openBrowser(url string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", url).Start()
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
	default:
		return exec.Command("xdg-open", url).Start()
	}
}

// callbackResult is what the browser brought back: a code to exchange, or the
// identifier of the reason qooq Cloud would not issue one.
type callbackResult struct {
	code    string
	refused string

	// Filled in by the handler, which does the exchange.
	out      *controlclient.CLITokenResponse
	err      error
	mismatch string
}

// Seams for tests: the browser, and the terminal asked whether to keep a
// full-permission token.
var (
	openBrowserFn             = openBrowser
	loginStdin      io.Reader = os.Stdin
	stdinIsTerminal           = func() bool {
		fi, err := os.Stdin.Stat()
		return err == nil && fi.Mode()&os.ModeCharDevice != 0
	}
)

// refusalPage is the browser tab's wording for a refusal. The identifier comes
// from a redirect anyone can forge, so it only selects wording written here and
// is never itself put on the page.
func refusalPage(refused, addr string) (title, note string) {
	if refused == "access_code_required" {
		console := html.EscapeString(strings.TrimRight(addr, "/") + "/")
		return "帳號還沒啟用",
			`先到 <a style="color:#8ab4f8" href="` + console + `">qooq console</a> 輸入收到的推薦碼，` +
				`再回終端機重新執行 <code>qooq auth login</code>。`
	}
	if refused == "invalid_permissions" {
		return "登入被拒絕", "要求的權限不正確，原因寫在終端機裡。"
	}
	return "登入被拒絕", "原因寫在終端機裡。"
}

// refusalError is the terminal's wording for the same refusal.
func refusalError(refused, addr string) error {
	if refused == "access_code_required" {
		return fmt.Errorf("this account has not been activated yet: open %s/, redeem your early-access code, then run `qooq auth login` again",
			strings.TrimRight(addr, "/"))
	}
	switch refused {
	case "invalid_permissions":
		return fmt.Errorf("qooq Cloud rejected the requested permissions. Check --preset (viewer, deployer, admin), --actions, " +
			"--scope (account, namespace:<ns>, project:<ns>/<name>) and --expires-in (1d-365d or never)")
	case "permissions_exceed_role":
		return exceedRoleError("")
	}
	return fmt.Errorf("qooq Cloud refused this sign-in (%s)", sanitizeRefusal(refused))
}

// sanitizeRefusal keeps a forged identifier from writing control characters to
// the terminal.
func sanitizeRefusal(s string) string {
	if len(s) > 64 {
		s = s[:64]
	}
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			return r
		}
		return '?'
	}, s)
}

func browserPage(title, note string) string {
	return `<!doctype html><html lang="zh-Hant"><head><meta charset="utf-8">` +
		`<title>qooq</title><style>` +
		`body{margin:0;min-height:100vh;display:flex;align-items:center;justify-content:center;` +
		`background:#15171a;color:#e8eaed;font:16px/1.6 -apple-system,BlinkMacSystemFont,"Segoe UI",sans-serif}` +
		`div{text-align:center}h1{font-size:20px;margin:0 0 6px}p{color:#9aa0a6;font-size:14px;margin:0}` +
		`</style></head><body><div><h1>` + title + `</h1><p>` + note + `</p></div></body></html>`
}

// controlKey is how one qooq Cloud server is identified in the token store.
//
// Deliberately not the address the CLI dials. That address stays exactly as it
// was typed, because somebody writing localhost may mean an /etc/hosts entry or
// the name on a certificate, and rewriting it would change which server is
// contacted. The key answers a different question -- *which* qooq Cloud server is
// this -- and there http://localhost:8080 and http://127.0.0.1:8080 are one
// answer. Keying on the spelling is what let a successful sign-in sit next to
// "the stored token is not accepted": two entries, one machine.
//
// Narrow on purpose: scheme and host case, the default port, a trailing slash,
// and the loopback spellings. Merging two qooq Cloud servers' credentials is a
// worse failure than leaving one machine's spellings apart, so anything short
// of certain stays apart -- including names under .localhost, which can be two
// different servers told apart by the Host header.
func controlKey(addr string) string {
	return rawControlKey(movedAddr(addr))
}

// rawControlKey is controlKey without folding the old qooq Cloud address into
// the new one.
func rawControlKey(addr string) string {
	raw := strings.TrimRight(addr, "/")
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()

	if ip := net.ParseIP(host); (ip != nil && ip.IsLoopback()) || host == "localhost" {
		host = "localhost"
	}
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	switch {
	case port != "":
		host = net.JoinHostPort(host, port)
	case strings.Contains(host, ":"):
		host = "[" + host + "]" // a bare IPv6 literal
	}
	// The path is kept, and kept case sensitive: a qooq Cloud server can live under
	// a prefix behind a shared proxy.
	return scheme + "://" + host + strings.TrimRight(u.Path, "/")
}
