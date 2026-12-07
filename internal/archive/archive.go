// Package archive builds downloadable snapshots (zip, tar.gz) and git
// bundles of a repository, and caches them on disk (DESIGN.md §14.3).
package archive

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// Format is a snapshot format.
type Format string

const (
	Zip   Format = "zip"
	TarGz Format = "tar.gz"
)

// ParseFormat recognizes a snapshot file name's extension and returns the
// format and the name without it.
func ParseFormat(file string) (Format, string, bool) {
	switch {
	case strings.HasSuffix(file, ".tar.gz"):
		return TarGz, strings.TrimSuffix(file, ".tar.gz"), true
	case strings.HasSuffix(file, ".tgz"):
		return TarGz, strings.TrimSuffix(file, ".tgz"), true
	case strings.HasSuffix(file, ".zip"):
		return Zip, strings.TrimSuffix(file, ".zip"), true
	}
	return "", "", false
}

// ContentType is the MIME type for a format.
func (f Format) ContentType() string {
	if f == Zip {
		return "application/zip"
	}
	return "application/gzip"
}

// entry is one thing to put in a snapshot.
type entry struct {
	path   string // relative to the snapshot root
	mode   filemode.FileMode
	blob   *object.Blob // nil for directories
	target string       // symlink target
}

// walk visits every directory, file and symlink in the tree, in tree order.
// Submodules are skipped: their content isn't in this repository.
func walk(ctx context.Context, tree *object.Tree, fn func(entry) error) error {
	if tree == nil {
		return errors.New("archive: nil tree")
	}
	w := object.NewTreeWalker(tree, true, nil)
	defer w.Close()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		name, te, err := w.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		e := entry{path: name, mode: te.Mode}
		switch te.Mode {
		case filemode.Submodule:
			continue
		case filemode.Dir:
		default:
			// TreeEntryFile only uses the root tree's object storer, so it
			// works for entries of nested trees too.
			f, err := tree.TreeEntryFile(&te)
			if err != nil {
				return fmt.Errorf("archive: %s: %w", name, err)
			}
			b := f.Blob
			e.blob = &b
			if te.Mode == filemode.Symlink {
				t, err := readAll(e.blob, 4096)
				if err != nil {
					return err
				}
				e.target = string(t)
			}
		}
		if err := fn(e); err != nil {
			return err
		}
	}
}

func readAll(b *object.Blob, limit int64) ([]byte, error) {
	r, err := b.Reader()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(io.LimitReader(r, limit))
}

// perm maps a git mode to the permission bits archives conventionally use.
func perm(m filemode.FileMode) os.FileMode {
	switch m {
	case filemode.Executable:
		return 0o755
	case filemode.Dir:
		return 0o755
	case filemode.Symlink:
		return 0o777
	}
	return 0o644
}

// WriteZip writes the commit's tree as a zip, every path under prefix/.
// The commit ID goes in the zip comment, as git archive does.
func WriteZip(ctx context.Context, w io.Writer, c *object.Commit, prefix string) error {
	tree, err := c.Tree()
	if err != nil {
		return err
	}
	zw := zip.NewWriter(w)
	if err := zw.SetComment(c.Hash.String()); err != nil {
		return err
	}
	when := c.Committer.When
	err = walk(ctx, tree, func(e entry) error {
		h := &zip.FileHeader{Name: path.Join(prefix, e.path), Modified: when}
		switch {
		case e.blob == nil:
			h.Name += "/"
			h.SetMode(os.ModeDir | perm(e.mode))
			_, err := zw.CreateHeader(h)
			return err
		case e.mode == filemode.Symlink:
			h.SetMode(os.ModeSymlink | perm(e.mode))
			fw, err := zw.CreateHeader(h)
			if err != nil {
				return err
			}
			_, err = io.WriteString(fw, e.target)
			return err
		default:
			h.Method = zip.Deflate
			h.SetMode(perm(e.mode))
			fw, err := zw.CreateHeader(h)
			if err != nil {
				return err
			}
			return copyBlob(fw, e.blob)
		}
	})
	if err != nil {
		return err
	}
	return zw.Close()
}

// WriteTarGz writes the commit's tree as a gzipped tar, every path under
// prefix/. A pax global header carries the commit ID, as git archive does.
func WriteTarGz(ctx context.Context, w io.Writer, c *object.Commit, prefix string) error {
	tree, err := c.Tree()
	if err != nil {
		return err
	}
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	when := c.Committer.When
	if err := tw.WriteHeader(&tar.Header{
		Typeflag:   tar.TypeXGlobalHeader,
		Name:       "pax_global_header",
		PAXRecords: map[string]string{"comment": c.Hash.String()},
		Format:     tar.FormatPAX,
	}); err != nil {
		return err
	}
	err = walk(ctx, tree, func(e entry) error {
		h := &tar.Header{Name: path.Join(prefix, e.path), ModTime: when, Mode: int64(perm(e.mode)),
			Uname: "root", Gname: "root", Format: tar.FormatPAX}
		switch {
		case e.blob == nil:
			h.Typeflag, h.Name = tar.TypeDir, h.Name+"/"
			return tw.WriteHeader(h)
		case e.mode == filemode.Symlink:
			h.Typeflag, h.Linkname = tar.TypeSymlink, e.target
			return tw.WriteHeader(h)
		default:
			h.Typeflag, h.Size = tar.TypeReg, e.blob.Size
			if err := tw.WriteHeader(h); err != nil {
				return err
			}
			return copyBlob(tw, e.blob)
		}
	})
	if err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

// WriteSnapshot dispatches on format.
func WriteSnapshot(ctx context.Context, w io.Writer, f Format, c *object.Commit, prefix string) error {
	switch f {
	case Zip:
		return WriteZip(ctx, w, c, prefix)
	case TarGz:
		return WriteTarGz(ctx, w, c, prefix)
	}
	return fmt.Errorf("archive: unknown format %q", f)
}

func copyBlob(w io.Writer, b *object.Blob) error {
	r, err := b.Reader()
	if err != nil {
		return err
	}
	defer r.Close()
	_, err = io.Copy(w, r)
	return err
}
