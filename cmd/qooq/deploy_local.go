package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/qooqapp/qooq/pkg/client"
	"github.com/qooqapp/qooq/pkg/watcherclient"
)

// The local half of `qooq deploy`: the same packing as the cloud path, sent
// to this machine's qooq-watcher as an upload target (deploy_mode "upload",
// PUT /v1/targets/{name}/source). No git, no account — the case of somebody
// who just wants the directory in front of them running.

// localTargetName is the watcher target an upload of name/ns lives under:
// the bare name in the default namespace (what `qooq watch ls` shows for a
// project deployed the git way, too), "<ns>_<name>" elsewhere, because target
// names are global and two namespaces may both have an "api".
func localTargetName(name, ns string) string {
	if client.NormalizeNamespace(ns) == client.DefaultNamespace {
		return name
	}
	return ns + "_" + name
}

func runLocalDeploy(cmd *cobra.Command, dir, flagName, ns string, force, noWait bool, timeout time.Duration, output string) error {
	if output != "table" && output != "json" {
		return fmt.Errorf("--output must be table or json, got %q", output)
	}
	mode, warning := deployOutputMode(cmd)
	ui := newDeployUI(cmd.ErrOrStderr(), mode)
	if warning != "" && ui.tty {
		// Only on a terminal: piped output stays exactly what it was.
		ui.warning(warning)
	}
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	name, err := deployName(dir, flagName)
	if err != nil {
		return err
	}
	ns = client.NormalizeNamespace(ns)
	tn := localTargetName(name, ns)
	wc := newWatcherClient()
	ui.header(tn)

	t, err := wc.GetTarget(cmd.Context(), tn)
	switch {
	case err == nil:
		if t.DeployMode != "upload" {
			src := t.RepoURL
			if src == "" {
				src = t.ImageRef
			}
			return fmt.Errorf("%s already exists and deploys from %s (%s mode), so a directory cannot be uploaded to it: push to that repository instead, or pick another name with --name", tn, orDash(src), t.DeployMode)
		}
	case watcherclient.StatusCode(err) == http.StatusNotFound:
		t = nil
	default:
		return explainLocal(err)
	}

	set, err := listFiles(dir)
	if err != nil {
		return err
	}
	if len(set.EnvSkipped) > 0 {
		ui.envSkipped(fmt.Sprintf("not uploading %d env file(s): %s — store them with `qooq secret import` and reference ${secret.NAME} in qooq.yaml (or declare inputs: and use `qooq watch set-input %s`)",
			len(set.EnvSkipped), strings.Join(set.EnvSkipped, ", "), tn))
	}
	if len(set.SecretSkipped) > 0 {
		ui.envSkipped(fmt.Sprintf("not uploading %d secret file(s): %s — keys and credentials do not belong in an upload; to send one anyway, put the directory in a git repository where it is not ignored",
			len(set.SecretSkipped), strings.Join(set.SecretSkipped, ", ")))
	}
	if len(set.SecretWarned) > 0 {
		ui.envSkipped(fmt.Sprintf("warning: uploading %d file(s) that look like secrets: %s — add them to .gitignore or .qooqignore to leave them out",
			len(set.SecretWarned), strings.Join(set.SecretWarned, ", ")))
	}
	if len(set.Files) == 0 {
		return errors.New("nothing to upload: the directory has no files once .gitignore, .qooqignore and the secret-file rules are applied")
	}
	if err := checkBeforePacking(dir, set.Files); err != nil {
		return err
	}
	pk, err := pack(dir, set.Files)
	if err != nil {
		return err
	}
	defer os.Remove(pk.Path)
	ui.packed(pk.Count, humanSize(pk.Compressed))
	if pk.Compressed > uploadLimit {
		return errors.New(pk.tooLargeMessage())
	}

	// Created only once the archive is known to be acceptable: a target that
	// exists but never got a source would sit in `watch ls` as "never" for no
	// reason anyone could see.
	if t == nil {
		// PublishDetectedPorts: with no qooq.yaml the watcher guesses the
		// port, and normally keeps a guessed port off the host — publishing is
		// the operator's call for a repo it merely picked up. Here the operator
		// is the person who just ran `qooq deploy`, and a deploy that answers
		// "running, no URL" is not what they asked for.
		req := watcherclient.CreateTargetRequest{Name: tn, DeployMode: "upload", ComponentName: name, PublishDetectedPorts: true}
		if ns != client.DefaultNamespace {
			spec, err := json.Marshal(map[string]string{"namespace": ns})
			if err != nil {
				return err
			}
			req.DeploySpec = spec
		}
		if t, err = wc.CreateTarget(cmd.Context(), req); err != nil {
			return explainLocal(err)
		}
		ui.created(tn)
	}

	f, err := os.Open(pk.Path)
	if err != nil {
		return err
	}
	defer f.Close()
	ui.uploading(tn)
	res, err := wc.UploadSource(cmd.Context(), tn, f, force)
	if err != nil {
		return explainLocal(err)
	}

	if !res.BuildQueued {
		cur, err := wc.GetTarget(cmd.Context(), tn)
		if err != nil {
			return explainLocal(err)
		}
		ui.unchanged(unchangedNote(res.Revision, cur.LastCommit, cur.LastBuildError, cur.LastBuildAt), cur.Endpoints)
		return ui.result(cmd.OutOrStdout(), output, cur)
	}
	ui.uploaded(shortCommit(res.Revision))
	if noWait {
		if output == "json" {
			return writeJSON(cmd.OutOrStdout(), res)
		}
		return nil
	}
	return waitLocal(cmd, wc, tn, res.BuildGeneration, t.LastBuildAt, timeout, output, ui, dir)
}

