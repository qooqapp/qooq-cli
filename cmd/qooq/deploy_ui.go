package main

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/qooqapp/qooq/pkg/watcherclient"
)

// How `qooq deploy` reports progress to a person.
//
// Two audiences read this output. A person at a terminal gets a short ✓
// checklist (or, opted into, a detailed report). Everything else — a pipe, a
// CI log, an agent, the MCP tool, the deploy skill — gets the plain lines it
// has always got, byte for byte: they read those lines (deployed:, deploy
// failed:, the "--- last lines" markers), and a format that changes under
// them breaks them silently. So the terminal form is decided on stderr being
// a terminal and nothing else, and every non-terminal branch below prints
// exactly the old text.

const (
	outputSimple   = "simple"
	outputDetailed = "detailed"
)

// exitCode is an error that ends the command with a given exit status and no
// "error:" line: what it had to say has been said.
type exitCode int

func (c exitCode) Error() string { return fmt.Sprintf("exit status %d", int(c)) }

// errInterrupted ends a deploy the person stopped with Ctrl-C: 130, the
// status a shell reports for a command killed by SIGINT.
const errInterrupted = exitCode(130)

func validOutputMode(v string) bool { return v == outputSimple || v == outputDetailed }

// deployOutputMode picks simple or detailed: --verbose when given (either
// way), else QOOQ_OUTPUT, else `qooq config set output`, else simple. It only
// changes what a terminal shows, so a value it does not know is not an
// error: it falls back to simple and returns a warning for the terminal.
func deployOutputMode(cmd *cobra.Command) (mode, warning string) {
	if f := cmd.Flags().Lookup("verbose"); f != nil && f.Changed {
		if f.Value.String() == "true" {
			return outputDetailed, ""
		}
		return outputSimple, ""
	}
	if v := os.Getenv("QOOQ_OUTPUT"); v != "" {
		if !validOutputMode(v) {
			return outputSimple, fmt.Sprintf("QOOQ_OUTPUT=%q is not %s or %s; using %s", v, outputSimple, outputDetailed, outputSimple)
		}
		return v, ""
	}
	if home, err := qooqHome(); err == nil {
		// A config file that does not load is reported by the commands it is
		// for (`qooq up`, `qooq config`); it must not stop a deploy.
		if c, err := loadLocalConfig(home); err == nil && c.Output != "" {
			if w := c.outputProblem(); w != "" {
				return outputSimple, w
			}
			return c.Output, ""
		}
	}
	return outputSimple, ""
}

// spinnerEnabled lets tests render the terminal form without the animated
// line, whose frames depend on timing.
var spinnerEnabled = true

var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

const (
	ansiReset  = "\x1b[0m"
	ansiBold   = "\x1b[1m"
	ansiDim    = "\x1b[2m"
	ansiRed    = "\x1b[31m"
	ansiGreen  = "\x1b[32m"
	ansiYellow = "\x1b[33m"
	ansiCyan   = "\x1b[36m"
	clearLine  = "\r\x1b[K"
)

// colorAllowed reports whether w may get colour: a terminal, NO_COLOR unset
// (https://no-color.org: any non-empty value), and not TERM=dumb.
func colorAllowed(w io.Writer) bool {
	return isTerminal(w) && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
}

// deployUI writes a local deploy's progress to stderr.
type deployUI struct {
	w        io.Writer
	tty      bool // the terminal form; false = the plain lines, unchanged
	color    bool
	spin     bool
	detailed bool
	start    time.Time
	dir      string    // the directory argument, for the redeploy hint
	built    time.Time // when the upload was accepted: the build's start, as seen here

	mu      sync.Mutex
	label   string
	stop    chan struct{}
	stopped chan struct{}
}

func newDeployUI(w io.Writer, mode string) *deployUI {
	tty := isTerminal(w)
	return &deployUI{
		w:        w,
		tty:      tty,
		color:    tty && colorAllowed(w),
		spin:     tty && spinnerEnabled && os.Getenv("TERM") != "dumb",
		detailed: mode == outputDetailed,
		start:    time.Now(),
	}
}

func (u *deployUI) paint(code, s string) string {
	if !u.color || s == "" {
		return s
	}
	return code + s + ansiReset
}

func (u *deployUI) dim(s string) string  { return u.paint(ansiDim, s) }
func (u *deployUI) bold(s string) string { return u.paint(ansiBold, s) }
func (u *deployUI) red(s string) string  { return u.paint(ansiRed, s) }

// indent is the left margin of the detailed report.
func (u *deployUI) indent() string {
	if u.detailed {
		return "  "
	}
	return ""
}

// println writes one line, clearing a spinner line first.
func (u *deployUI) println(s string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.stop != nil {
		fmt.Fprint(u.w, clearLine)
	}
	fmt.Fprintln(u.w, s)
}

