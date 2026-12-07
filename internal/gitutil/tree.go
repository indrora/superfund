package gitutil

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/indrora/superfund/internal/names"
)

// MaxSymlinkTarget bounds a symlink's target (PATH_MAX on Linux). A longer
// one isn't a path anybody can use, so every consumer refuses it alike.
const MaxSymlinkTarget = 4096

// Entry is one directory, file or symlink found by WalkTree.
type Entry struct {
	Path string // slash-separated, relative to the walked tree
	Mode filemode.FileMode
	Hash plumbing.Hash

	root *object.Tree
	te   object.TreeEntry
}

// IsDir reports whether e is a directory.
func (e Entry) IsDir() bool { return e.Mode == filemode.Dir }

// IsSymlink reports whether e is a symbolic link.
func (e Entry) IsSymlink() bool { return e.Mode == filemode.Symlink }

// IsRegular reports whether e is an ordinary (possibly executable) file.
func (e Entry) IsRegular() bool {
	return e.Mode == filemode.Regular || e.Mode == filemode.Executable || e.Mode == filemode.Deprecated
}

// Blob loads a file's or symlink's blob.
func (e Entry) Blob() (*object.Blob, error) {
	if e.IsDir() || e.root == nil {
		return nil, fmt.Errorf("gitutil: %s has no blob", e.Path)
	}
	// TreeEntryFile only uses the root tree's object storer, so it works
	// for entries of nested trees too.
	f, err := e.root.TreeEntryFile(&e.te)
	if err != nil {
		return nil, err
	}
	return &f.Blob, nil
}

// LinkTarget reads a symlink's target, refusing one over MaxSymlinkTarget.
func (e Entry) LinkTarget() (string, error) {
	if !e.IsSymlink() {
		return "", fmt.Errorf("gitutil: %s is not a symlink", e.Path)
	}
	b, err := e.Blob()
	if err != nil {
		return "", err
	}
	data, err := ReadBlob(b, MaxSymlinkTarget)
	if err != nil {
		return "", fmt.Errorf("symlink %s: %w", e.Path, err)
	}
	return string(data), nil
}

// WalkTree visits every directory, file and symlink under tree in tree
// order (a directory before its contents). Submodules are skipped: their
// content isn't in this repository.
//
// Every path is checked with names.CheckTreePath before fn sees it, and the
// walk stops with an error wrapping names.ErrUnsafePath at the first one
// that fails: archives, search and hook checkouts all refuse the same trees.
// It also stops when ctx is done.
func WalkTree(ctx context.Context, tree *object.Tree, fn func(Entry) error) error {
	if tree == nil {
		return errors.New("gitutil: nil tree")
	}
	w := object.NewTreeWalker(tree, true, nil)
	defer w.Close()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		p, te, err := w.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			// go-git refuses some bad names (e.g. "..") on its own; report
			// them as what they are.
			return fmt.Errorf("%w: %v", names.ErrUnsafePath, err)
		}
		if err := names.CheckTreePath(p); err != nil {
			return err
		}
		if te.Mode == filemode.Submodule {
			continue
		}
		e := Entry{Path: p, Mode: te.Mode, Hash: te.Hash, root: tree, te: te}
		if !e.IsDir() && !e.IsSymlink() && !e.IsRegular() {
			return fmt.Errorf("gitutil: %s has unknown mode %v", p, te.Mode)
		}
		if err := fn(e); err != nil {
			return err
		}
	}
}
