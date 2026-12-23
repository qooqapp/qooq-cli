package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/qooqapp/qooq/pkg/buildctx"
)

// maxUploadBytes is the most qooq Cloud accepts, compressed. The server
// enforces it too; checking here means a too-big directory is refused before
// the first byte leaves the machine.
const maxUploadBytes = 100 << 20

// uploadLimit is what is actually compared against; a var only so a test can
// lower it instead of building a 100 MB archive.
var uploadLimit int64 = maxUploadBytes

// The build service's other two limits (internal/watcher/untar.go), checked
// here for the same reason: a project that compresses well but unpacks huge —
// text data, a vendored dependency tree — used to upload in full and then be
// refused with a message about the compressed size it was well under. Vars so
// tests can lower them.
var (
	unpackedLimit  int64 = 500 << 20
	fileCountLimit       = 50_000
)

// Directories and files left out of a directory that is not a git repository
// (and, besides these, anything that looks like a secret: see looksSecret).
// In a git repository .gitignore decides instead, which is the rule people
// already know.
var defaultExcludedDirs = map[string]bool{
	".git": true, "node_modules": true, ".venv": true, "__pycache__": true,
}

var defaultExcludedFiles = map[string]bool{".DS_Store": true}

// fileSet is what `qooq deploy` is about to send.
type fileSet struct {
	Files []string // slash-separated, relative to the directory, sorted
	// EnvSkipped are the .env* files that were left out on purpose.
	EnvSkipped []string
	// SecretSkipped are the other files left out because they look like
	// secrets (keys, certificates, tool credentials, service-account keys);
	// only outside a git repository.
	SecretSkipped []string
	// SecretWarned are files that match a secret pattern but were kept,
	// because in a git repository .gitignore decides what is sent. The person
	// should know they are going up.
	SecretWarned []string
}

// isEnvFile: a secrets file by convention. Anything whose basename starts with
// ".env" — .env, .env.local, .env.production — and, knowingly, .env.example
// too: the rule is one a person can hold in their head.
func isEnvFile(rel string) bool {
	return strings.HasPrefix(filepath.Base(rel), ".env")
}

// maxSecretSniffBytes caps how much of a .json file is read to decide whether
// it is a Google service-account key; those are about 2.4 KB.
const maxSecretSniffBytes = 64 << 10

// isSecretFileName: files whose name alone says "credential" — private keys,
// certificate bundles, tool login files, kubeconfigs. Matched on the basename.
func isSecretFileName(rel string) bool {
	base := strings.ToLower(filepath.Base(rel))
	switch base {
	case ".npmrc", ".pypirc", ".netrc", "kubeconfig":
		return true
	}
	for _, ext := range []string{".pem", ".key", ".p12", ".pfx", ".kubeconfig"} {
		if strings.HasSuffix(base, ext) {
			return true
		}
	}
	for _, p := range []string{"id_rsa", "id_ed25519", "id_ecdsa"} {
		if strings.HasPrefix(base, p) {
			return true
		}
	}
	return false
}

// isServiceAccountKey reports whether a small .json file looks like a Google
// service-account key: both the "service_account" type and a private key.
// Larger files are not read; a real key is a couple of kilobytes.
func isServiceAccountKey(dir, rel string) bool {
	if !strings.HasSuffix(strings.ToLower(rel), ".json") {
		return false
	}
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() || fi.Size() > maxSecretSniffBytes {
		return false
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return false
	}
	var k struct {
		Type       string `json:"type"`
		PrivateKey string `json:"private_key"`
	}
	if json.Unmarshal(data, &k) != nil {
		return false
	}
	return k.Type == "service_account" && k.PrivateKey != ""
}

// looksSecret is the name rules plus the service-account content check.
func looksSecret(dir, rel string) bool {
	return isSecretFileName(rel) || isServiceAccountKey(dir, rel)
}

// gitCmd runs git in dir without the qooq Cloud credentials in its
// environment: a repository's config can make git run its own commands
// (core.fsmonitor, hooks).
func gitCmd(dir string, args ...string) *exec.Cmd {
	c := exec.Command("git", append([]string{"-C", dir}, args...)...)
	c.Env = withoutCloudEnv(os.Environ())
	return c
}

func isGitWorkTree(dir string) bool {
	out, err := gitCmd(dir, "rev-parse", "--is-inside-work-tree").Output()
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

// listFiles decides what gets uploaded.
func listFiles(dir string) (*fileSet, error) {
	var candidates []string
	var err error
	inGit := isGitWorkTree(dir)
	if inGit {
		candidates, err = gitFiles(dir)
	} else {
		candidates, err = walkFiles(dir)
	}
	if err != nil {
		return nil, err
	}

	var ign *ignoreRules
	if f, err := os.Open(filepath.Join(dir, ".qooqignore")); err == nil {
		ign = parseIgnore(f)
		f.Close()
	}

	set := &fileSet{}
	seen := map[string]bool{}
	for _, rel := range candidates {
		if seen[rel] {
			continue
		}
		seen[rel] = true
		// A tracked file that has since been deleted is still listed by git.
		if _, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(rel))); err != nil {
			continue
		}
		if ign.Ignored(rel) {
			continue
		}
		if isEnvFile(rel) {
			set.EnvSkipped = append(set.EnvSkipped, rel)
			continue
		}
		if looksSecret(dir, rel) {
			if inGit {
				// .gitignore decides in a repository; say what is going up.
				set.SecretWarned = append(set.SecretWarned, rel)
			} else {
				set.SecretSkipped = append(set.SecretSkipped, rel)
				continue
			}
		}
		set.Files = append(set.Files, rel)
	}
	sort.Strings(set.Files)
	sort.Strings(set.EnvSkipped)
	sort.Strings(set.SecretSkipped)
	sort.Strings(set.SecretWarned)
	return set, nil
}

