package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/qooqapp/qooq/pkg/diskwarn"
)

// qooq needs two long-running processes — qooqd and qooq-watcher — and until
// now starting them was the reader's problem: two terminals, two sets of
// flags, and a database written into whatever directory they happened to be
// standing in. `qooq up` is that knowledge written down once.
//
// This is the native-process path. `qooq compose` does the same job by running
// the daemons as containers, but it needs the compose files from the qooq
// repository — which someone who downloaded a release archive does not have.

// daemon describes one of the two processes this command manages.
type daemon struct {
	name string
	// binary is the executable name looked up on disk.
	binary string
	// port is where it listens; the health URL and "is it already running"
	// check are both derived from it.
	port int
	// host is where the health check connects; empty means 127.0.0.1. Only
	// differs when an env file moves the daemon to another address.
	host string
	// healthPath differs between the two: qooqd serves its health endpoint
	// under /v1, the watcher (a weedbox service) at the root.
	healthPath string
	// args are appended to the command line. The watcher takes none: it is
	// configured entirely through the environment.
	args func(home string) []string
	// env adds to the inherited environment.
	env func(home string) []string
}

func qooqdDaemon(extraArgs []string) daemon {
	return daemon{
		name:       "qooqd",
		binary:     "qooqd",
		port:       7777,
		healthPath: "/v1/healthz",
		args: func(home string) []string {
			return append([]string{
				"-listen", "127.0.0.1:7777",
				"-data", filepath.Join(home, "qooq.db"),
				// qooqd's own default keeps the build cache forever, which on a
				// laptop deploying the same projects all day ends in a full
				// disk. A cap here, not in qooqd: a server operator sets theirs
				// deliberately. --qooqd-arg -build-cache-max=... overrides it
				// (the last value of a flag wins).
				"-build-cache-max", "10g",
			}, extraArgs...)
		},
	}
}

func watcherDaemon() daemon {
	return daemon{
		name:       "qooq-watcher",
		binary:     "qooq-watcher",
		port:       7778,
		healthPath: "/healthz",
		args:       func(string) []string { return nil },
		env: func(home string) []string {
			// The watcher creates its sqlite file relative to the working
			// directory. Left alone it would drop watcher.db into whatever
			// project the user ran this from, so the path is made explicit
			// rather than relying on where the process happens to start.
			return []string{
				"QOOQ_WATCHER_SQLITE_PATH=" + filepath.Join(home, "watcher.db"),
				"QOOQ_WATCHER_MOUNTS_DIR=" + filepath.Join(home, "mounts"),
				"QOOQ_WATCHER_ARTIFACTS_DIR=" + filepath.Join(home, "artifacts"),
				// Without it `qooq deploy .` archives land in an uploads/ under
				// whatever directory `qooq up` was run from.
				"QOOQ_WATCHER_UPLOADS_DIR=" + filepath.Join(home, "uploads"),
				// Custom project types (`qooq detector`); read before every
				// build, so adding one needs no restart.
				"QOOQ_WATCHER_DETECTORS_DIR=" + filepath.Join(home, "detectors"),
			}
		},
	}
}

// qooqHome is where all local state lives: databases, logs, pidfiles, and the
// directories the watcher materializes mounts and artifacts into.
func qooqHome() (string, error) {
	if h := os.Getenv("QOOQ_HOME"); h != "" {
		return h, nil
	}
	dir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot determine your home directory; set QOOQ_HOME: %w", err)
	}
	return filepath.Join(dir, ".qooq"), nil
}