// plain prints a line in either form: the old text when not a terminal.
func (u *deployUI) plain(s string) { u.println(s) }

// step prints a checklist row. simple is the short form's text with its dim
// detail; title and detail are the detailed form's two columns.
func (u *deployUI) step(mark, simple, simpleDetail, title, detail string) {
	var m string
	switch mark {
	case "ok":
		m = u.paint(ansiGreen, "✓")
	case "fail":
		m = u.paint(ansiRed, "✗")
	default:
		m = u.paint(ansiYellow, "!")
	}
	if u.detailed {
		u.println(fmt.Sprintf("  %s %-10s %s", m, title, u.dim(detail)))
		return
	}
	line := m + " " + simple
	if simpleDetail != "" {
		line += u.dim(" · " + simpleDetail)
	}
	u.println(line)
}

func elapsed(d time.Duration) string {
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	return fmt.Sprintf("%.1fs", d.Seconds())
}

// header opens the detailed report.
func (u *deployUI) header(tn string) {
	if !u.tty || !u.detailed {
		return
	}
	u.println("")
	u.println("  " + u.bold("qooq ▸ "+tn) + " → this machine " + u.dim("(qooq-watcher at "+watcherAddr+")"))
	u.println("")
}

func (u *deployUI) envSkipped(line string) {
	if !u.tty {
		u.plain(line)
		return
	}
	u.println(u.indent() + u.paint(ansiYellow, "!") + " " + line)
}

func (u *deployUI) packed(count int, size string) {
	if !u.tty {
		u.plain(fmt.Sprintf("packed %d files, %s", count, size))
		return
	}
	u.step("ok", fmt.Sprintf("packed %d files", count), size, "Packed", fmt.Sprintf("%d files · %s", count, size))
}

func (u *deployUI) created(tn string) {
	if !u.tty {
		u.plain("created " + tn)
		return
	}
	u.step("ok", "created "+tn, "", "Created", tn)
}

func (u *deployUI) uploading(tn string) {
	if !u.tty {
		// Named in full because "uploading" alone does not say where: the same
		// command also deploys to qooq Cloud, and a reader who expected one of
		// the two has no other way to see which it reached.
		u.plain(fmt.Sprintf("uploading to %s on this machine (qooq-watcher at %s) ...", tn, watcherAddr))
	}
	// On a terminal the header (detailed) or nothing (simple) says it: the
	// watcher's loopback address is an implementation detail there.
}

func (u *deployUI) uploaded(rev string) {
	u.built = time.Now()
	if !u.tty {
		u.plain("uploaded revision " + rev)
		return
	}
	if u.detailed {
		u.step("ok", "", "", "Uploaded", "revision "+rev)
		return
	}
	u.println(u.paint(ansiGreen, "✓") + " uploaded revision " + u.dim(rev))
}

func (u *deployUI) unchanged(note string, endpoints []string) {
	if !u.tty {
		u.plain(note)
		if len(endpoints) > 0 {
			u.plain("running at: " + strings.Join(endpoints, ", "))
		}
		return
	}
	u.println(u.indent() + u.dim(note))
	if len(endpoints) > 0 {
		u.println("")
		u.println(u.indent() + u.bold("running at: ") + u.paint(ansiBold+ansiCyan, strings.Join(endpoints, ", ")))
	}
}

// status reports a build status change: a "status: x" line when plain, the
// spinner's label on a terminal.
func (u *deployUI) status(s string) {
	if !u.tty {
		u.plain("status: " + s)
		return
	}
	label := map[string]string{"queued": "waiting for a builder", "building": "building"}[s]
	if label == "" {
		return // a final status: the row that replaces the spinner says it
	}
	if u.detailed {
		label = map[string]string{"queued": "Queued", "building": "Building"}[s]
	}
	if !u.spin {
		u.println(u.indent() + "… " + label)
		return
	}
	u.mu.Lock()
	u.label = label
	running := u.stop != nil
	u.mu.Unlock()
	if !running {
		u.startSpinner()
	}
}

func (u *deployUI) startSpinner() {
	u.mu.Lock()
	u.stop, u.stopped = make(chan struct{}), make(chan struct{})
	stop, stopped := u.stop, u.stopped
	u.mu.Unlock()
	go func() {
		defer close(stopped)
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for i := 0; ; i++ {
			u.mu.Lock()
			secs := fmt.Sprintf("%ds", int(time.Since(u.built).Seconds()))
			frame := u.paint(ansiCyan, spinnerFrames[i%len(spinnerFrames)])
			if u.detailed {
				fmt.Fprintf(u.w, "%s  %s %-10s %s", clearLine, frame, u.label, u.dim(secs))
			} else {
				fmt.Fprintf(u.w, "%s%s %s%s", clearLine, frame, u.label, u.dim(" · "+secs))
			}
			u.mu.Unlock()
			select {
			case <-stop:
				return
			case <-tick.C:
			}
		}
	}()
}

