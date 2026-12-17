package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/qooqapp/qooq/pkg/watcherclient"
)

// fakeUploadWatcher is the slice of qooq-watcher a local deploy talks to: one
// target, created by POST, fed by PUT .../source, read by GET.
type fakeUploadWatcher struct {
	mu        sync.Mutex
	target    *watcherclient.TargetResponse
	created   *watcherclient.CreateTargetRequest
	uploaded  []string // file names in the last archive
	uploads   int
	buildDone bool
	// unchanged makes the next upload answer "nothing to build", the way
	// the watcher does for content it has already seen.
	unchanged bool
	// staleReads is how many reads after an upload still describe the
	// previous build, the way the target does until the sweep picks it up.
	staleReads int
	// failWith makes the build fail with this LastBuildError; buildLog is
	// what GET .../build-log answers (404 when empty).
	failWith string
	buildLog string
}

func (f *fakeUploadWatcher) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/targets":
			var req watcherclient.CreateTargetRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("create body: %v", err)
			}
			f.created = &req
			ns := "default"
			if len(req.DeploySpec) > 0 {
				var spec map[string]string
				_ = json.Unmarshal(req.DeploySpec, &spec)
				ns = spec["namespace"]
			}
			f.target = &watcherclient.TargetResponse{Name: req.Name, DeployMode: req.DeployMode, ComponentName: req.ComponentName, Namespace: ns, LastBuildStatus: "never"}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(f.target)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/build-log"):
			if f.buildLog == "" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"no build log: this target has not been built yet"}`))
				return
			}
			_, _ = w.Write([]byte(f.buildLog))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/targets/"):
			if f.target == nil || r.URL.Path != "/v1/targets/"+f.target.Name {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"target not found"}`))
				return
			}
			if f.buildDone && f.staleReads > 0 {
				f.staleReads--
				_ = json.NewEncoder(w).Encode(f.target)
				return
			}
			if f.buildDone && f.failWith != "" {
				f.target.LastBuildStatus = "failed"
				f.target.BuildGeneration = 1
				f.target.LastBuildError = f.failWith
				_ = json.NewEncoder(w).Encode(f.target)
				return
			}
			if f.buildDone {
				f.target.LastBuildStatus = "success"
				f.target.BuildGeneration = 1
				f.target.ComponentPhase = "Running"
				f.target.Endpoints = []string{"http://192.168.0.5:19001"}
			}
			_ = json.NewEncoder(w).Encode(f.target)
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/source"):
			f.uploads++
			f.uploaded = tarNames(t, r.Body)
			if f.unchanged {
				w.WriteHeader(http.StatusAccepted)
				_ = json.NewEncoder(w).Encode(watcherclient.UploadSourceResponse{Revision: "abc1234def", BuildGeneration: 1})
				return
			}
			f.buildDone = true
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(watcherclient.UploadSourceResponse{Revision: "abc1234def", BuildGeneration: 0, BuildQueued: true})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusTeapot)
		}
	})
}

func tarNames(t *testing.T, body io.Reader) []string {
	gz, err := gzip.NewReader(body)
	if err != nil {
		t.Fatalf("upload is not gzip: %v", err)
	}
	tr := tar.NewReader(gz)
	var names []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return names
		}
		if err != nil {
			t.Fatalf("upload is not a tar: %v", err)
		}
		names = append(names, h.Name)
	}
}

func runLocalDeployCmd(t *testing.T, addr, dir string, args ...string) (string, string, error) {
	t.Helper()
	pollEvery = 5 * time.Millisecond
	saved := watcherAddr
	t.Cleanup(func() { watcherAddr = saved })
	cmd := deployDirCmd()
	var out, errs bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errs)
	cmd.SetArgs(append([]string{dir, "--watcher-addr", addr}, args...))
	err := cmd.ExecuteContext(context.Background())
	return out.String(), errs.String(), err
}

