// Command qooq is the CLI client for the qooq daemon. It talks to qooqd only
// through pkg/client (the REST SDK); it never touches Docker or the store.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/qooqapp/qooq/pkg/client"
)

// defaultAddr is the daemon base URL; overridable with --addr or QOOQ_ADDR.
const defaultAddr = "http://127.0.0.1:7777"

var addr, token string

// newClient talks to qooqd. With no --token / QOOQ_TOKEN it uses the token
// `qooq up` keeps in $QOOQ_HOME/token, but only for a loopback --addr.
func newClient() *client.Client { return client.New(addr, client.WithToken(tokenFor(addr, token))) }

// version is injected at build time with -ldflags -X main.version (see the
// Makefile and .goreleaser.yaml). "dev" is the honest answer for a binary
// built straight from a working tree.
//
// It is declared here rather than shared with the qooq module because
// internal/ packages cannot cross a module boundary — and this binary is
// released on its own schedule anyway, so its version is genuinely its own.
var version = "dev"

func main() {
	if err := newRootCmd().Execute(); err != nil {
		var code exitCode
		if errors.As(err, &code) {
			os.Exit(int(code))
		}
		prefix := "error:"
		if colorAllowed(os.Stderr) {
			prefix = ansiRed + prefix + ansiReset
		}
		fmt.Fprintln(os.Stderr, prefix, maskToken(err))
		if hint := unreachableHint(err); hint != "" {
			fmt.Fprintln(os.Stderr, hint)
		}
		os.Exit(1)
	}
}

// unreachableHint is the next step for an error that is a daemon not
// listening at all. Most commands pass the client's error through, and
// "dial tcp 127.0.0.1:7778: connect: connection refused" is accurate but does
// not say that the fix is one command.
func unreachableHint(err error) string {
	msg := err.Error()
	if !strings.Contains(msg, "connection refused") || strings.Contains(msg, "qooq up") {
		return ""
	}
	// Only for this machine's daemons: a remote server refusing is not
	// something `qooq up` here fixes.
	if !strings.Contains(msg, "127.0.0.1:") && !strings.Contains(msg, "localhost:") && !strings.Contains(msg, "[::1]:") {
		return ""
	}
	return "  nothing is listening there — start qooq with `qooq up` (`qooq status` shows what is running)"
}

func newRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:           "qooq",
		Short:         "qooq — Component-as-a-Service CLI",
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	envAddr := os.Getenv("QOOQ_ADDR")
	if envAddr == "" {
		envAddr = defaultAddr
	}
	root.PersistentFlags().StringVar(&addr, "addr", envAddr, "qooqd base URL")
	root.PersistentFlags().StringVar(&token, "token", "", "bearer token for qooqd API (default: QOOQ_TOKEN env, else $QOOQ_HOME/token for a loopback --addr)")
	// The env value goes into the variable, not the flag's default: cobra
	// prints a flag's default in every --help, and a default read from the
	// environment printed the token itself. --token still overrides this
	// when the flags are parsed.
	token = os.Getenv("QOOQ_TOKEN")

	// The daemons are released from another repo, so the CLI's own number
	// alone reads like "not updated" right after an upgrade.
	cobra.AddTemplateFunc("daemonVersion", daemonVersionLine)
	root.SetVersionTemplate("qooq version {{.Version}}\n{{daemonVersion}}")

	root.AddCommand(upCmd(), downCmd(), statusCmd(), systemCmd(), componentCmd(), groupCmd(), imageCmd(), watchCmd(), stackCmd(), composeCmd(), skillCmd(), serviceCmd(), manifestCmd(), initCmd(), authCmd(), projectCmd(), deployDirCmd(), secretCmd(), configCmd(), mcpCmd(), shareCmd(), snapshotCmd(), detectorCmd())
	return root
}

// daemonVersionLine is the qooqd version line for --version, or nothing when
// no qooqd answers at --addr within a second.
func daemonVersionLine() string {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	v, err := client.New(addr, client.WithToken(tokenFor(addr, token)), client.WithTimeout(time.Second)).Version(ctx)
	if err != nil || v.Version == "" {
		return ""
	}
	return fmt.Sprintf("qooqd version %s (%s)\n", v.Version, addr)
}