// gitFiles: tracked plus untracked-but-not-ignored. This is "what .gitignore
// lets through", so a node_modules the project already ignores never goes up.
func gitFiles(dir string) ([]string, error) {
	out, err := gitCmd(dir, "ls-files", "-co", "--exclude-standard", "-z").Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-files in %s: %w", dir, err)
	}
	var files []string
	for _, p := range bytes.Split(out, []byte{0}) {
		if len(p) > 0 {
			files = append(files, filepath.ToSlash(string(p)))
		}
	}
	return files, nil
}

func walkFiles(dir string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != dir && defaultExcludedDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if defaultExcludedFiles[d.Name()] {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		// Symlinks (to files or directories alike) are listed as themselves;
		// WalkDir does not follow them.
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	return files, err
}

// packed is a tar.gz on disk, ready to send.
type packed struct {
	Path       string
	Compressed int64
	Raw        int64
	Count      int
	Largest    []fileSize
}

type fileSize struct {
	Path string
	Size int64
}

// checkBeforePacking refuses a file set over the unpacked-size or file-count
// limit, before any time is spent compressing it. The message lists what to
// exclude: the largest files for size, the fullest directories for count.
func checkBeforePacking(dir string, files []string) error {
	if len(files) > fileCountLimit {
		counts := map[string]int{}
		for _, f := range files {
			top := f
			if i := strings.Index(f, "/"); i > 0 {
				top = f[:i] + "/"
			}
			counts[top]++
		}
		type dc struct {
			dir string
			n   int
		}
		var list []dc
		for d, n := range counts {
			list = append(list, dc{d, n})
		}
		sort.Slice(list, func(i, j int) bool { return list[i].n > list[j].n })
		if len(list) > 5 {
			list = list[:5]
		}
		var b strings.Builder
		fmt.Fprintf(&b, "the upload has %d files, over the %d limit. Where they are:\n", len(files), fileCountLimit)
		for _, d := range list {
			fmt.Fprintf(&b, "  %8d  %s\n", d.n, d.dir)
		}
		b.WriteString("exclude what the app does not need to run (dependencies are installed during the build) by adding it to a .qooqignore file")
		return errors.New(b.String())
	}
	var raw int64
	var sizes []fileSize
	for _, rel := range files {
		if info, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(rel))); err == nil && info.Mode().IsRegular() {
			raw += info.Size()
			sizes = append(sizes, fileSize{rel, info.Size()})
		}
	}
	if raw <= unpackedLimit {
		return nil
	}
	sort.Slice(sizes, func(i, j int) bool { return sizes[i].Size > sizes[j].Size })
	if len(sizes) > 5 {
		sizes = sizes[:5]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "the upload is %s before compression, over the %s limit. Largest files:\n", humanSize(raw), humanSize(unpackedLimit))
	for _, f := range sizes {
		fmt.Fprintf(&b, "  %10s  %s\n", humanSize(f.Size), f.Path)
	}
	b.WriteString("exclude what the app does not need to run by adding it to a .qooqignore file")
	return errors.New(b.String())
}

// pack writes the files into a temporary tar.gz. The caller removes Path.
func pack(dir string, files []string) (*packed, error) {
	tmp, err := os.CreateTemp("", "qooq-deploy-*.tar.gz")
	if err != nil {
		return nil, err
	}
	p := &packed{Path: tmp.Name(), Count: len(files)}
	ok := false
	defer func() {
		if !ok {
			os.Remove(p.Path)
		}
	}()

	for _, rel := range files {
		if info, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(rel))); err == nil && info.Mode().IsRegular() {
			p.Raw += info.Size()
			p.Largest = append(p.Largest, fileSize{rel, info.Size()})
		}
	}
	sort.Slice(p.Largest, func(i, j int) bool { return p.Largest[i].Size > p.Largest[j].Size })
	if len(p.Largest) > 5 {
		p.Largest = p.Largest[:5]
	}

	gz := gzip.NewWriter(tmp)
	if err := buildctx.TarFiles(dir, files, gz); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := gz.Close(); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	info, err := os.Stat(p.Path)
	if err != nil {
		return nil, err
	}
	p.Compressed = info.Size()
	ok = true
	return p, nil
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

// tooLargeMessage names the biggest files, because "too large" alone leaves
// the person to find out which directory they forgot to exclude.
func (p *packed) tooLargeMessage() string {
	var b strings.Builder
	fmt.Fprintf(&b, "the upload is %s compressed, over the %s limit. Largest files:\n", humanSize(p.Compressed), humanSize(uploadLimit))
	for _, f := range p.Largest {
		fmt.Fprintf(&b, "  %10s  %s\n", humanSize(f.Size), f.Path)
	}
	b.WriteString("exclude what the app does not need to run by adding it to a .qooqignore file")
	return b.String()
}