func TestLocalDeployCreatesAnUploadTargetAndPrintsTheURL(t *testing.T) {
	f := &fakeUploadWatcher{}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"index.html": "<h1>hi</h1>", ".env": "SECRET=1"})

	out, errs, err := runLocalDeployCmd(t, srv.URL, dir, "--name", "site", "--timeout", "2s")
	if err != nil {
		t.Fatalf("deploy: %v\n%s", err, errs)
	}
	if f.created == nil || f.created.DeployMode != "upload" || f.created.ComponentName != "site" || f.created.Name != "site" {
		t.Fatalf("created %+v, want an upload target named site", f.created)
	}
	if !f.created.PublishDetectedPorts {
		t.Fatalf("a local deploy must publish the detected port, or it comes up with no URL")
	}
	if len(f.created.DeploySpec) != 0 {
		t.Fatalf("default namespace should send no deploy_spec, got %s", f.created.DeploySpec)
	}
	joined := strings.Join(f.uploaded, ",")
	if !strings.Contains(joined, "index.html") || strings.Contains(joined, ".env") {
		t.Fatalf("uploaded %v: want index.html and never .env", f.uploaded)
	}
	if !strings.Contains(errs, "deployed: http://192.168.0.5:19001") || !strings.Contains(out, "http://192.168.0.5:19001") {
		t.Fatalf("URL not reported:\nstdout: %s\nstderr: %s", out, errs)
	}
	if !strings.Contains(errs, "not uploading 1 env file") {
		t.Fatalf("the skipped .env is not mentioned: %s", errs)
	}
}

func TestLocalDeployRefusesAGitTargetBeforeUploading(t *testing.T) {
	f := &fakeUploadWatcher{target: &watcherclient.TargetResponse{Name: "site", DeployMode: "source", RepoURL: "file:///repo.git"}}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"index.html": "x"})

	_, _, err := runLocalDeployCmd(t, srv.URL, dir, "--name", "site")
	if err == nil || !strings.Contains(err.Error(), "file:///repo.git") || !strings.Contains(err.Error(), "--name") {
		t.Fatalf("err = %v, want a refusal naming the repository and --name", err)
	}
	if f.uploads != 0 {
		t.Fatalf("uploaded %d times to a git target", f.uploads)
	}
}

func TestLocalDeploySaysToRunQooqUpWhenNothingListens(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := "http://" + ln.Addr().String()
	ln.Close() // a port nothing answers on

	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"index.html": "x"})
	_, _, err = runLocalDeployCmd(t, addr, dir, "--name", "site")
	if err == nil || !strings.Contains(err.Error(), "qooq up") {
		t.Fatalf("err = %v, want it to say `qooq up`", err)
	}
}

func TestLocalDeployInANamespace(t *testing.T) {
	f := &fakeUploadWatcher{}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"index.html": "x"})

	if _, errs, err := runLocalDeployCmd(t, srv.URL, dir, "--name", "api", "-n", "shop", "--timeout", "2s"); err != nil {
		t.Fatalf("deploy: %v\n%s", err, errs)
	}
	if f.created == nil || f.created.Name != "shop_api" || f.created.ComponentName != "api" {
		t.Fatalf("created %+v, want target shop_api for component api", f.created)
	}
	if !strings.Contains(string(f.created.DeploySpec), `"namespace":"shop"`) {
		t.Fatalf("deploy_spec %s does not carry the namespace", f.created.DeploySpec)
	}
}

