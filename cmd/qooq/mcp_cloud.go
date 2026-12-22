package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/qooqapp/qooq/pkg/controlclient"
)

// The qooq Cloud tools. Unlike the local ones they run in-process: they are
// what an agent with QOOQ_CONTROL_TOKEN in its environment calls, and the
// credential check, the error wording and the fake-server tests all want the
// control-plane client directly. Nothing here writes to os.Stdout — every
// line goes to the buffer handed back as the tool result.

var accountProp = prop("string", "qooq Cloud account slug (default: $QOOQ_ACCOUNT when QOOQ_CONTROL_TOKEN is set, else the account signed in with `qooq auth login`)")

// noCloudCredentials is the tool error when neither QOOQ_CONTROL_TOKEN nor a
// stored login is there.
func noCloudCredentials(err error) string {
	return "no qooq Cloud credentials: set QOOQ_CONTROL_TOKEN (an API token from the console) and QOOQ_ACCOUNT " +
		"in the agent's environment (or register the server with `qooq mcp install --cloud-token-file PATH`), or run `qooq auth login` on this machine (" + maskToken(err).Error() + ")"
}

// cloudSession resolves the credentials for one call. msg is the tool error
// to return when they are missing.
func cloudSession(ctx context.Context, a mcpArgs) (creds cloudCreds, msg string, ok bool) {
	creds, err := resolveCloudCtx(ctx, "", a.str("account"))
	if err != nil {
		// An env or file token that fails (not accepted, unreachable, no
		// account) says so itself; "no credentials" would misdescribe it.
		if explicitToken() {
			return creds, maskToken(err).Error(), false
		}
		return creds, noCloudCredentials(err), false
	}
	return creds, "", true
}

func mcpCloudTools() []mcpTool {
	return []mcpTool{
		{
			Name: "qooq_cloud_deploy",
			Description: "Deploy a project directory to qooq Cloud (the same as `qooq deploy --cloud`): the directory is packed and uploaded — no git needed — " +
				"then built and deployed; waits for the result and returns the public URL. The service is created on the first deploy and updated after. " +
				".env files are never uploaded. Needs QOOQ_CONTROL_TOKEN and QOOQ_ACCOUNT in the environment, or a `qooq auth login`.",
			InputSchema: schema([]string{"path"}, map[string]any{
				"path":      prop("string", "absolute path of the project directory"),
				"name":      prop("string", "service name (default: qooq.yaml's app, else the directory name)"),
				"namespace": nsProp,
				"force":     prop("boolean", "rebuild even if the content is identical to what is deployed"),
				"account":   accountProp,
			}),
			run:       cloudDeployTool,
			timeout:   20 * time.Minute,
			exclusive: true,
		},
		{
			Name:        "qooq_cloud_list",
			Description: "List the services on qooq Cloud with their status, revision and URLs.",
			InputSchema: schema(nil, map[string]any{
				"namespace": prop("string", "only this namespace (default: all)"),
				"account":   accountProp,
			}),
			run: func(ctx context.Context, a mcpArgs) (string, bool) {
				creds, msg, ok := cloudSession(ctx, a)
				if !ok {
					return msg, true
				}
				ps, err := creds.client().ListProjects(ctx, creds.account)
				if err != nil {
					return explainCloud(err, creds).Error(), true
				}
				if ns := a.str("namespace"); ns != "" {
					ps = filterNS(ps, ns)
				}
				if len(ps) == 0 {
					return "no services", false
				}
				sortProjects(ps)
				var b bytes.Buffer
				if err := writeTable(&b, ps); err != nil {
					return err.Error(), true
				}
				return b.String(), false
			},
		},
		{
			Name: "qooq_cloud_status",
			Description: "Details of one service on qooq Cloud: URLs, last build status and error, running revision, " +
				"and inputs it is still missing.",
			InputSchema: schema([]string{"name"}, map[string]any{
				"name":      prop("string", "service name, as shown by qooq_cloud_list"),
				"namespace": prop("string", "namespace (needed only when the name exists in several)"),
				"account":   accountProp,
			}),
			run: func(ctx context.Context, a mcpArgs) (string, bool) {
				_, p, msg, ok := cloudProject(ctx, a)
				if !ok {
					return msg, true
				}
				var b bytes.Buffer
				if err := writeDetail(&b, p); err != nil {
					return err.Error(), true
				}
				return b.String(), false
			},
		},
		{
			Name:        "qooq_cloud_logs",
			Description: "The recent output (stdout and stderr) of a service running on qooq Cloud. Use it when it is deployed but misbehaves or keeps restarting.",
			InputSchema: schema([]string{"name"}, map[string]any{
				"name":      prop("string", "service name, as shown by qooq_cloud_list"),
				"namespace": prop("string", "namespace (needed only when the name exists in several)"),
				"tail":      prop("integer", "how many lines from the end (default 200)"),
				"account":   accountProp,
			}),
			run: func(ctx context.Context, a mcpArgs) (string, bool) {
				creds, p, msg, ok := cloudProject(ctx, a)
				if !ok {
					return msg, true
				}
				tail := 200
				if t, ok := a["tail"].(float64); ok && t > 0 {
					tail = int(t)
				}
				rc, err := creds.client().AppLogs(ctx, creds.account, p.Namespace, p.Name, tail, false)
				if err != nil {
					if controlclient.StatusCode(err) == http.StatusTooManyRequests {
						return "too many log streams are open for this account; close another and try again", true
					}
					return explainCloud(err, creds).Error(), true
				}
				defer rc.Close()
				raw, err := io.ReadAll(io.LimitReader(rc, 4<<20))
				text := string(raw)
				if len(text) > maxToolOutput {
					text = "[…earlier output cut…]\n" + text[len(text)-maxToolOutput:]
				}
				if err != nil {
					return text + "\n(" + maskToken(err).Error() + ")", true
				}
				if text == "" {
					text = "(no output yet)"
				}
				return text, false
			},
		},
	}
}