// stopSpinner removes the spinner line. Safe to call when none runs.
func (u *deployUI) stopSpinner() {
	u.mu.Lock()
	stop, stopped := u.stop, u.stopped
	u.mu.Unlock()
	if stop == nil {
		return
	}
	close(stop)
	<-stopped
	u.mu.Lock()
	fmt.Fprint(u.w, clearLine)
	u.stop = nil
	u.mu.Unlock()
}

func (u *deployUI) buildTime() string { return elapsed(time.Since(u.built)) }

// builtOK is the row for a build that succeeded and an app that runs.
func (u *deployUI) builtOK(component string) {
	u.stopSpinner()
	if !u.tty {
		return
	}
	if u.detailed {
		u.step("ok", "", "", "Built", u.buildTime())
		u.step("ok", "", "", "Running", component)
		return
	}
	u.step("ok", "built and running", u.buildTime(), "", "")
}

// builtNotRunning is the row for a build that succeeded and an app that did not stay up.
func (u *deployUI) builtNotRunning(phase string) {
	u.stopSpinner()
	if !u.tty {
		return
	}
	if u.detailed {
		u.step("ok", "", "", "Built", u.buildTime())
		u.step("fail", "", "", "Running", "the app is "+phase)
		return
	}
	u.step("fail", "built, but the app is "+phase, u.buildTime(), "", "")
}

// deployed prints the result line: deployed: <urls> (or no URL).
func (u *deployUI) deployed(line, tn string, haveURL bool) {
	if !u.tty {
		u.plain(line)
		return
	}
	rest := strings.TrimPrefix(line, "deployed: ")
	if haveURL {
		rest = u.paint(ansiBold+ansiCyan, rest)
	}
	total := u.dim("  (" + elapsed(time.Since(u.start)) + ")")
	u.println("")
	if u.detailed {
		u.println("  " + u.paint(ansiGreen, "➜") + " " + u.bold("deployed: ") + rest + total)
		u.println("")
		u.println("  " + u.dim("logs      ") + "qooq watch logs " + tn)
		u.println("  " + u.dim("redeploy  ") + "qooq deploy " + u.dir)
		return
	}
	u.println(u.bold("deployed: ") + rest + total)
}

// result writes the deploy's record to stdout. On a terminal, with stderr
// one too, the table is left out: the checklist and the deployed: line
// above say the same thing, and the table read as the result printed twice.
// Piped or redirected, or with -o json, stdout is unchanged.
func (u *deployUI) result(out io.Writer, output string, t *watcherclient.TargetResponse) error {
	if output != "json" && u.tty && isTerminal(out) {
		return nil
	}
	return printLocal(out, output, t)
}

func (u *deployUI) warning(text string) {
	if !u.tty {
		u.plain("warning: " + text)
		return
	}
	u.println(u.indent() + u.paint(ansiYellow, "warning:") + " " + text)
}

// waiting is the row for a deploy that stopped short of building: a value
// to supply, or another component to wait for.
func (u *deployUI) waiting(what string) {
	u.stopSpinner()
	if !u.tty {
		return
	}
	u.step("warn", what, "", "Waiting", what)
}

// failedRow is the ✗ row for a failed deploy; title/what name the failed step.
func (u *deployUI) failedRow(simple, title, detail string) {
	u.stopSpinner()
	if !u.tty {
		return
	}
	u.step("fail", simple, u.buildTime(), title, detail)
}

// failure prints the "deploy <status>: reason" line.
func (u *deployUI) failure(line string) {
	if !u.tty {
		u.plain(line)
		return
	}
	head, rest, _ := strings.Cut(line, ": ")
	u.println("")
	u.println(u.indent() + u.paint(ansiBold+ansiRed, head+":") + " " + rest)
}

// detail prints a line of explanation under the failure line.
func (u *deployUI) detail(line string) {
	if !u.tty {
		u.plain(line)
		return
	}
	u.println(u.indent() + line)
}

// tail prints a "--- last lines of … ---" marker and the lines under it.
// The marker's text is kept on a terminal too: people copy it into reports
// and tools grep for it.
func (u *deployUI) tail(marker, text string) {
	if !u.tty {
		u.plain(fmt.Sprintf("%s\n%s", marker, text))
		return
	}
	u.println(u.indent() + u.dim(marker))
	for _, l := range strings.Split(text, "\n") {
		if u.detailed {
			u.println("  " + u.dim("│ ") + l)
		} else {
			u.println(l)
		}
	}
}