// The output names where the upload went, and when nothing was built, which
// revision is online and whether it is this content.
func TestLocalDeployUnchangedNamesTheRevision(t *testing.T) {
	cases := []struct {
		name, deployed, lastErr string
		want, notWant           []string
	}{
		{"same as deployed", "abc1234def", "",
			[]string{"revision abc1234, the one already deployed", "--force"}, []string{"failed"}},
		{"failed before", "0ld0000aaa", "container exited with code 1\nmore",
			[]string{"revision abc1234, which failed to deploy before", "revision 0ld0000 is still the one serving", "(container exited with code 1)"},
			[]string{"already deployed", "more"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := &fakeUploadWatcher{unchanged: true, target: &watcherclient.TargetResponse{
				Name: "site", DeployMode: "upload", ComponentName: "site", Namespace: "default",
				LastBuildStatus: "success", LastCommit: c.deployed, LastBuildError: c.lastErr,
				Endpoints: []string{"http://192.168.0.5:19001"},
			}}
			srv := httptest.NewServer(f.handler(t))
			defer srv.Close()
			dir := t.TempDir()
			writeFiles(t, dir, map[string]string{"index.html": "<h1>hi</h1>"})

			_, errs, err := runLocalDeployCmd(t, srv.URL, dir, "--name", "site", "--timeout", "2s")
			if err != nil {
				t.Fatalf("deploy: %v\n%s", err, errs)
			}
			if !strings.Contains(errs, "uploading to site on this machine (qooq-watcher at "+srv.URL+")") {
				t.Errorf("the destination is not named:\n%s", errs)
			}
			for _, w := range c.want {
				if !strings.Contains(errs, w) {
					t.Errorf("missing %q:\n%s", w, errs)
				}
			}
			for _, w := range c.notWant {
				if strings.Contains(errs, w) {
					t.Errorf("unexpected %q:\n%s", w, errs)
				}
			}
		})
	}
}

// Redeploying a target whose last build succeeded: until the new build
// starts, the target still reads "success". That is not printed as this
// upload's status.
func TestLocalDeployDoesNotShowThePreviousBuildsStatus(t *testing.T) {
	f := &fakeUploadWatcher{staleReads: 3, target: &watcherclient.TargetResponse{
		Name: "site", DeployMode: "upload", ComponentName: "site", Namespace: "default",
		LastBuildStatus: "success", LastCommit: "0ld0000aaa",
	}}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"index.html": "<h1>hi</h1>"})

	_, errs, err := runLocalDeployCmd(t, srv.URL, dir, "--name", "site", "--timeout", "2s")
	if err != nil {
		t.Fatalf("deploy: %v\n%s", err, errs)
	}
	var statuses []string
	for _, l := range strings.Split(errs, "\n") {
		if strings.HasPrefix(l, "status: ") {
			statuses = append(statuses, strings.TrimPrefix(l, "status: "))
		}
	}
	if len(statuses) != 2 || statuses[0] != "queued" || statuses[1] != "success" {
		t.Fatalf("statuses %v, want [queued success]\n%s", statuses, errs)
	}
}

// A failure with build output points at build-log; one without (it failed
// before building) must not, because build-log then answers "has not been
// built yet" — the dead end a newcomer hit.
func TestLocalDeployFailurePointsWhereTheReasonIs(t *testing.T) {
	for _, tc := range []struct {
		name, log, want, notWant string
	}{
		{"with build output", "Step 1/2 : FROM node\nThe command returned a non-zero code: 1\n", "qooq watch build-log site", "watch get"},
		{"without build output", "", "qooq watch get site", "build-log"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("QOOQ_HOME", "/qooq-home")
			f := &fakeUploadWatcher{failWith: "qooq.yaml: no build: section, and this project has no Dockerfile", buildLog: tc.log}
			srv := httptest.NewServer(f.handler(t))
			defer srv.Close()
			dir := t.TempDir()
			writeFiles(t, dir, map[string]string{"notes.txt": "x"})
			_, errs, err := runLocalDeployCmd(t, srv.URL, dir, "--name", "site", "--timeout", "2s")
			if err == nil {
				t.Fatal("a failed deploy must return an error")
			}
			if !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), tc.notWant) {
				t.Errorf("err = %v, want %q and not %q", err, tc.want, tc.notWant)
			}
			if !strings.Contains(errs, "no build: section") {
				t.Errorf("the reason itself was not printed: %s", errs)
			}
		})
	}
}