// waitLocal polls until a build newer than the upload's baseline finishes,
// then reports. Same rule as the cloud path (newBuildDone): a status alone
// proves nothing, because until the sweep picks the upload up the target
// still describes the previous build in every field.
func waitLocal(cmd *cobra.Command, wc *watcherclient.Client, tn string, baseGen uint64, baseAt *time.Time, timeout time.Duration, output string, ui *deployUI, dir string) error {
	parent := cmd.Context()
	if ui.tty {
		// Ctrl-C during the wait ends it through the defer below, so the
		// spinner line is cleared instead of left half-drawn. Piped, the
		// default (die on the signal) is kept, as it always was.
		var stop context.CancelFunc
		parent, stop = signal.NotifyContext(parent, os.Interrupt)
		defer stop()
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	// Whatever ends the wait, the spinner line goes before anything else is
	// printed (main prints the returned error after this).
	defer ui.stopSpinner()
	last := ""
	for {
		cur, err := wc.GetTarget(ctx, tn)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			if watcherclient.StatusCode(err) == 0 && isConnectionLost(err) {
				// It answered the upload a moment ago, so "qooq is not
				// running, start it" would be wrong: it stopped mid-deploy.
				return fmt.Errorf("qooq-watcher stopped answering during the deploy (it took the upload, then went away), which usually means it crashed: see %s, and check free disk space; then start it again with `qooq up`", watcherLogPath())
			}
			return explainLocal(err)
		}
		done := localBuildDone(baseGen, baseAt, cur)
		if s := shownStatus(cur.LastBuildStatus, cur.BuildGeneration, baseGen, done); s != last {
			last = s
			ui.status(last)
		}
		if done {
			ui.dir = dir
			return finishLocal(cmd, wc, cur, output, ui)
		}
		select {
		case <-ctx.Done():
		case <-time.After(pollEvery):
			continue
		}
		break
	}
	if ui.tty && parent.Err() != nil && cmd.Context().Err() == nil {
		return errInterrupted
	}
	return fmt.Errorf("timed out after %s waiting for %s: no finished new build observed (last seen status %q) — see `qooq watch get %s`", timeout, tn, last, tn)
}

func localBuildDone(baseGen uint64, baseAt *time.Time, cur *watcherclient.TargetResponse) bool {
	switch cur.LastBuildStatus {
	case statusBuilding, statusNever, "":
		return false
	}
	if cur.BuildGeneration > baseGen {
		return true
	}
	return cur.LastBuildAt != nil && (baseAt == nil || cur.LastBuildAt.After(*baseAt))
}

