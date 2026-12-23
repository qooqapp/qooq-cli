package main

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

// The minimal ("simple") terminal form for the commands a newcomer runs first:
// up, status, init, manifest validate. It is the same choice `qooq deploy`
// makes, resolved by the same code (deployOutputMode, newDeployUI), with one
// difference in what counts as "a terminal": here it is stdout, because that
// is where these commands write. Piped or redirected stdout, and -v or
// QOOQ_OUTPUT=detailed on a terminal, give the lines they have always given,
// byte for byte; scripts, agents and the skill read those.

// addVerboseFlag gives a command the same -v that `qooq deploy` has.
func addVerboseFlag(cmd *cobra.Command) {
	cmd.Flags().BoolP("verbose", "v", false, "on a terminal, show every detail (default: QOOQ_OUTPUT, else qooq config set output, else a short summary); piped output is the same either way")
}

// newTermUI resolves the output form for cmd's stdout. simple is true only on
// a terminal in simple mode: the one case that gets the minimal output.
// skipWarning is a mode warning the caller has already printed.
func newTermUI(cmd *cobra.Command, skipWarning string) (u *deployUI, simple bool) {
	mode, warning := deployOutputMode(cmd)
	u = newDeployUI(cmd.OutOrStdout(), mode)
	if u.tty && warning != "" && warning != skipWarning {
		fmt.Fprintln(cmd.ErrOrStderr(), "warning: "+warning)
	}
	return u, u.tty && !u.detailed
}

// mark is the ✓ / ✗ / ! column; kind is "ok", "fail" or anything else (warn).
func (u *deployUI) mark(kind string) string { return markWith(kind, u.color) }

// markWith is mark with colour decided by the caller, for lines that go to a
// different stream than the one the deployUI was built for.
func markWith(kind string, color bool) string {
	code, sym := ansiYellow, "!"
	switch kind {
	case "ok":
		code, sym = ansiGreen, "✓"
	case "fail":
		code, sym = ansiRed, "✗"
	}
	if !color {
		return sym
	}
	return code + sym + ansiReset
}

// markLine prints "<mark> text".
func (u *deployUI) markLine(kind, text string) { u.println(u.mark(kind) + " " + text) }

// markRow prints a status row whose second column lines up: "✓ docker        running".
func (u *deployUI) markRow(kind, name, text string) {
	u.println(fmt.Sprintf("%s %-14s %s", u.mark(kind), name, text))
}

// oneLine joins the lines of a multi-line message into one.
func oneLine(s string) string {
	var parts []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			parts = append(parts, l)
		}
	}
	return strings.Join(parts, " ")
}