// findDaemonBinary locates a daemon executable.
//
// Next to the qooq binary first: a release archive is normally extracted into
// one directory, and finding the sibling that shipped with this CLI is more
// predictable than whatever an unrelated PATH entry might offer.
//
// QOOQ_BIN_DIR overrides all of it, which is what makes this usable from a
// development checkout: there the CLI and the daemons are built into two
// different repositories' bin/ directories and are never siblings. Guessing a
// relative path between the two repos would be magic that breaks the moment
// someone lays their checkouts out differently, so it is stated instead.
func findDaemonBinary(name string) (string, error) {
	if dir := os.Getenv("QOOQ_BIN_DIR"); dir != "" {
		candidate := filepath.Join(dir, name)
		if isExecutable(candidate) {
			return candidate, nil
		}
		return "", fmt.Errorf("QOOQ_BIN_DIR is %s but %s is not there (or is not executable)", dir, name)
	}
	if self, err := os.Executable(); err == nil {
		if resolved, err := filepath.EvalSymlinks(self); err == nil {
			self = resolved
		}
		candidate := filepath.Join(filepath.Dir(self), name)
		if isExecutable(candidate) {
			return candidate, nil
		}
	}
	if found, err := exec.LookPath(name); err == nil {
		return found, nil
	}
	if home, err := qooqHome(); err == nil {
		candidate := filepath.Join(home, "bin", name)
		if isExecutable(candidate) {
			return candidate, nil
		}
	}
	// Last: the sibling checkout. This is not a guess — go.mod's replace
	// directive points at ../qooq, so a source build *must* have the two
	// repositories side by side, which puts the daemons at
	// <...>/qooq/bin/ while this binary is at <...>/qooq-cli/bin/. Only
	// used when something executable is actually there, so a different
	// layout falls through to the error below rather than being misled.
	if self, err := os.Executable(); err == nil {
		if resolved, err := filepath.EvalSymlinks(self); err == nil {
			self = resolved
		}
		candidate := filepath.Join(filepath.Dir(self), "..", "..", "qooq", "bin", name)
		if isExecutable(candidate) {
			return filepath.Clean(candidate), nil
		}
	}
	return "", fmt.Errorf("cannot find %s — it ships alongside this CLI in the qooq release archive.\n"+
		"Put it on your PATH or next to the qooq binary; from a source checkout, set QOOQ_BIN_DIR to the directory holding it (e.g. QOOQ_BIN_DIR=../qooq/bin)", name)
}

func isExecutable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Mode()&0o111 != 0
}

