package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// writeSecretFile replaces path with whatever fill writes, readable by its
// owner only (0600), and never leaves anything half-written behind.
//
// The data goes to a temporary file in the same directory — created with
// O_EXCL so it cannot be a pre-planted file or link, and 0600 from the first
// byte — and is renamed over path only once fill and the close succeed. On any
// failure the temporary file is removed and an existing path is untouched.
//
// A path that is a symlink is refused: following it would write a secret
// wherever the link points, and renaming over it would silently replace the
// link. An existing target with looser permissions ends up 0600.
func writeSecretFile(path string, fill func(io.Writer) error) error {
	return writeFileAtomic(path, 0o600, fill)
}

// writeFileAtomic is writeSecretFile with an explicit mode, for files that
// are not secrets themselves but must not be torn (a user's config file).
func writeFileAtomic(path string, perm os.FileMode, fill func(io.Writer) error) error {
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symbolic link; refusing to write through it (remove the link or name a regular file)", path)
		}
		if fi.IsDir() {
			return fmt.Errorf("%s is a directory", path)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	dir, base := filepath.Dir(path), filepath.Base(path)
	var f *os.File
	var tmp string
	for i := 0; ; i++ {
		var rnd [6]byte
		if _, err := rand.Read(rnd[:]); err != nil {
			return err
		}
		tmp = filepath.Join(dir, "."+base+"-"+hex.EncodeToString(rnd[:])+".tmp")
		var err error
		f, err = os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrExist) || i >= 5 {
			return err
		}
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(tmp)
		}
	}()
	// The create mode is filtered by the umask; say it again.
	if err := f.Chmod(perm); err != nil {
		return err
	}
	if err := fill(f); err != nil {
		return err
	}
	// On disk before it replaces anything: a crash after the rename must not
	// leave an empty file where the previous good one was.
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	ok = true
	return nil
}

// writeSecretBytes is writeSecretFile for data already in memory.
func writeSecretBytes(path string, data []byte) error {
	return writeSecretFile(path, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
}

// writeBackupOutput is where `qooq system backup` and `qooq watch backup`
// send a snapshot. "-" is stdout. A path that leads to something other than a
// regular file — /dev/stdout, a named pipe, a terminal — is written to as it
// is, since there is no file there to replace or to leave half-written; that
// is how a backup was piped before the snapshot was written safely, and the
// link check below would otherwise refuse /dev/stdout. Everything else goes
// through writeSecretFile.
//
// It reports whether the snapshot went to a stream, so the caller does not
// print "written to" into the same stream.
func writeBackupOutput(path string, stdout io.Writer, fill func(io.Writer) error) (stream bool, err error) {
	if path == "-" {
		return true, fill(stdout)
	}
	if fi, err := os.Stat(path); err == nil && !fi.Mode().IsRegular() && !fi.IsDir() {
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			return true, err
		}
		if err := fill(f); err != nil {
			f.Close()
			return true, err
		}
		return true, f.Close()
	}
	return false, writeSecretFile(path, fill)
}