// cloudProject resolves the credentials and the named project.
func cloudProject(ctx context.Context, a mcpArgs) (cloudCreds, controlclient.Project, string, bool) {
	name, err := a.need("name")
	if err != nil {
		return cloudCreds{}, controlclient.Project{}, err.Error(), false
	}
	creds, msg, ok := cloudSession(ctx, a)
	if !ok {
		return creds, controlclient.Project{}, msg, false
	}
	ps, err := creds.client().ListProjects(ctx, creds.account)
	if err != nil {
		return creds, controlclient.Project{}, explainCloud(err, creds).Error(), false
	}
	p, err := pickProject(ps, a.str("namespace"), name)
	if err != nil {
		return creds, controlclient.Project{}, err.Error(), false
	}
	return creds, p, "", true
}

// uploadableDir resolves dir (symlinks included) and refuses the directories
// an agent must never upload by mistake: the filesystem root, the home
// directory and everything above it, and the dot-directories directly in
// home (~/.ssh, ~/.aws, ~/.config…), where credentials live. The upload's own
// exclusions (.env files, .gitignore, .qooqignore) still apply on top.
func uploadableDir(dir string) (string, error) {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("%s: %w", dir, err)
	}
	if st, err := os.Stat(real); err != nil || !st.IsDir() {
		return "", fmt.Errorf("%s is not a directory", dir)
	}
	real = filepath.Clean(real)
	if filepath.Dir(real) == real {
		return "", fmt.Errorf("refusing to upload %s: it is the root of the filesystem; pass the project's own directory", dir)
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return real, nil
	}
	if h, err := filepath.EvalSymlinks(home); err == nil {
		home = h
	}
	home = filepath.Clean(home)
	if rel, err := filepath.Rel(real, home); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("refusing to upload %s: it is your home directory or contains it; pass the project's own directory", dir)
	}
	if filepath.Dir(real) == home && strings.HasPrefix(filepath.Base(real), ".") {
		return "", fmt.Errorf("refusing to upload %s: dot-directories in your home directory hold credentials and settings, not projects", dir)
	}
	return real, nil
}

// cloudDeployTool is `qooq deploy --cloud` run in-process, its stdout and
// stderr both collected into the result.
func cloudDeployTool(ctx context.Context, a mcpArgs) (string, bool) {
	dir, err := a.need("path")
	if err != nil {
		return err.Error(), true
	}
	if !filepath.IsAbs(dir) {
		return fmt.Sprintf("path must be absolute, got %q", dir), true
	}
	dir, err = uploadableDir(dir)
	if err != nil {
		return err.Error(), true
	}
	// Checked first, so a missing credential is one clear sentence rather
	// than whatever the packing step would have said before reaching it.
	if _, msg, ok := cloudSession(ctx, a); !ok {
		return msg, true
	}
	ns := a.str("namespace")
	if ns == "" {
		ns = "default"
	}
	o := &projectOpts{account: a.str("account"), output: "table"}
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetContext(ctx)
	err = runDeploy(cmd, o, dir, a.str("name"), ns, a.boolean("force"), false, 15*time.Minute)
	text := out.String()
	if len(text) > maxToolOutput {
		text = "[…earlier output cut…]\n" + text[len(text)-maxToolOutput:]
	}
	if err != nil {
		return text + maskToken(err).Error(), true
	}
	return text, false
}
