package hooks

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/indrora/superfund/internal/gitutil"
	"github.com/indrora/superfund/internal/names"
)

// checkout writes tree into dir, which must exist and be empty. It produces a
// plain tree with no .git. Submodules are skipped.
//
// Trees are attacker-controlled (anyone who can push), so every path must
// pass names.CheckPortablePath, the same rule on every OS: a hook that runs
// on a Linux server runs on a Windows one too, and a tree with a ".git"
// directory, a device name or a name Windows would silently change is
// refused everywhere. Symlinks are created only on Unix, and only after
// every regular file is written, so no write can be redirected through one.
func checkout(ctx context.Context, tree *object.Tree, dir string) error {
	if tree == nil {
		return errors.New("checkout: nil tree")
	}
	type link struct{ path, target string }
	var links []link

	err := gitutil.WalkTree(ctx, tree, func(e gitutil.Entry) error {
		if err := names.CheckPortablePath(e.Path); err != nil {
			return err
		}
		full := filepath.Join(dir, filepath.FromSlash(e.Path))
		switch {
		case e.IsDir():
			return os.MkdirAll(full, 0o755)
		case e.IsSymlink():
			target, err := e.LinkTarget()
			if err != nil {
				return err
			}
			links = append(links, link{full, target})
			return nil
		default:
			perm := os.FileMode(0o644)
			if e.Mode == filemode.Executable {
				perm = 0o755
			}
			if err := writeBlob(e, full, perm); err != nil {
				return fmt.Errorf("%s: %w", e.Path, err)
			}
			return nil
		}
	})
	if err != nil {
		return fmt.Errorf("checkout: %w", err)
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

func writeBlob(e gitutil.Entry, full string, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	blob, err := e.Blob()
	if err != nil {
		return err
	}
	// O_EXCL: a path that already exists means two tree entries collided
	// (case folding); refuse rather than guess which one wins.
	out, err := os.OpenFile(full, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if err := gitutil.CopyBlob(out, blob); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
