package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/qooqapp/qooq/pkg/client"
	"github.com/spf13/cobra"
)

// shareCmd gives a running app a temporary public HTTPS address through a
// Cloudflare quick tunnel, for as long as the command runs.
//
// It is a foreground command on purpose: the address exists exactly while the
// terminal shows it, and Ctrl-C (or --for) is the only way it ends. A tunnel
// left running in the background is an app published to the internet that
// nobody remembers publishing.
func shareCmd() *cobra.Command {
	var forDur time.Duration
	cmd := &cobra.Command{
		Use:   "share <name>",
		Short: "Give a running app a temporary public HTTPS address (Ctrl-C to stop)",
		Long: `Give a running app a temporary public address, so someone outside your
network can open it. Anyone with the address can reach the app while this
command runs; it stops when you press Ctrl-C, or after --for.

It uses a Cloudflare quick tunnel: no account is needed, the address is a
random https://<words>.trycloudflare.com, and it changes every time. Install
cloudflared first (macOS: brew install cloudflared; other systems:
https://developers.cloudflare.com/cloudflare-one/connections/connect-networks/downloads/).`,
		Example: `  qooq share my-app
  qooq share my-app --for 30m`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := resolve(cmd, args[0])
			if err != nil {
				return err
			}
			if c.Phase != "Running" {
				return fmt.Errorf("%s is %s, not running: start it first (qooq watch start %s)", c.Name, c.Phase, c.Name)
			}
			origin, host, err := shareOrigin(c)
			if err != nil {
				return err
			}
			bin, err := exec.LookPath("cloudflared")
			if err != nil {
				return errors.New("cloudflared is not installed. Install it (macOS: brew install cloudflared; others: " +
					"https://developers.cloudflare.com/cloudflare-one/connections/connect-networks/downloads/) and run this again")
			}
			return runShare(cmd.Context(), bin, c.Name, origin, host, forDur, os.Stdout)
		},
	}
	cmd.Flags().DurationVar(&forDur, "for", 0, "stop sharing after this long, e.g. 30m (default: until Ctrl-C)")
	return cmd
}

// shareOrigin is where the tunnel sends requests: a published host port when
// the app has one, otherwise the ingress proxy on this machine with the app's
// <name>.localhost as the Host header (which is how the proxy picks the app).
func shareOrigin(c *client.ComponentResponse) (origin, hostHeader string, err error) {
	for _, p := range c.Ports {
		if p.HostPort > 0 && (p.Protocol == "" || p.Protocol == "tcp") {
			return "http://127.0.0.1:" + strconv.Itoa(p.HostPort), "", nil
		}
	}
	for _, e := range c.Endpoints {
		u, perr := url.Parse(e)
		if perr != nil || !strings.HasSuffix(u.Hostname(), ".localhost") {
			continue
		}
		origin = "http://127.0.0.1"
		if u.Port() != "" {
			origin += ":" + u.Port()
		}
		return origin, u.Hostname(), nil
	}
	return "", "", fmt.Errorf("%s has no address outside its container, so there is nothing to share: "+
		"publish a port in qooq.yaml (run.ports: [\"auto:<port>\"]) and deploy again", c.Name)
}

var quickTunnelURL = regexp.MustCompile(`https://[a-z0-9-]+\.trycloudflare\.com`)

func runShare(ctx context.Context, bin, name, origin, host string, forDur time.Duration, out io.Writer) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	if forDur > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, forDur)
		defer cancel()
	}

	args := []string{"tunnel", "--no-autoupdate", "--url", origin}
	if host != "" {
		args = append(args, "--http-host-header", host)
	}
	tun := exec.Command(bin, args...)
	logs, err := tun.StderrPipe()
	if err != nil {
		return err
	}
	tun.Stdout = io.Discard
	fmt.Fprintf(out, "opening a public tunnel to %s ...\n", name)
	if err := tun.Start(); err != nil {
		return fmt.Errorf("start cloudflared: %w", err)
	}

	found := make(chan string, 1)
	var tail []string // the last lines, for when it exits without an address
	scanned := make(chan struct{})
	go func() {
		defer close(scanned)
		sc := bufio.NewScanner(logs)
		for sc.Scan() {
			line := sc.Text()
			if len(tail) == 20 {
				tail = tail[1:]
			}
			tail = append(tail, line)
			if u := quickTunnelURL.FindString(line); u != "" {
				select {
				case found <- u:
				default:
				}
			}
		}
	}()
	exited := make(chan error, 1)
	// Wait only after the output is read to the end: Wait closes the pipe, and
	// tail is only safe to read once the scanner is done with it.
	go func() { <-scanned; exited <- tun.Wait() }()

	for {
		select {
		case u := <-found:
			// Printed only once public DNS has the new name. Opened sooner,
			// the lookup fails and this machine's resolver remembers that
			// failure for minutes, so the address seems broken here while it
			// works everywhere else.
			if !waitPublished(ctx, u, 30*time.Second) && ctx.Err() == nil {
				fmt.Fprintln(out, "(the address is not in public DNS yet; if it does not open, try again in a minute)")
			}
			fmt.Fprintf(out, "\nshared: %s\n\n", u)
			fmt.Fprintf(out, "Anyone with this address can reach %s until you stop sharing.\n", name)
			// Seen on a real machine: the tunnel answered through public DNS
			// while the machine's own resolver (a VPN's DNS and two servers it
			// could not reach) kept failing the brand-new name for minutes.
			fmt.Fprintln(out, "A new address can take a minute to open on this machine; other devices usually open it at once.")
			if forDur > 0 {
				fmt.Fprintf(out, "Stops in %s, or press Ctrl-C.\n", forDur)
			} else {
				fmt.Fprintln(out, "Press Ctrl-C to stop.")
			}
			found = nil // keep waiting for the end, not for another address
		case err := <-exited:
			if found != nil {
				why := ""
				for _, l := range tail {
					if strings.Contains(l, "status 429") {
						// Account-less tunnels are rate limited per network,
						// and the raw line reads like a fault in qooq.
						why = "Cloudflare is limiting how often this network can open quick tunnels; try again in a while.\n"
					}
				}
				return fmt.Errorf("%scloudflared exited before giving an address (%v):\n  %s", why, err, strings.Join(tail, "\n  "))
			}
			fmt.Fprintln(out, "stopped sharing (the tunnel closed)")
			return nil
		case <-ctx.Done():
			_ = tun.Process.Signal(os.Interrupt)
			select {
			case <-exited:
			case <-time.After(5 * time.Second):
				_ = tun.Process.Kill()
				<-exited
			}
			fmt.Fprintf(out, "\nstopped sharing %s: the address no longer works\n", name)
			return nil
		}
	}
}

// shareLookup reports whether host resolves on a public DNS server. It asks
// 1.1.1.1 directly rather than the system resolver: asking the system one
// before the name exists is what makes it cache the failure. A var so tests
// can answer without the network.
var shareLookup = func(ctx context.Context, host string) bool {
	r := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, "1.1.1.1:53")
	}}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	addrs, err := r.LookupHost(ctx, host)
	return err == nil && len(addrs) > 0
}

// waitPublished polls shareLookup until the URL's host resolves, ctx ends or
// limit passes. It reports whether the host resolved.
func waitPublished(ctx context.Context, rawURL string, limit time.Duration) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	deadline := time.Now().Add(limit)
	for {
		if shareLookup(ctx, u.Hostname()) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(time.Second):
		}
	}
}
