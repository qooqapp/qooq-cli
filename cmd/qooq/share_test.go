package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/qooqapp/qooq/pkg/client"
)

func TestShareOriginPrefersAHostPort(t *testing.T) {
	c := &client.ComponentResponse{
		Name:      "web",
		Ports:     []client.PortSpec{{ContainerPort: 80, HostPort: 19001}},
		Endpoints: []string{"http://web.localhost", "http://192.0.2.10:19001"},
	}
	origin, host, err := shareOrigin(c)
	if err != nil || origin != "http://127.0.0.1:19001" || host != "" {
		t.Fatalf("got %q %q %v, want the host port and no Host header", origin, host, err)
	}
}

// Without a host port the app is only reachable through the ingress proxy,
// which picks the app by Host header.
func TestShareOriginGoesThroughTheProxyWithoutAHostPort(t *testing.T) {
	for _, tc := range []struct{ endpoint, origin string }{
		{"http://web.localhost", "http://127.0.0.1"},
		{"http://web.ns.localhost:8080", "http://127.0.0.1:8080"},
	} {
		c := &client.ComponentResponse{
			Name:      "web",
			Ports:     []client.PortSpec{{ContainerPort: 80}},
			Endpoints: []string{"http://web.192.0.2.10.nip.io", tc.endpoint},
		}
		origin, host, err := shareOrigin(c)
		u := strings.TrimPrefix(strings.Split(tc.endpoint, ":")[1], "//")
		if err != nil || origin != tc.origin || host != u {
			t.Fatalf("%s: got %q %q %v, want %q %q", tc.endpoint, origin, host, err, tc.origin, u)
		}
	}
}

func TestShareOriginRefusesAnAppWithNoOutsideAddress(t *testing.T) {
	c := &client.ComponentResponse{Name: "worker"}
	if _, _, err := shareOrigin(c); err == nil || !strings.Contains(err.Error(), "nothing to share") {
		t.Fatalf("err = %v, want it to say there is nothing to share", err)
	}
}

// fakeCloudflared writes a stand-in that logs like cloudflared does (to
// stderr) and records its arguments.
func fakeCloudflared(t *testing.T, body string) (bin, argsFile string) {
	t.Helper()
	dir := t.TempDir()
	argsFile = filepath.Join(dir, "args")
	bin = filepath.Join(dir, "cloudflared")
	script := "#!/bin/sh\necho \"$@\" > " + argsFile + "\n" + body
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, argsFile
}

// noNetworkLookup makes the public-DNS wait answer at once, so the tests
// neither need the network nor wait for it.
func noNetworkLookup(t *testing.T, resolves bool) *[]string {
	t.Helper()
	old := shareLookup
	var asked []string
	shareLookup = func(_ context.Context, host string) bool { asked = append(asked, host); return resolves }
	t.Cleanup(func() { shareLookup = old })
	return &asked
}

func TestRunSharePrintsTheAddressAndStopsAtTheDeadline(t *testing.T) {
	asked := noNetworkLookup(t, true)
	bin, argsFile := fakeCloudflared(t, `
echo "INF Requesting new quick Tunnel on trycloudflare.com..." >&2
echo "INF |  https://quiet-river-test.trycloudflare.com  |" >&2
trap 'exit 0' INT
while :; do sleep 0.1; done
`)
	var out bytes.Buffer
	start := time.Now()
	// Not much shorter: macOS scans a freshly written executable before its
	// first run, which can take most of a second.
	err := runShare(context.Background(), bin, "web", "http://127.0.0.1", "web.localhost", 3*time.Second, &out)
	if err != nil {
		t.Fatalf("runShare: %v\n%s", err, out.String())
	}
	if time.Since(start) > 10*time.Second {
		t.Fatalf("took %s: --for did not stop the tunnel", time.Since(start))
	}
	got := out.String()
	for _, want := range []string{"shared: https://quiet-river-test.trycloudflare.com", "Anyone with this address", "stopped sharing web"} {
		if !strings.Contains(got, want) {
			t.Errorf("output lacks %q:\n%s", want, got)
		}
	}
	if len(*asked) == 0 || (*asked)[0] != "quiet-river-test.trycloudflare.com" {
		t.Errorf("public DNS asked about %v, want the tunnel's host before printing it", *asked)
	}
	args, _ := os.ReadFile(argsFile)
	if !strings.Contains(string(args), "--url http://127.0.0.1 --http-host-header web.localhost") {
		t.Errorf("cloudflared args = %q, want the origin and the Host header", args)
	}
}

func TestRunShareReportsATunnelThatNeverCameUp(t *testing.T) {
	noNetworkLookup(t, true)
	bin, _ := fakeCloudflared(t, `
echo "ERR failed to request quick Tunnel: dial tcp: no route to host" >&2
exit 1
`)
	var out bytes.Buffer
	err := runShare(context.Background(), bin, "web", "http://127.0.0.1:19001", "", 0, &out)
	if err == nil || !strings.Contains(err.Error(), "no route to host") {
		t.Fatalf("err = %v, want cloudflared's own reason", err)
	}
	if strings.Contains(out.String(), "shared:") {
		t.Fatalf("printed an address it never got:\n%s", out.String())
	}
}

func TestRunShareExplainsARateLimit(t *testing.T) {
	noNetworkLookup(t, true)
	bin, _ := fakeCloudflared(t, `
echo "quick tunnel provisioning failed with status 429: [10000] Tunnelstore request failed" >&2
exit 1
`)
	err := runShare(context.Background(), bin, "web", "http://127.0.0.1:19001", "", 0, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "try again in a while") || !strings.Contains(err.Error(), "status 429") {
		t.Fatalf("err = %v, want a plain explanation and cloudflared's own line", err)
	}
}
