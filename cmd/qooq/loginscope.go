package main

import (
	"fmt"
	"io"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/qooqapp/qooq/pkg/controlclient"
)

// What a browser sign-in asks qooq Cloud for. The server validates the same
// rules; checking here first means a typo is refused before a browser opens,
// not after somebody has picked a provider.

const (
	defaultLoginPreset = "deployer"
	defaultLoginDays   = 90
	maxLoginDays       = 365
)

// loginRequest is the permission half of `qooq auth login`.
type loginRequest struct {
	preset  string   // viewer|deployer|admin, or "" (then actions, or the default)
	actions []string // with preset == ""
	scopes  []string
	days    int  // 1..365 when !never
	never   bool // --expires-in never
	asked   bool // any permission flag was given
}

var (
	reAction   = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$`)
	reScopeSeg = regexp.MustCompile(`^(\*|[a-z0-9]([a-z0-9-]*[a-z0-9])?)$`)
)

// parseLoginRequest checks the flags as given. Empty values and empty list
// items are refused, never replaced by a default: a default applies only to a
// flag that was left out.
func parseLoginRequest(preset string, presetSet bool, actions string, actionsSet bool, scopes []string, expires string, expiresSet bool) (loginRequest, error) {
	r := loginRequest{asked: presetSet || actionsSet || len(scopes) > 0 || expiresSet}
	if presetSet && actionsSet {
		return r, fmt.Errorf("--preset and --actions cannot be used together: a preset is a list of actions")
	}
	if presetSet {
		switch preset {
		case "viewer", "deployer", "admin":
			r.preset = preset
		default:
			return r, fmt.Errorf("--preset must be viewer, deployer or admin (got %q)", preset)
		}
	}
	if actionsSet {
		seen := map[string]bool{}
		for _, a := range strings.Split(actions, ",") {
			a = strings.TrimSpace(a)
			if a == "" {
				return r, fmt.Errorf("--actions has an empty item: list action names separated by commas, e.g. project.read,project.deploy")
			}
			if !reAction.MatchString(a) {
				return r, fmt.Errorf("--actions: %q is not an action name (they look like project.deploy)", a)
			}
			if !seen[a] {
				seen[a] = true
				r.actions = append(r.actions, a)
			}
		}
	}
	seen := map[string]bool{}
	for _, flag := range scopes {
		for _, s := range strings.Split(flag, ",") {
			s = strings.TrimSpace(s)
			if err := checkScope(s); err != nil {
				return r, err
			}
			if !seen[s] {
				seen[s] = true
				r.scopes = append(r.scopes, s)
			}
		}
	}
	if expiresSet {
		switch {
		case expires == "never":
			r.never = true
		case strings.HasSuffix(expires, "d"):
			n, err := strconv.Atoi(strings.TrimSuffix(expires, "d"))
			if err != nil || n < 1 || n > maxLoginDays || strings.HasPrefix(expires, "+") || strings.HasPrefix(expires, "0") {
				return r, fmt.Errorf("--expires-in must be 1d to %dd, or never (got %q)", maxLoginDays, expires)
			}
			r.days = n
		default:
			return r, fmt.Errorf("--expires-in must be a number of days like 30d (1d to %dd), or never (got %q)", maxLoginDays, expires)
		}
	} else {
		r.days = defaultLoginDays
	}
	return r, nil
}

func checkScope(s string) error {
	bad := fmt.Errorf("--scope %q is not a scope: use account, namespace:<ns> or project:<ns>/<name> (* stands for a whole part)", s)
	switch {
	case s == "account":
		return nil
	case strings.HasPrefix(s, "namespace:"):
		if !reScopeSeg.MatchString(strings.TrimPrefix(s, "namespace:")) {
			return bad
		}
		return nil
	case strings.HasPrefix(s, "project:"):
		ns, name, ok := strings.Cut(strings.TrimPrefix(s, "project:"), "/")
		if !ok || !reScopeSeg.MatchString(ns) || !reScopeSeg.MatchString(name) {
			return bad
		}
		return nil
	}
	return bad
}

// query adds the request to the start URL's parameters. Nothing is sent for a
// flag that was left out, so the server's defaults decide.
func (r loginRequest) query(q url.Values) {
	if r.preset != "" {
		q.Set("preset", r.preset)
	}
	if len(r.actions) > 0 {
		q.Set("actions", strings.Join(r.actions, ","))
	}
	for _, s := range r.scopes {
		q.Add("scope", s)
	}
	if r.never {
		q.Set("expires_in_days", "never")
	} else if r.days != defaultLoginDays {
		q.Set("expires_in_days", strconv.Itoa(r.days))
	}
}

// mismatch says how the issued token differs from what was asked for, or ""
// when it does not. A server from before scoped sign-ins ignores every
// parameter and mints an admin token that never expires, so what comes back
// is checked rather than trusted.
func (r loginRequest) mismatch(out *controlclient.CLITokenResponse, now time.Time) string {
	if out.Actions == nil {
		return "it issued an admin token that never expires; this server does not support scoped sign-ins"
	}
	issued := cleanField(out.Preset, 40)
	if issued == "" {
		issued = "a custom token"
	}
	if len(r.actions) > 0 {
		if !sameSet(r.actions, out.Actions) {
			return "it issued " + issued + " with actions " + joinClean(out.Actions)
		}
	} else {
		want := r.preset
		if want == "" {
			want = defaultLoginPreset
		}
		if out.Preset != want {
			return "it issued " + issued + ", not " + want
		}
	}
	wantScopes := r.scopes
	if len(wantScopes) == 0 {
		wantScopes = []string{"account"}
	}
	if !sameSet(wantScopes, out.Scopes) {
		return "it issued a token scoped to " + joinClean(out.Scopes) + ", not " + strings.Join(wantScopes, ", ")
	}
	switch {
	case r.never && out.ExpiresAt != nil:
		return "it issued a token that expires " + out.ExpiresAt.UTC().Format("2006-01-02") + ", not one that never expires"
	case !r.never && out.ExpiresAt == nil:
		return "it issued a token that never expires"
	case !r.never:
		want := now.Add(time.Duration(r.days) * 24 * time.Hour)
		if d := out.ExpiresAt.Sub(want); d > 24*time.Hour || d < -24*time.Hour {
			return "it issued a token that expires " + out.ExpiresAt.UTC().Format("2006-01-02") + ", not in " + strconv.Itoa(r.days) + " days"
		}
	}
	return ""
}

func sameSet(a, b []string) bool {
	x := map[string]bool{}
	for _, v := range a {
		x[v] = true
	}
	y := map[string]bool{}
	for _, v := range b {
		y[v] = true
	}
	if len(x) != len(y) {
		return false
	}
	for v := range x {
		if !y[v] {
			return false
		}
	}
	return true
}

func joinClean(v []string) string {
	if len(v) == 0 {
		return "(none)"
	}
	out := make([]string, 0, len(v))
	for _, s := range v {
		out = append(out, cleanField(s, 80))
	}
	return strings.Join(out, ", ")
}

// actionGroups are the terminal's words for the delegable actions, in the
// order they are printed. A group is listed under "can" only when the token
// holds all of it; a group held in part lists its actions one by one.
var actionGroups = []struct {
	label   string
	actions []string
}{
	{"deploy", []string{"project.deploy"}},
	{"roll back", []string{"project.rollback"}},
	{"stop/start", []string{"project.stop", "project.start"}},
	{"pause/resume", []string{"project.pause", "project.resume"}},
	{"create services", []string{"project.create"}},
	{"create namespaces", []string{"namespace.create"}},
	{"change branch", []string{"project.branch.write"}},
	{"set inputs", []string{"project.inputs.write"}},
	{"view status", []string{"account.read", "namespace.read", "project.list", "project.read"}},
	{"view logs", []string{"project.logs.read", "project.buildlog.read"}},
	{"view usage", []string{"usage.read"}},
	{"see GitHub App installations", []string{"installation.read"}},
	{"remove services", []string{"project.delete"}},
	{"delete service data", []string{"project.service.delete"}},
}

// holdsEveryAdminAction reports whether actions add up to full permissions,
// whatever the preset is called (a custom --actions list can).
func holdsEveryAdminAction(actions []string) bool {
	have := map[string]bool{}
	for _, a := range actions {
		have[a] = true
	}
	for _, g := range actionGroups {
		for _, a := range g.actions {
			if !have[a] {
				return false
			}
		}
	}
	return true
}

// presetActions are the presets' contents, used to suggest the smallest one
// that covers a refused action. GET /apis/v1/permissions is the authority;
// this only picks wording.
var presetActions = map[string][]string{
	"viewer": {"account.read", "usage.read", "namespace.read", "project.list", "project.read",
		"project.logs.read", "project.buildlog.read"},
	"deployer": {"account.read", "usage.read", "namespace.read", "project.list", "project.read",
		"project.logs.read", "project.buildlog.read", "namespace.create", "project.create",
		"project.deploy", "project.rollback", "project.stop", "project.start", "project.pause",
		"project.resume", "project.branch.write", "project.inputs.write"},
}

// smallestPreset is the least preset holding action: admin for anything the
// two smaller presets lack.
func smallestPreset(action string) string {
	for _, p := range []string{"viewer", "deployer"} {
		for _, a := range presetActions[p] {
			if a == action {
				return p
			}
		}
	}
	return "admin"
}

// canCannot splits the delegable actions into what the token can and cannot
// do. can is the effective set (what can succeed under the token's scopes)
// when the server sent one.
func canCannot(out *controlclient.CLITokenResponse) (can, cannot []string) {
	have := map[string]bool{}
	src := out.EffectiveActions
	if src == nil {
		src = out.Actions
	}
	for _, a := range src {
		have[a] = true
	}
	known := map[string]bool{}
	for _, g := range actionGroups {
		n := 0
		for _, a := range g.actions {
			known[a] = true
			if have[a] {
				n++
			}
		}
		switch n {
		case len(g.actions):
			can = append(can, g.label)
		case 0:
			cannot = append(cannot, g.label)
		default:
			for _, a := range g.actions {
				if have[a] {
					can = append(can, a)
				} else {
					cannot = append(cannot, a)
				}
			}
		}
	}
	// An action this CLI has no words for yet is still the token's.
	var extra []string
	for a := range have {
		if !known[a] {
			extra = append(extra, cleanField(a, 80))
		}
	}
	sort.Strings(extra)
	can = append(can, extra...)
	cannot = append(cannot, "manage members or tokens")
	return can, cannot
}

// printLoginSummary describes the issued token from the response, not from
// what was asked for.
func printLoginSummary(w io.Writer, out *controlclient.CLITokenResponse, now time.Time) {
	fmt.Fprintf(w, "signed in as %s -> account %s\n", cleanField(out.User, 80), cleanField(out.Account, 80))
	name := cleanField(out.Name, 80)
	if p := cleanField(out.Preset, 40); p != "" {
		if name == "" {
			name = p
		} else {
			name += " (" + p + ")"
		}
	}
	if name != "" {
		fmt.Fprintf(w, "token    %s\n", name)
	}
	if out.Actions == nil {
		return
	}
	fmt.Fprintf(w, "scope    %s\n", joinClean(out.Scopes))
	can, cannot := canCannot(out)
	if len(can) == 0 {
		can = []string{"nothing"}
	}
	fmt.Fprintf(w, "can      %s\n", strings.Join(can, ", "))
	fmt.Fprintf(w, "cannot   %s\n", strings.Join(cannot, ", "))
	fmt.Fprintf(w, "expires  %s\n", expiryText(out.ExpiresAt, now))
}

func expiryText(at *time.Time, now time.Time) string {
	if at == nil {
		return "never"
	}
	days := int(at.Sub(now).Round(24*time.Hour) / (24 * time.Hour))
	return fmt.Sprintf("%s (in %d days)", at.UTC().Format("2006-01-02"), days)
}

// loginForbiddenHint is the next step for a stored login's token that was
// refused: sign in again with what the refusal names. "" when there is none
// to give.
func loginForbiddenHint(api *controlclient.APIError, account string) string {
	switch api.Missing {
	case "action":
		a := cleanField(api.Action, 80)
		if a == "" {
			return ""
		}
		return "or sign in again with more: qooq auth login --preset " + smallestPreset(a)
	case "scope":
		t := cleanField(api.Target, 120)
		switch {
		case t == "":
			return ""
		case strings.Contains(t, "/"):
			return "or sign in again with more: qooq auth login --scope 'project:" + t + "' (or a wider --scope)"
		case t == account:
			return "or sign in again with more: qooq auth login --scope account"
		default:
			return "or sign in again with more: qooq auth login --scope namespace:" + t
		}
	case "creator":
		return "or sign in again: qooq auth login"
	}
	return ""
}
