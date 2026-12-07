// Package archive builds downloadable snapshots (zip, tar.gz) and git
// bundles of a repository, and caches them on disk (DESIGN.md §14.3).
package archive

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/indrora/superfund/internal/gitutil"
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

// snapshotName is an entry's name inside the archive. Tree paths have
// already passed names.CheckTreePath, so they can't climb out of prefix; the
// name is joined by hand rather than with path.Join, which would clean
// (and so hide) anything odd instead of keeping it under prefix.
func snapshotName(prefix string, e gitutil.Entry) string {
	return strings.TrimSuffix(prefix, "/") + "/" + e.Path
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
	err = gitutil.WalkTree(ctx, tree, func(e gitutil.Entry) error {
		h := &zip.FileHeader{Name: snapshotName(prefix, e), Modified: when}
		switch {
		case e.IsDir():
			h.Name += "/"
			h.SetMode(os.ModeDir | perm(e.Mode))
			_, err := zw.CreateHeader(h)
			return err
		case e.IsSymlink():
			target, err := e.LinkTarget()
			if err != nil {
				return err
			}
			h.SetMode(os.ModeSymlink | perm(e.Mode))
			fw, err := zw.CreateHeader(h)
			if err != nil {
				return err
			}
			_, err = io.WriteString(fw, target)
			return err
		default:
			blob, err := e.Blob()
			if err != nil {
				return err
			}
			h.Method = zip.Deflate
			h.SetMode(perm(e.Mode))
			fw, err := zw.CreateHeader(h)
			if err != nil {
				return err
			}
			return gitutil.CopyBlob(fw, blob)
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
	err = gitutil.WalkTree(ctx, tree, func(e gitutil.Entry) error {
		h := &tar.Header{Name: snapshotName(prefix, e), ModTime: when, Mode: int64(perm(e.Mode)),
			Uname: "root", Gname: "root", Format: tar.FormatPAX}
		switch {
		case e.IsDir():
			h.Typeflag, h.Name = tar.TypeDir, h.Name+"/"
			return tw.WriteHeader(h)
		case e.IsSymlink():
			target, err := e.LinkTarget()
			if err != nil {
				return err
			}
			h.Typeflag, h.Linkname = tar.TypeSymlink, target
			return tw.WriteHeader(h)
		default:
			blob, err := e.Blob()
			if err != nil {
				return err
			}
			h.Typeflag, h.Size = tar.TypeReg, blob.Size
			if err := tw.WriteHeader(h); err != nil {
				return err
			}
			return gitutil.CopyBlob(tw, blob)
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
