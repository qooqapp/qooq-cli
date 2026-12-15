package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/qooqapp/qooq/pkg/controlclient"
)

// The service ends a followed log after a while (and caps how many an
// account may hold open), so `logs -f` reconnects when the stream ends on
// its own; only Ctrl-C ends the command. A reconnect asks for the last line
// only and drops it when it is the one printed last, so the seam neither
// repeats a page of output nor shows a line twice.

// Waits between reconnects. A stream that ends right after it opened (the
// app stopped, the service is restarting) backs off instead of spinning.
var (
	logReconnectMin = time.Second
	logReconnectMax = 30 * time.Second
	logStableAfter  = 10 * time.Second
)

type openLogs func(ctx context.Context, tail int) (io.ReadCloser, error)

func followLogs(ctx context.Context, out, errOut io.Writer, open openLogs, tail int) error {
	var last string
	wait := logReconnectMin
	for first := true; ; first = false {
		n := tail
		if !first {
			n = 1
		}
		rc, err := open(ctx, n)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		opened := time.Now()
		skip := !first && last != ""
		sc := bufio.NewScanner(rc)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			line := sc.Text()
			if skip {
				skip = false
				if line == last {
					continue
				}
			}
			last = line
			if _, err := fmt.Fprintln(out, line); err != nil {
				rc.Close()
				return err
			}
		}
		rc.Close()
		if ctx.Err() != nil {
			return nil
		}
		if time.Since(opened) >= logStableAfter {
			wait = logReconnectMin
		}
		fmt.Fprintln(errOut, "(log stream ended by the server; reconnecting)")
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
		wait = min(wait*2, logReconnectMax)
	}
}

// explainLogs turns the stream limit into something to act on before
// falling back to the usual server message.
func (o *projectOpts) explainLogs(err error) error {
	if err != nil && controlclient.StatusCode(err) == http.StatusTooManyRequests {
		return fmt.Errorf("too many log streams are open for this account; stop another `qooq project logs -f` and try again")
	}
	return o.explain(err)
}