func finishLocal(cmd *cobra.Command, wc *watcherclient.Client, t *watcherclient.TargetResponse, output string, ui *deployUI) error {
	if ui == nil {
		ui = newDeployUI(cmd.ErrOrStderr(), outputSimple)
	}
	notRunning := t.ComponentPhase == "Failed" || t.ComponentPhase == "Exited"
	switch {
	case t.LastBuildStatus == statusSuccess && notRunning:
		ui.builtNotRunning(t.ComponentPhase)
	case t.LastBuildStatus == statusSuccess:
		ui.builtOK(t.ComponentName)
	}
	_ = ui.result(cmd.OutOrStdout(), output, t)
	switch t.LastBuildStatus {
	case statusSuccess:
		if len(t.Endpoints) == 0 {
			ui.deployed("deployed: no URL (the app publishes no port)", t.Name, false)
		} else {
			ui.deployed("deployed: "+strings.Join(t.Endpoints, ", "), t.Name, true)
		}
		if text, err := wc.BuildLog(cmd.Context(), t.Name); err == nil {
			ui.buildWarnings(text)
		}
		if notRunning {
			return fmt.Errorf("the build succeeded but the app is %s%s — its output: `qooq watch logs %s`", t.ComponentPhase, suffix(": ", t.ComponentError), t.Name)
		}
		return nil
	case statusNeedsInput:
		if len(t.MissingInputs) == 0 {
			ui.waiting("waiting for another component")
			// Not a missing value: it waits for another component to be
			// deployed. The watcher's message names which; telling the user
			// to set an input here sends them after a value nobody asked for.
			return fmt.Errorf("waiting: %s. It deploys on its own once that is up", orDash(t.LastBuildError))
		}
		ui.waiting("needs input")
		return fmt.Errorf("needs input: qooq.yaml declares values that have no answer yet (%s). Supply them with `qooq watch set-input %s %s=<value>`; that redeploys",
			strings.Join(t.MissingInputs, ", "), t.Name, t.MissingInputs[0])
	default:
		if crashed, _ := newVersionCrashed(t); crashed {
			return finishCrashedNewVersion(cmd, wc, t, ui)
		}
		if t.LastBuildStatus == statusFailed {
			ui.failedRow("build failed", "Build", "failed after "+ui.buildTime())
		} else {
			ui.failedRow("deploy "+t.LastBuildStatus, "Deploy", t.LastBuildStatus+" after "+ui.buildTime())
		}
		msg, _, _ := strings.Cut(orDash(t.LastBuildError), "\n")
		ui.failure("deploy " + t.LastBuildStatus + ": " + msg)
		if engineUnreachable(t.LastBuildError) {
			// "Is the docker daemon running?" is docker's question; the answer
			// — and what to type — depends on the machine, and `qooq up`
			// already knows how to say it.
			cli := containerCLI()
			if cli == "" {
				cli = "docker"
			}
			return engineDownError(cli, hostOS, t.LastBuildError)
		}
		if text, err := wc.BuildLog(cmd.Context(), t.Name); err == nil && strings.TrimSpace(text) != "" {
			ui.buildWarnings(text)
			ui.tail("--- last lines of the build output ---", tailLines(text, 30))
			return fmt.Errorf("deploy of %s %s — full build output: `qooq watch build-log %s`", t.Name, t.LastBuildStatus, t.Name)
		}
		// No build output to point at: it failed before building (the
		// manifest, a missing value) or the build never started. Sending the
		// person to `build-log` here got "has not been built yet" back.
		return fmt.Errorf("deploy of %s %s — details: `qooq watch get %s`%s", t.Name, t.LastBuildStatus, t.Name, daemonLogsHint())
	}
}

// buildWarningPrefix starts a line qooqd puts at the top of a build's output
// for the person deploying (the low-disk warning). The build log keeps only
// its tail for display, so these lines are picked out and shown on their own.
const buildWarningPrefix = "qooq: warning: "

func (u *deployUI) buildWarnings(buildLog string) {
	for _, l := range buildWarnings(buildLog) {
		u.warning(l)
	}
}

func buildWarnings(buildLog string) []string {
	// Only the leading lines: the builder's own output below is the
	// project's, and a line of it that happens to look like this is not ours.
	var ws []string
	for _, l := range strings.Split(buildLog, "\n") {
		if !strings.HasPrefix(l, buildWarningPrefix) {
			break
		}
		ws = append(ws, strings.TrimPrefix(l, buildWarningPrefix))
	}
	return ws
}

// crashLogMarker is what the watcher puts between its one-line reason and the
// output it captured from the crashed new version (newversion.go crashLogTail),
// before rolling back replaces that container.
const crashLogMarker = "\n--- last output of the new version ---\n"

// newVersionCrashed reports a deploy whose build succeeded but whose new
// version did not start. The watcher has no structured field for it (the
// failed status and LastBuildError are all it records), so this reads the
// sentence verifyOrRollBackPlan writes. previousServing says that sentence's
// "the previous version (...) was put back and is running" variant, in which
// the running app and its URLs are the old version's.
func newVersionCrashed(t *watcherclient.TargetResponse) (crashed, previousServing bool) {
	msg, _, _ := strings.Cut(t.LastBuildError, crashLogMarker)
	if !strings.HasPrefix(msg, "the new version (") || !strings.Contains(msg, " did not start: ") {
		return false, false
	}
	return true, strings.Contains(msg, "was put back and is running")
}