// listening reports whether something already holds the port. Used both to
// skip starting a second copy and to confirm a stop actually took effect.
func listening(port int) bool {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 300*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func healthy(d daemon) bool {
	c := &http.Client{Timeout: 2 * time.Second}
	host := d.host
	if host == "" {
		host = "127.0.0.1"
	}
	resp, err := c.Get(fmt.Sprintf("http://%s%s", net.JoinHostPort(host, strconv.Itoa(d.port)), d.healthPath))
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// configChangedSinceStart reports whether config.yaml was modified after the
// running daemons started. The pidfile's mtime stands in for the start time;
// with several daemons the oldest counts, since any one of them may be
// running on stale settings. Unreadable times answer false: better silent
// than a note that cannot be justified.
func configChangedSinceStart(home string, daemons []daemon) bool {
	cfgInfo, err := os.Stat(configPath(home))
	if err != nil {
		return false
	}
	var oldest time.Time
	for _, d := range daemons {
		info, err := os.Stat(pidFile(home, d))
		if err != nil {
			continue
		}
		if oldest.IsZero() || info.ModTime().Before(oldest) {
			oldest = info.ModTime()
		}
	}
	return !oldest.IsZero() && cfgInfo.ModTime().After(oldest)
}

func pidFile(home string, d daemon) string { return filepath.Join(home, d.name+".pid") }
func logFile(home string, d daemon) string { return filepath.Join(home, d.name+".log") }

// upFlags are the `qooq up` flags.
type upFlags struct {
	noWatcher     bool
	ingress       bool
	ingressTLS    bool
	ingressIssuer string
	extra         []string
}

func upCmd() *cobra.Command {
	var f upFlags
	cmd := &cobra.Command{
		Use:   "up",
		Short: "Start qooqd and qooq-watcher in the background",
		Long: `Starts the two daemons qooq needs, with their state under ~/.qooq
(override with QOOQ_HOME): databases, logs and the directories the watcher
materializes mounts and artifacts into.

Already-running daemons are left alone, so it is safe to run repeatedly.

This runs them as ordinary processes. ` + "`qooq compose`" + ` does the same job with
containers instead, but needs the compose files from the qooq repository.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := newUpRun(cmd)
			if err != nil {
				return err
			}
			s.planIngress(f.ingress)
			s.planDaemons(&f)
			if err := s.startDaemons(); err != nil {
				return err
			}
			if s.simple {
				s.finishSimple()
				return nil
			}
			s.finishDetailed()
			return nil
		},
	}
	addVerboseFlag(cmd)
	cmd.Flags().BoolVar(&f.noWatcher, "no-watcher", false, "start only qooqd, without the GitOps watcher")
	cmd.Flags().BoolVar(&f.ingress, "ingress", false, "give apps <name>.localhost addresses even when `qooq config` has ingress.port 0 (it is on by default)")
	cmd.Flags().BoolVar(&f.ingressTLS, "ingress-tls", false, "with --ingress, serve HTTPS (see --ingress-tls-issuer for which certificates)")
	cmd.Flags().StringVar(&f.ingressIssuer, "ingress-tls-issuer", "", `who signs the certificates: "acme" (a public CA — needs a real domain pointing here and reachable 443) or "internal" (Caddy own CA, which is what makes HTTPS work locally, at the cost of trusting its root). Default is qooqd own, currently acme`)
	cmd.Flags().StringArrayVar(&f.extra, "qooqd-arg", nil, "extra argument to pass through to qooqd (repeatable)")
	return cmd
}

// upRun is the state one `qooq up` run carries from phase to phase.
type upRun struct {
	cmd     *cobra.Command
	home    string
	started time.Time
	cfg     localConfig
	u       *deployUI
	simple  bool
	out     io.Writer
	warns   []string

	port       int
	alreadyUp  bool
	daemons    []daemon
	allRunning bool
	sharedEnv  []string
}

// newUpRun resolves the state directory, loads the config and picks the
// output form.
func newUpRun(cmd *cobra.Command) (*upRun, error) {
	home, err := qooqHome()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(home, 0o755); err != nil {
		return nil, fmt.Errorf("create %s: %w", home, err)
	}

	started := time.Now()
	cfg, err := loadLocalConfig(home)
	if err != nil {
		return nil, err
	}
	problem := cfg.outputProblem()
	if problem != "" {
		fmt.Fprintln(cmd.ErrOrStderr(), "warning: "+problem)
	}
	u, simple := newTermUI(cmd, problem)
	// The detailed form writes to out as it goes; the minimal form
	// says it with rows and one-line "!" warnings instead.
	return &upRun{cmd: cmd, home: home, started: started, cfg: cfg, u: u, simple: simple, out: cmd.OutOrStdout()}, nil
}

// warn reports a note: queued as a one-line row in the minimal form, printed
// in full in the detailed one.
func (s *upRun) warn(short, full string) {
	if s.simple {
		s.warns = append(s.warns, short)
	} else {
		fmt.Fprint(s.out, full)
	}
}

// planIngress decides the ingress port, dropping it (with a note) when the
// host cannot serve it.
func (s *upRun) planIngress(ingress bool) {
	cfg := s.cfg
	port := cfg.ingressPort()
	if ingress && port == 0 {
		port = defaultIngressPort
	}
	// Settings only reach a daemon this run starts; one already
	// running keeps the flags it was started with.
	s.alreadyUp = daemonHealthyFn(qooqdDaemon(nil))
	alreadyUp := s.alreadyUp
	if port > 0 && !alreadyUp && ingressPortBusyFn(cfg, port) {
		s.warn(fmt.Sprintf("port %d is in use by another program, so apps are reached at IP:port (change it: qooq config set ingress.port 8080)", port),
			fmt.Sprintf("note: port %d is in use by another program, so apps are reached at IP:port this time.\n"+
				"      to use <name>.localhost, pick a free port: qooq config set ingress.port 8080\n", port))
		port = 0
	} else if port > 0 && !alreadyUp && rootlessCannotPublishFn(cfg, port) {
		s.warn(fmt.Sprintf("the container engine is rootless and cannot publish port %d, so apps are reached at IP:port (pick 1024 or up: qooq config set ingress.port 8080)", port),
			fmt.Sprintf("note: the container engine runs rootless and cannot publish port %d, so apps are reached at IP:port this time.\n"+
				"      to use <name>.localhost, pick a port from 1024 up: qooq config set ingress.port 8080\n"+
				"      (or let unprivileged programs use it: sudo sysctl net.ipv4.ip_unprivileged_port_start=%d)\n", port, port))
		port = 0
	}
	s.port = port
}

// planDaemons builds the daemon list and works out whether everything is
// already running.
func (s *upRun) planDaemons(f *upFlags) {
	// The settings first, the caller's --qooqd-arg after: for a flag
	// given twice the last value wins.
	extra := append(s.cfg.qooqdArgs(s.port), f.extra...)
	if s.port > 0 && f.ingressTLS {
		extra = append(extra, "-ingress-tls")
		if f.ingressIssuer != "" {
			extra = append(extra, "-ingress-tls-issuer", f.ingressIssuer)
		}
	}

	s.daemons = []daemon{qooqdDaemon(extra)}
	if !f.noWatcher {
		s.daemons = append(s.daemons, watcherDaemon())
	}
	s.allRunning = s.alreadyUp
	for _, d := range s.daemons[1:] {
		s.allRunning = s.allRunning && daemonHealthyFn(d)
	}
}

// startDaemons checks the container engine, then starts each daemon.
func (s *upRun) startDaemons() error {
	// Checked before starting anything: docker being down is the most
	// common reason for this to fail, and it is not something qooq can
	// fix. Failing here with the real reason beats a daemon that
	// starts, cannot reach docker, and exits a second later.
	dockerEndpoint, err := checkDockerFn()
	if err != nil {
		return err
	}
	if dockerEndpoint != "" {
		s.sharedEnv = append(s.sharedEnv, "DOCKER_HOST="+dockerEndpoint)
	}
	if s.simple && !s.allRunning {
		name := containerCLI()
		if name == "" {
			name = "docker"
		}
		s.u.markLine("ok", name+" running")
	}

	var unauthenticated bool
	for _, d := range s.daemons {
		var progress io.Writer = s.out
		if s.simple {
			progress = nil
		}
		wasRunning, err := startDaemonFn(s.home, d, s.sharedEnv, progress)
		if err != nil {
			return err
		}
		if s.simple && !s.allRunning {
			if wasRunning {
				s.u.markLine("ok", d.name+" running")
			} else {
				s.u.markLine("ok", d.name+" started")
			}
		}
		if wasRunning && openWithoutTokenFn(d) {
			unauthenticated = true
		}
	}
	if unauthenticated {
		// Started by a qooq from before the local token: it still
		// answers anyone on this machine, containers included.
		hint := authRestartHint(s.daemons)
		s.warn("the running qooq has no API token (started by an older version); turn authentication on with: "+hint,
			"\nnote: the running qooq has no API token (started by an older version); turn authentication on with: "+hint+"\n")
	}
	return nil
}

// finishSimple prints the minimal-form summary.
func (s *upRun) finishSimple() {
	u := s.u
	// A setting changed since the daemons started is a change the
	// person expects to take effect, whether they gave it as a
	// flag on this command line or edited the config file by hand;
	// neither is re-read into a daemon that is already up.
	asked := false
	for _, f := range []string{"ingress", "ingress-tls", "ingress-tls-issuer", "qooqd-arg"} {
		asked = asked || s.cmd.Flags().Changed(f)
	}
	if s.alreadyUp && (asked || configChangedSinceStart(s.home, s.daemons)) {
		s.warns = append(s.warns, "qooq was already running with the settings it started with; changed ones apply after: qooq down && qooq up")
	}
	// The default is the one a newcomer does not know they chose.
	if s.cfg.access() == accessLAN {
		s.warns = append(s.warns, "apps are reachable from other devices on your network — local only: qooq config set access local")
	}
	if s.allRunning {
		u.markLine("ok", "qooq is already running")
	}
	for _, w := range s.warns {
		u.markLine("warn", w)
	}
	u.println("")
	if !s.allRunning {
		u.println("qooq is ready (" + elapsed(time.Since(s.started)) + ")")
	}
	u.println("next: qooq deploy .")
}

// finishDetailed prints the detailed-form summary.
func (s *upRun) finishDetailed() {
	out := s.out
	if s.alreadyUp {
		fmt.Fprintln(out, "\nqooq was already running with the settings it started with; changed ones apply after: qooq down && qooq up")
	} else {
		if s.port > 0 {
			fmt.Fprintf(out, "\nurls:   %s   (port: qooq config set ingress.port <n>)\n", ingressURLExample(s.port))
		} else {
			fmt.Fprintln(out, "\nurls:   http://<this machine's IP>:<port>   (names instead: qooq config set ingress.port 80)")
		}
		fmt.Fprintf(out, "access: %s\n", describeAccess(s.cfg))
	}
	fmt.Fprintf(out, "\nstate:  %s\n", s.home)
	fmt.Fprintf(out, "logs:   %s\n", filepath.Join(s.home, "<daemon>.log"))
	// The next things a new user actually does: deploy something, hand
	// it to their AI, and not have to run this again after a reboot.
	fmt.Fprintln(out, "\nnext:   qooq deploy .                     # deploy the project in this folder")
	fmt.Fprintln(out, "        qooq skill install qooq-deploy    # let your AI agent deploy (--agent codex|cursor)")
	fmt.Fprintln(out, "        qooq service install              # start qooq automatically at login")
	fmt.Fprintln(out, "        qooq watch ls                     # what is deployed")
}

// checkDocker reports whether the container engine (docker, or podman when
// only podman is installed) is reachable, and returns the endpoint the daemons
// should use.
//
// The endpoint matters because the docker CLI and the daemons find docker
// differently: the CLI reads *contexts*, while the Go SDK the daemons use
// reads only DOCKER_HOST and otherwise assumes /var/run/docker.sock. OrbStack,
// Colima, Rancher Desktop and podman all set a context and leave DOCKER_HOST
// unset, so `docker info` succeeds here while qooqd fails to connect — this
// check would have declared docker fine and then started a daemon that could
// not reach it.
//
// Empty means "nothing to override": DOCKER_HOST is already set, or the
// context could not be read, in which case the daemons keep their own default.
func checkDocker() (string, error) {
	cli := containerCLI()
	if cli == "" {
		return "", noEngineError()
	}
	// Asked, not guessed from a socket file existing. The two report their
	// version under different template keys.
	format := "{{.ServerVersion}}"
	if cli == "podman" {
		format = "{{.Version.Version}}"
	}
	if out, err := engineCmd("info", "--format", format).CombinedOutput(); err != nil {
		return "", engineDownAdvice(cli, hostOS, string(out), os.Getenv("DOCKER_HOST"), "")
	}

	// An explicit DOCKER_HOST is the operator's decision and is inherited by
	// the daemons anyway; do not second-guess it.
	if os.Getenv("DOCKER_HOST") != "" {
		return "", nil
	}
	if cli == "podman" {
		return podmanEndpoint()
	}
	out, err := exec.Command("docker", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}").Output()
	if err != nil {
		return "", nil
	}
	return strings.TrimSpace(string(out)), nil
}

// noEngineError is what to do when neither docker nor podman is installed.
func noEngineError() error {
	return errors.New("no container engine found (docker or podman), and qooq needs one to run your apps.\n" +
		"  Install one of these, open it once, then run qooq up again:\n" +
		"    Docker Desktop  https://www.docker.com/products/docker-desktop/\n" +
		"    OrbStack (Mac)  https://orbstack.dev\n" +
		"    Podman          https://podman.io/docs/installation\n" +
		"    Linux           https://docs.docker.com/engine/install/")
}

// The states `qooq status` reports for the container engine. Each but the
// first comes with the advice noEngineError or engineDownError gives.
const (
	engineRunning      = "running"
	engineNotRunning   = "not running"
	engineNotInstalled = "not installed"
	engineNoPermission = "no permission"
)

// engineDownState tells the two ways an installed engine fails to answer
// apart, from what it said. It is the one place that decides, so the state
// `qooq status` prints and the advice engineDownError gives cannot disagree.
func engineDownState(cli, goos, output string) string {
	if cli != "podman" && goos == "linux" && strings.Contains(strings.ToLower(output), "permission denied") {
		return engineNoPermission
	}
	return engineNotRunning
}

// hostOS is runtime.GOOS, a variable so tests can ask for another OS's advice.
var hostOS = runtime.GOOS

// engineDownError says why the container engine did not answer and what to do,
// for the machine this runs on.
//
// "Start Docker Desktop or OrbStack" is the answer on a Mac and the wrong one
// on Linux, where the two usual causes are a stopped service and a user not
// yet allowed to use the socket — the second being what every fresh Docker
// Engine install hits first.
func engineDownError(cli, goos, output string) error {
	said := strings.TrimSpace(firstLine(output))
	var advice string
	switch {
	case cli == "podman":
		advice = cli + " is installed but not responding — on a Mac, start its machine (podman machine start) and try again"
	case engineDownState(cli, goos, output) == engineNoPermission:
		// Not "or use sudo": qooq run as root keeps its state and token in
		// /root/.qooq, and every later command run as you then gets 401.
		advice = "docker is running, but your user is not allowed to use it yet. Add yourself to the docker group:\n" +
			"    sudo usermod -aG docker $USER\n" +
			"  then log out and back in (or run `newgrp docker` in this terminal), and run qooq up again"
	case goos == "linux":
		advice = "docker is installed but not running — start it with:\n" +
			"    sudo systemctl start docker\n" +
			"  (and `sudo systemctl enable docker` to start it at boot), then try again"
	default:
		advice = cli + " is installed but not responding — start Docker Desktop or OrbStack and try again"
	}
	if said == "" {
		return errors.New(advice)
	}
	return fmt.Errorf("%s\n  %s said: %s", advice, cli, said)
}

// engineDownAdvice is engineDownError for where the engine actually is. A
// remote engine (DOCKER_HOST or a context over tcp/ssh) is not fixed by
// starting anything on this machine, and a Colima context is started with
// colima, not systemctl or Docker Desktop.
func engineDownAdvice(cli, goos, output, endpoint, ctxName string) error {
	said := strings.TrimSpace(firstLine(output))
	var advice string
	switch {
	case strings.HasPrefix(endpoint, "tcp://") || strings.HasPrefix(endpoint, "ssh://"):
		advice = "the " + cli + " engine at " + endpoint + " is not answering — it runs on another machine, so check that it is up and reachable from here (or unset DOCKER_HOST / switch `docker context` to use a local one)"
	case ctxName == "colima" || strings.HasPrefix(ctxName, "colima-"):
		start := "colima start"
		if profile := strings.TrimPrefix(ctxName, "colima-"); profile != ctxName {
			start += " " + profile
		}
		advice = "colima is not running — start it with:\n    " + start + "\n  then try again"
	default:
		return engineDownError(cli, goos, output)
	}
	if said == "" {
		return errors.New(advice)
	}
	return fmt.Errorf("%s\n  %s said: %s", advice, cli, said)
}

// firstLine is the first line of s that has something on it. docker info
// prints an empty line before its error, so the plain first line was blank and
// the message ended in "docker said: " with nothing after it.
func firstLine(s string) string {
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) != "" {
			return l
		}
	}
	return ""
}

// daemonLaunchEnv is what a daemon gets on top of what it inherits: its own
// paths and the API tokens. Shared by `qooq up` and `qooq service`, so both
// start the same daemon.
//
// The tokens keep the two daemons agreeing on auth (daemonAuthEnv): qooqd
// reads QOOQ_TOKEN but the watcher reads its qooqd token from
// QOOQ_WATCHER_QOOQD_TOKEN, and a QOOQ_TOKEN exported in the shell used to give
// a qooqd that rejected every build the watcher sent it ("build failed:
// missing bearer token"). The local token is created here on first use.
func daemonLaunchEnv(home string, d daemon, getenv func(string) string) ([]string, error) {
	var env []string
	if d.env != nil {
		env = append(env, d.env(home)...)
	}
	tok, err := ensureLocalToken(home)
	if err != nil {
		return nil, err
	}
	return append(env, daemonAuthEnv(d, getenv, tok)...), nil
}

// openWithoutToken reports whether a running daemon answers an authenticated
// endpoint with no token, i.e. it was started without auth.
func openWithoutToken(d daemon) bool {
	path := "/v1/version"
	if d.name == "qooq-watcher" {
		path = "/v1/targets"
	}
	c := &http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get(fmt.Sprintf("http://%s%s", net.JoinHostPort(healthHost(d), strconv.Itoa(d.port)), path))
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// startDaemon launches one daemon and waits for it to answer, unless it is
// already up, which it reports. It says what it did on out; nil says nothing,
// for a caller that reports in its own words.
func startDaemon(home string, d daemon, extraEnv []string, out io.Writer) (alreadyRunning bool, err error) {
	if out == nil {
		out = io.Discard
	}
	if healthy(d) {
		fmt.Fprintf(out, "already running  %-14s :%d\n", d.name, d.port)
		return true, nil
	}
	// Holding the port is not the same as being the daemon. Treating any
	// listener as "already running" would report success and then leave every
	// later command failing against something that is not qooq at all — so
	// the health endpoint, not the port, is what counts as running.
	if listening(d.port) {
		return false, fmt.Errorf("something is already listening on :%d but it is not answering %s's health endpoint;\n"+
			"stop whatever holds that port, or run %s yourself on another port", d.port, d.name, d.binary)
	}

	bin, err := findDaemonBinary(d.binary)
	if err != nil {
		return false, err
	}
	launchEnv, err := daemonLaunchEnv(home, d, os.Getenv)
	if err != nil {
		return false, err
	}

	logPath := logFile(home, d)
	logOut, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return false, fmt.Errorf("open %s: %w", logPath, err)
	}
	defer logOut.Close()

	c := exec.Command(bin, d.args(home)...)
	c.Dir = home
	c.Stdout = logOut
	c.Stderr = logOut
	c.Env = daemonEnv(os.Environ(), extraEnv, launchEnv)
	detach(c)

	if err := c.Start(); err != nil {
		return false, fmt.Errorf("start %s: %w", d.name, err)
	}
	if err := os.WriteFile(pidFile(home, d), []byte(fmt.Sprint(c.Process.Pid)), 0o644); err != nil {
		// Not fatal: the daemon is running, and `qooq down` falls back to
		// reporting that it could not identify the process rather than
		// signalling something it cannot name.
		fmt.Fprintf(os.Stderr, "warning: could not write pidfile for %s: %v\n", d.name, err)
	}
	// The parent must not keep the child as a zombie once it exits, and it
	// must not block either; releasing is what makes this a detached start.
	_ = c.Process.Release()

	for i := 0; i < 60; i++ {
		if healthy(d) {
			fmt.Fprintf(out, "started          %-14s :%d\n", d.name, d.port)
			return false, nil
		}
		time.Sleep(500 * time.Millisecond)
	}

	// Never report a start that did not happen. The log tail is included
	// because the reason is always in it, and asking someone to go and find
	// the file is a step that helps nobody.
	return false, fmt.Errorf("%s did not become healthy within 30s\n--- last lines of %s ---\n%s",
		d.name, logPath, tailFile(logPath, 15))
}

func tailFile(path string, n int) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return "(no log file)"
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func downCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "down",
		Short: "Stop qooqd and qooq-watcher",
		Long: `Stops the daemons started by ` + "`qooq up`" + `.

Deployed components keep running: they are containers owned by docker, not
children of qooqd. Starting qooqd again reconciles with whatever it finds.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, err := qooqHome()
			if err != nil {
				return err
			}
			// Reverse order: the watcher talks to qooqd, so stopping it first
			// avoids a last sweep failing against a daemon on its way out.
			var problems []string
			for _, d := range []daemon{watcherDaemon(), qooqdDaemon(nil)} {
				if err := stopDaemon(home, d); err != nil {
					problems = append(problems, err.Error())
				}
			}
			if len(problems) > 0 {
				return fmt.Errorf("%s", strings.Join(problems, "\n"))
			}
			return nil
		},
	}
}

// stopPolls is how many half-second checks stopDaemon makes for the port to
// close; a var so a test need not wait ten seconds.
var stopPolls = 20

// stopDaemon signals a daemon and confirms it actually stopped.
//
// The pid comes from the pidfile, but a pid alone is not trusted: pids are
// reused, and signalling a stale one would kill an unrelated process. The port
// is what confirms a qooq daemon is really there before signalling, and what
// confirms it is really gone afterwards.
func stopDaemon(home string, d daemon) error {
	if !daemonListeningFn(d.port) {
		fmt.Printf("not running      %-14s :%d\n", d.name, d.port)
		_ = os.Remove(pidFile(home, d))
		return nil
	}

	data, err := os.ReadFile(pidFile(home, d))
	if err != nil {
		return fmt.Errorf("%s is listening on :%d but there is no pidfile, so this command cannot tell which process it is; stop it by hand", d.name, d.port)
	}
	var pid int
	if _, err := fmt.Sscanf(strings.TrimSpace(string(data)), "%d", &pid); err != nil || pid <= 0 {
		return fmt.Errorf("%s: pidfile is unreadable; stop it by hand", d.name)
	}

	proc, err := os.FindProcess(pid)
	if err != nil {
		return fmt.Errorf("%s: no process %d; stop it by hand", d.name, pid)
	}
	if err := proc.Signal(syscall.SIGTERM); err != nil {
		return fmt.Errorf("%s: signalling %d: %w", d.name, pid, err)
	}

	for i := 0; i < stopPolls; i++ {
		if !daemonListeningFn(d.port) {
			fmt.Printf("stopped          %-14s :%d\n", d.name, d.port)
			_ = os.Remove(pidFile(home, d))
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("%s still listening on :%d 10s after SIGTERM (pid %d)", d.name, d.port, pid)
}

// Seams for tests: what `qooq up` and `qooq status` ask the machine.
var (
	probeEngineFn           = probeEngine
	daemonHealthyFn         = healthy
	daemonListeningFn       = listening
	checkDockerFn           = checkDocker
	startDaemonFn           = startDaemon
	openWithoutTokenFn      = openWithoutToken
	ingressPortBusyFn       = ingressPortBusy
	rootlessCannotPublishFn = rootlessCannotPublish
)

func statusCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show whether the qooq daemons and the container engine are running, and how much disk is free",
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, err := qooqHome()
			if err != nil {
				return err
			}
			u, simple := newTermUI(cmd, "")
			// The engine first: with docker down the daemons may well be up
			// and still unable to build or run anything, and that is the
			// line that explains it.
			engine := probeEngineFn(os.Getenv)
			daemons := []daemon{qooqdDaemon(nil), watcherDaemon()}
			if simple {
				printStatusSimple(u, home, engine, daemons, os.Getenv)
				return nil
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "state: %s\n\n", home)
			printEngine(out, engine)
			allUp := true
			for _, d := range daemons {
				switch {
				case daemonHealthyFn(d):
					fmt.Fprintf(out, "%-14s :%-5d up\n", d.name, d.port)
				case daemonListeningFn(d.port):
					// Something holds the port but will not answer: either it
					// is still starting, or it is not qooq at all. Both are
					// worth distinguishing from "up".
					allUp = false
					fmt.Fprintf(out, "%-14s :%-5d listening but not answering health checks\n", d.name, d.port)
				default:
					allUp = false
					fmt.Fprintf(out, "%-14s :%-5d down\n", d.name, d.port)
				}
			}
			printDisk(out, diskChecks(home, engine), os.Getenv)
			if !allUp {
				fmt.Fprintln(out, "\nstart them with: qooq up")
			}
			return nil
		},
	}
	addVerboseFlag(cmd)
	return cmd
}

