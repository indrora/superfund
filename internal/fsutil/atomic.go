// Package fsutil holds small filesystem helpers shared across Superfund.
package fsutil

import (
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
