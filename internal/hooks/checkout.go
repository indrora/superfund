package hooks

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// maxSymlinkTarget bounds a symlink blob; real ones are paths.
const maxSymlinkTarget = 4096

// safeComponent reports whether one path element from a tree may be created
// on disk. Trees are attacker-controlled (anyone who can push), so anything
// that could escape the checkout or mean something odd to Windows is refused.
func safeComponent(c string) bool {
	if c == "" || c == "." || c == ".." {
		return false
	}
	if strings.ContainsAny(c, "\\:\x00") {
		return false
	}
	// Windows silently strips trailing dots and spaces, so "..." or ".. "
	// could become "..".
	if runtime.GOOS == "windows" && strings.TrimRight(c, ". ") != c {
		return false
	}
	return true
}

// safePath reports whether every element of a slash-separated tree path is
// safe.
func safePath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") {
		return false
	}
	for c := range strings.SplitSeq(p, "/") {
		if !safeComponent(c) {
			return false
		}
	}
	return true
}

// checkout writes tree into dir, which must exist and be empty. It produces a
// plain tree with no .git. Submodules are skipped. Symlinks are created only
// on Unix, and only after every regular file is written, so no write can ever
// be redirected through one.
func checkout(tree *object.Tree, dir string) error {
	if tree == nil {
		return errors.New("checkout: nil tree")
	}
	type link struct{ path, target string }
	var links []link

	w := object.NewTreeWalker(tree, true, nil)
	defer w.Close()
	for {
		name, e, err := w.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("checkout: %w", err)
		}
		if !safePath(name) {
			return fmt.Errorf("checkout: refusing unsafe path %q", name)
		}
		full := filepath.Join(dir, filepath.FromSlash(name))
		switch e.Mode {
		case filemode.Dir:
			if err := os.MkdirAll(full, 0o755); err != nil {
				return fmt.Errorf("checkout: %w", err)
			}
		case filemode.Submodule:
			// A gitlink has no content here.
		case filemode.Symlink:
			target, err := readBlob(tree, &e, maxSymlinkTarget)
			if err != nil {
				return fmt.Errorf("checkout: symlink %s: %w", name, err)
			}
			links = append(links, link{full, target})
		case filemode.Regular, filemode.Deprecated, filemode.Executable:
			perm := os.FileMode(0o644)
			if e.Mode == filemode.Executable {
				perm = 0o755
			}
			if err := writeBlob(tree, &e, full, perm); err != nil {
				return fmt.Errorf("checkout: %s: %w", name, err)
			}
		default:
			return fmt.Errorf("checkout: %s has unknown mode %v", name, e.Mode)
		}
	}

	if runtime.GOOS == "windows" {
		// Creating symlinks needs a privilege most accounts lack; hooks that
		// need them can't rely on them on Windows anyway.
		return nil
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fmt.Errorf("checkout: %w", err)
	}
	for _, l := range links {
		// On a case-insensitive filesystem an earlier link "A" could stand
		// in for directory "a"; make sure the parent is really inside.
		parent, err := filepath.EvalSymlinks(filepath.Dir(l.path))
		if err != nil {
			return fmt.Errorf("checkout: %w", err)
		}
		if parent != root && !strings.HasPrefix(parent, root+string(filepath.Separator)) {
			return fmt.Errorf("checkout: refusing symlink %s outside the checkout", l.path)
		}
		if err := os.Symlink(l.target, l.path); err != nil {
			return fmt.Errorf("checkout: %w", err)
		}
	}
	return nil
}

func writeBlob(tree *object.Tree, e *object.TreeEntry, full string, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	f, err := tree.TreeEntryFile(e)
	if err != nil {
		return err
	}
	rd, err := f.Reader()
	if err != nil {
		return err
	}
	defer rd.Close()
	// O_EXCL: a path that already exists means two tree entries collided
	// (case folding); refuse rather than guess which one wins.
	out, err := os.OpenFile(full, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, rd); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func readBlob(tree *object.Tree, e *object.TreeEntry, limit int64) (string, error) {
	f, err := tree.TreeEntryFile(e)
	if err != nil {
		return "", err
	}
	if f.Size > limit {
		return "", fmt.Errorf("target is %d bytes", f.Size)
	}
	return f.Contents()
}
