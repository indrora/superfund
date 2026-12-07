// Package fsutil holds small filesystem helpers shared across Superfund.
package fsutil

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
)

// WriteFileAtomic replaces path with data so that readers see either the old
// or the new contents, never a torn write.
//
// The data goes to a temp file in the same directory, is fsynced, and then
// renamed over path. If backup is true and path already exists, its previous
// contents are copied to path+".bak" first. os.Rename replaces the destination
// on Windows as well as on Unix.
func WriteFileAtomic(path string, data []byte, perm os.FileMode, backup bool) (err error) {
	if path == "" {
		return errors.New("fsutil: empty path")
	}
	dir := filepath.Dir(path)

	if backup {
		if err := copyFile(path, path+".bak", perm); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("fsutil: backup %s: %w", path, err)
		}
	}

	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("fsutil: create temp: %w", err)
	}
	tmpName := tmp.Name()
	// Clean up the temp file on any failure path.
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()

	if _, err = tmp.Write(data); err != nil {
		return fmt.Errorf("fsutil: write temp: %w", err)
	}
	if err = tmp.Sync(); err != nil {
		return fmt.Errorf("fsutil: sync temp: %w", err)
	}
	if err = tmp.Close(); err != nil {
		return fmt.Errorf("fsutil: close temp: %w", err)
	}
	if err = os.Chmod(tmpName, perm); err != nil {
		return fmt.Errorf("fsutil: chmod temp: %w", err)
	}
	if err = os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("fsutil: rename: %w", err)
	}
	syncDir(dir)
	return nil
}

// ErrChanged means EditFile found the file changed on disk by someone else
// while it was being edited, and so left it alone.
var ErrChanged = errors.New("changed on disk while editing; try again")

// EditFile rewrites path with edit's result, atomically, keeping the previous
// contents in path+".bak".
//
// edit gets the current contents, or nil if path doesn't exist (an empty file
// comes as an empty, non-nil slice). If the file changes on disk while edit
// runs, say because an admin saved it by hand, nothing is written and an
// error wrapping ErrChanged is returned, so neither edit is silently lost. A
// change landing between that final check and the rename can still be lost,
// but that window is tiny next to the read-edit-write cycle.
//
// A new file gets perm; an existing one keeps its permissions. EditFile
// doesn't serialize callers in this process; that's up to them.
func EditFile(path string, perm os.FileMode, edit func(old []byte) ([]byte, error)) error {
	if edit == nil {
		return errors.New("fsutil: nil edit func")
	}
	old, err := readOrNil(path)
	if err != nil {
		return err
	}
	if info, err := os.Stat(path); err == nil {
		perm = info.Mode().Perm()
	}
	data, err := edit(old)
	if err != nil {
		return err
	}
	now, err := readOrNil(path)
	if err != nil {
		return err
	}
	if (old == nil) != (now == nil) || !bytes.Equal(old, now) {
		return fmt.Errorf("%s: %w", path, ErrChanged)
	}
	if old != nil {
		if err := WriteFileAtomic(path+".bak", old, perm, false); err != nil {
			return fmt.Errorf("fsutil: backup %s: %w", path, err)
		}
	}
	return WriteFileAtomic(path, data, perm, false)
}

// readOrNil reads path, returning nil (and no error) if it doesn't exist and
// a non-nil slice if it does, even when it's empty.
func readOrNil(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err == nil && b == nil {
		b = []byte{}
	}
	return b, err
}

// copyFile copies src to dst (overwriting dst). It returns an error wrapping
// os.ErrNotExist if src does not exist.
func copyFile(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// syncDir fsyncs a directory so a rename is durable. Windows can't open a
// directory for sync, so this is best effort and only done on Unix.
func syncDir(dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}