// A new version that built but crashed on start is rolled back by the watcher.
// The CLI must say so, show the app's output rather than the build log, and
// not present the old version's URL as this deploy's result.
func TestLocalDeployNewVersionCrashedOnStart(t *testing.T) {
	t.Setenv("QOOQ_HOME", "/qooq-home")
	f := &fakeUploadWatcher{
		failWith: "the new version (abc1234) did not start: exited with code 1; the previous version (9f8e7d6) was put back and is running" +
			crashLogMarker + "listening on :8080\nError: missing API_KEY",
		buildLog: "Step 1/2 : FROM node\nSuccessfully built\n",
	}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"notes.txt": "x"})
	out, errs, err := runLocalDeployCmd(t, srv.URL, dir, "--name", "site", "--timeout", "2s")
	if err == nil {
		t.Fatal("a crashed new version must return an error")
	}
	if !strings.Contains(errs, "built fine, but the new version crashed on start; the previous version is still serving") {
		t.Errorf("first line missing: %s", errs)
	}
	if !strings.Contains(errs, "Error: missing API_KEY") {
		t.Errorf("the app's own output was not printed: %s", errs)
	}
	if strings.Contains(errs, "Successfully built") || strings.Contains(err.Error(), "build-log") {
		t.Errorf("build log shown for a build that worked: %s / %v", errs, err)
	}
	// watch logs would show the rolled-back previous version, not the crash.
	if !strings.Contains(err.Error(), "qooq watch get site") {
		t.Errorf("err = %v, want a pointer to `qooq watch get site`", err)
	}
	if strings.Contains(out, "\nurl:      http") {
		t.Errorf("previous version's URL shown unlabelled: %s", out)
	}
}

func TestNewVersionCrashedIgnoresOtherFailures(t *testing.T) {
	for msg, want := range map[string]bool{
		"qooq.yaml: no build: section": false,
		"the new version (abc) did not start: x; there is no earlier version to go back to": true,
	} {
		if got, _ := newVersionCrashed(&watcherclient.TargetResponse{LastBuildError: msg}); got != want {
			t.Errorf("%q: got %v, want %v", msg, got, want)
		}
	}
}

// A watcher that dies mid-deploy (it took the upload, then stopped answering)
// is reported as that, with its log, not as "qooq is not running, run qooq up".
func TestLocalDeploySaysTheWatcherStoppedWhenItDiesMidDeploy(t *testing.T) {
	t.Setenv("QOOQ_HOME", "/qooq-home")
	f := &fakeUploadWatcher{}
	inner := f.handler(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		dead := f.buildDone
		f.mu.Unlock()
		if dead && r.Method == http.MethodGet {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		inner.ServeHTTP(w, r)
	}))
	defer srv.Close()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"index.html": "x"})

	_, _, err := runLocalDeployCmd(t, srv.URL, dir, "--name", "site", "--timeout", "2s")
	if err == nil || !strings.Contains(err.Error(), "stopped answering during the deploy") || !strings.Contains(err.Error(), "qooq-watcher.log") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "is not running on this machine") {
		t.Errorf("a watcher that just took the upload was running: %v", err)
	}
}

func TestPrintLocalLeavesOutTheURLOfAnAppThatIsNotRunning(t *testing.T) {
	var b bytes.Buffer
	_ = printLocal(&b, "", &watcherclient.TargetResponse{ComponentName: "site", LastBuildStatus: "failed", ComponentPhase: "Failed", Endpoints: []string{"http://site.localhost"}})
	if strings.Contains(b.String(), "url:") {
		t.Errorf("a failed app's URL was printed:\n%s", b.String())
	}
	b.Reset()
	_ = printLocal(&b, "", &watcherclient.TargetResponse{ComponentName: "site", LastBuildStatus: "failed", ComponentPhase: "Running", Endpoints: []string{"http://site.localhost"}})
	if !strings.Contains(b.String(), "url:") {
		t.Errorf("the previous version still serves; its URL should be shown:\n%s", b.String())
	}
}

// A deploy that failed because Docker is down gives the same machine-aware
// advice as `qooq up`, not just docker's "Is the docker daemon running?".
func TestLocalDeployWithDockerDownSaysHowToStartIt(t *testing.T) {
	saved := hostOS
	hostOS = "linux"
	t.Cleanup(func() { hostOS = saved })
	f := &fakeUploadWatcher{failWith: "build failed: the container runtime is not available: Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?"}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"index.html": "x"})
	_, _, err := runLocalDeployCmd(t, srv.URL, dir, "--name", "site", "--timeout", "2s")
	if err == nil || !strings.Contains(err.Error(), "sudo systemctl start docker") {
		t.Fatalf("err = %v, want the Linux advice", err)
	}
}