// printStatusSimple is `qooq status` for a person at a terminal: one row per
// thing that has to work, then one sentence on whether qooq is usable.
func printStatusSimple(u *deployUI, home string, engine engineReport, daemons []daemon, getenv func(string) string) {
	name := engine.cli
	if name == "" {
		name = "docker"
	}
	if engine.state == engineRunning {
		u.markRow("ok", name, engine.state)
	} else {
		u.markRow("fail", name, engine.state)
		if engine.advice != nil {
			u.println("  " + oneLine(engine.advice.Error()))
		}
	}
	allUp := true
	for _, d := range daemons {
		switch {
		case daemonHealthyFn(d):
			u.markRow("ok", d.name, "running")
		case daemonListeningFn(d.port):
			allUp = false
			u.markRow("warn", d.name, "not answering")
		default:
			allUp = false
			u.markRow("fail", d.name, "down")
		}
	}
	threshold, err := diskwarn.ParseSize(getenv(diskwarn.EnvVar))
	if err != nil {
		threshold = diskwarn.DefaultThreshold
	}
	for _, c := range diskChecks(home, engine) {
		if c.path == "" {
			continue // inside a VM: not measurable here
		}
		label := "disk"
		if c.label == "docker data" {
			label = "docker disk"
		}
		free, err := diskwarn.Free(existingAncestor(c.path))
		switch {
		case errors.Is(err, diskwarn.ErrUnsupported):
		case err != nil:
			u.markRow("warn", label, "cannot measure")
		case diskwarn.Low(free, threshold):
			u.markRow("warn", label, diskwarn.Human(free)+" free — free up space: docker system prune")
		default:
			u.markRow("ok", label, diskwarn.Human(free)+" free")
		}
	}
	u.println("")
	switch {
	case !allUp:
		u.println("qooq is not running — start it with: qooq up")
	case engine.state != engineRunning:
		u.println("qooq is running, but " + name + " is not — apps cannot build or run until it is")
	default:
		u.println("qooq is running")
	}
}

// authRestartHint is how to restart qooq so it picks up the local token.
// Under launchd/systemd `qooq down` is undone at once by the service
// manager, still with the old unit that carries no token, so an installed
// service has to be written again instead.
func authRestartHint(daemons []daemon) string {
	for _, d := range daemons {
		if p, err := serviceUnitPath(d); err == nil {
			if _, err := os.Stat(p); err == nil {
				return "qooq service uninstall && qooq service install"
			}
		}
	}
	return "qooq down && qooq up"
}

// daemonEnv is the environment a daemon is started with: this shell's, minus
// the qooq Cloud credentials — the daemons have no use for them, and the
// process runtime hands its environment on to repository code — plus extra.
func daemonEnv(base []string, extra ...[]string) []string {
	env := withoutCloudEnv(base)
	for _, e := range extra {
		env = append(env, e...)
	}
	return env
}