// finishCrashedNewVersion reports a new version that built fine and then
// crashed on start. The build log is not shown: it is of a build that worked.
func finishCrashedNewVersion(cmd *cobra.Command, wc *watcherclient.Client, t *watcherclient.TargetResponse, ui *deployUI) error {
	_, previousServing := newVersionCrashed(t)
	msg, logs, _ := strings.Cut(t.LastBuildError, crashLogMarker)
	if ui.tty && ui.detailed {
		ui.stopSpinner()
		ui.step("ok", "", "", "Built", ui.buildTime())
	}
	ui.failedRow("built, but the new version crashed on start", "Started", "crashed on start")
	if previousServing {
		ui.failure("deploy failed: built fine, but the new version crashed on start; the previous version is still serving")
	} else {
		ui.failure("deploy failed: built fine, but the new version crashed on start")
	}
	ui.detail(msg)
	logs = strings.TrimSpace(logs)
	if logs == "" && !previousServing {
		// Nothing was rolled back, so the running container is the crashed one.
		if rc, err := wc.AppLogs(cmd.Context(), t.Name, 30, false); err == nil {
			b, _ := io.ReadAll(io.LimitReader(rc, 64<<10))
			_ = rc.Close()
			logs = strings.TrimSpace(string(b))
		}
	}
	if logs != "" {
		ui.tail("--- last lines of the new version's output ---", tailLines(logs, 30))
	}
	return fmt.Errorf("deploy of %s failed: the new version crashed on start — its output: `qooq watch get %s` (watch logs shows the previous version, which is the one running)", t.Name, t.Name)
}

// engineUnreachable reports a deploy that failed because qooqd could not reach
// the container engine (stopped, or not allowed to use its socket).
func engineUnreachable(msg string) bool {
	m := strings.ToLower(msg)
	return strings.Contains(m, "container runtime is not available") ||
		strings.Contains(m, "cannot connect to the docker daemon") ||
		strings.Contains(m, "permission denied while trying to connect to the docker")
}

// isConnectionLost reports a request that reached no watcher at all.
func isConnectionLost(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "connection refused") || strings.Contains(msg, "connection reset") || strings.Contains(msg, "EOF")
}

// watcherLogPath is where `qooq up` has the watcher write its log.
func watcherLogPath() string {
	home, err := qooqHome()
	if err != nil {
		return "the qooq-watcher log"
	}
	return filepath.Join(home, "qooq-watcher.log")
}

// daemonLogsHint names where the local daemons write their logs, for the
// failures whose reason is only there.
func daemonLogsHint() string {
	home, err := qooqHome()
	if err != nil {
		return ""
	}
	return fmt.Sprintf(", and the daemon logs in %s", filepath.Join(home, "*.log"))
}

// printLocal writes the deploy's result to stdout. The url: line is left out
// when stdout is a terminal: the deployed: / running at: line on stderr names
// the same addresses right below, and on a screen that read as the URL
// printed twice. Piped or redirected, stdout keeps it, so a script reading
// the result still finds the URL there.
func printLocal(w io.Writer, output string, t *watcherclient.TargetResponse) error {
	if output == "json" {
		return writeJSON(w, t)
	}
	fmt.Fprintf(w, "name:     %s\n", t.ComponentName)
	fmt.Fprintf(w, "status:   %s\n", orDash(t.LastBuildStatus))
	// A new version that crashed was rolled back: what runs (and its URL) is
	// the previous version, which is not what this deploy produced.
	_, previous := newVersionCrashed(t)
	if t.ComponentPhase != "" {
		fmt.Fprintf(w, "running:  %s%s\n", t.ComponentPhase, map[bool]string{true: " (previous version)"}[previous])
	}
	// An address for an app that is not running answers nothing; printed
	// next to a failure it reads as "it worked anyway". A failed build of a
	// redeploy keeps the previous version running, and its URL is still real.
	serving := t.ComponentPhase == "" || t.ComponentPhase == "Running"
	if len(t.Endpoints) > 0 && serving && !isTerminal(w) {
		label := "url:      "
		if previous {
			label = "url:      (previous version) "
		}
		fmt.Fprintf(w, "%s%s\n", label, strings.Join(t.Endpoints, ", "))
	}
	return nil
}

// isTerminal reports whether w is a terminal a person is reading.
var isTerminal = func(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0 && enableVTProcessing(f)
}

// explainLocal turns "nothing is listening" into the one command that fixes
// it; other errors pass through.
func explainLocal(err error) error {
	if watcherclient.StatusCode(err) == 0 && strings.Contains(err.Error(), "connection refused") {
		return fmt.Errorf("qooq is not running on this machine (nothing answered at %s): start it with `qooq up`, or deploy to the cloud with `qooq deploy --cloud`", watcherAddr)
	}
	if watcherclient.StatusCode(err) == http.StatusUnauthorized {
		return fmt.Errorf("qooq-watcher at %s rejected the request (401): set QOOQ_WATCHER_TOKEN to the token it was started with (`qooq up` keeps it in $QOOQ_HOME/token)", watcherAddr)
	}
	return err
}
