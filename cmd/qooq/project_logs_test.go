package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/qooqapp/qooq/pkg/controlclient"
)

func TestFollowLogsReconnectsWithoutRepeating(t *testing.T) {
	old := logReconnectMin
	logReconnectMin = time.Millisecond
	t.Cleanup(func() { logReconnectMin = old })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	streams := []string{"a\nb\n", "b\nc\n", "d\n"}
	var tails []int
	open := func(_ context.Context, tail int) (io.ReadCloser, error) {
		tails = append(tails, tail)
		if len(streams) == 0 {
			cancel()
			return nil, context.Canceled
		}
		s := streams[0]
		streams = streams[1:]
		return io.NopCloser(strings.NewReader(s)), nil
	}
	var out, errOut bytes.Buffer
	if err := followLogs(ctx, &out, &errOut, open, 200); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "a\nb\nc\nd\n" {
		t.Errorf("output = %q", got)
	}
	if len(tails) != 4 || tails[0] != 200 || tails[1] != 1 || tails[2] != 1 {
		t.Errorf("tails = %v, want 200 then 1", tails)
	}
	if !strings.Contains(errOut.String(), "reconnecting") {
		t.Errorf("no reconnect notice on stderr: %q", errOut.String())
	}
}

func TestFollowLogsTooManyStreams(t *testing.T) {
	o := &projectOpts{}
	err := o.explainLogs(&controlclient.APIError{StatusCode: 429, Message: "too_many_log_streams: limit reached"})
	if err == nil || !strings.Contains(err.Error(), "too many log streams") {
		t.Fatalf("err = %v", err)
	}
	if o.explainLogs(nil) != nil {
		t.Error("nil error should stay nil")
	}
	if !errors.Is(o.explainLogs(io.EOF), io.EOF) {
		t.Error("other errors should pass through")
	}
}
