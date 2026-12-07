package web

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/indrora/superfund/internal/archive"
)

// fileLabel makes a revision name safe for a download file name: branch
// names may contain "/", which file names can't.
func fileLabel(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			return r
		}
		return '-'
	}, s)
	return strings.Trim(s, "-.")
}

// SnapshotURL links to a snapshot of the current revision. ext is "zip" or
// "tar.gz".
func (p repoPage) SnapshotURL(ext string) string {
	if p.Rev == nil {
		return ""
	}
	return repoURL(p.Repo.Name, "snapshot", p.Repo.Name+"-"+snapshotLabel(p.Rev)+"."+ext, p.ref())
}

// snapshotLabel names rv in a download's file name: its branch or tag name
// made file-safe, or failing that its short hash.
func snapshotLabel(rv *rev) string {
	if l := fileLabel(rv.Name); l != "" {
		return l
	}
	return shortHash(rv.Commit.Hash.String())
}

// TagSnapshotURL links to a snapshot of a tag (refs page).
func (p repoPage) TagSnapshotURL(tag, ext string) string {
	return repoURL(p.Repo.Name, "snapshot", p.Repo.Name+"-"+fileLabel(tag)+"."+ext, "refs/tags/"+tag)
}

// BundleURL links to a bundle of all branches and tags.
func (p repoPage) BundleURL() string { return "/repo/" + p.Repo.Name + ".bundle" }

// openForDownload validates the name and opens the repo, writing a plain
// error response on failure.
func (s *Server) openForDownload(c *gin.Context, name string) (*git.Repository, bool) {
	_, r, err := s.openNamed(c, name)
	if errors.Is(err, errNoRepo) {
		c.String(http.StatusNotFound, "repository not found\n")
		return nil, false
	} else if err != nil {
		s.log.Error("open repo", "repo", name, "err", err)
		c.String(http.StatusInternalServerError, "internal server error\n")
		return nil, false
	}
	return r, true
}

// downloadHeaders sets the headers shared by snapshots and bundles.
func downloadHeaders(c *gin.Context, contentType, filename string, immutable bool) {
	h := c.Writer.Header()
	h.Set("Content-Type", contentType)
	h.Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(filename))
	h.Set("X-Content-Type-Options", "nosniff")
	if immutable {
		h.Set("Cache-Control", "public, max-age=86400, immutable")
	} else {
		h.Set("Cache-Control", "no-cache")
	}
}

// serveCached streams an archive through the cache (or directly, without
// one). Errors after the first byte can't change the response, so they are
// only logged; the client sees a truncated download.
func (s *Server) serveCached(c *gin.Context, repoName, key string, build func(io.Writer) error) {
	c.Status(http.StatusOK)
	if c.Request.Method == http.MethodHead {
		return
	}
	size := func(n int64) { c.Writer.Header().Set("Content-Length", strconv.FormatInt(n, 10)) }
	var err error
	if s.opts.Archives != nil {
		err = s.opts.Archives.Serve(c.Request.Context(), repoName, key, c.Writer, size, build)
	} else {
		err = build(c.Writer)
	}
	if err != nil && c.Request.Context().Err() == nil {
		s.log.Warn("download failed", "repo", repoName, "file", key, "err", err)
	}
}

// snapshot serves /repo/NAME/snapshot/NAME-REF.zip (or .tar.gz). The ref
// comes from ?h= if given, otherwise from the file name; either way it is
// resolved to a commit, which is what gets cached (§14.3).
func (s *Server) snapshot(c *gin.Context, name, file string) {
	if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead {
		c.String(http.StatusMethodNotAllowed, "method not allowed\n")
		return
	}
	format, stem, ok := archive.ParseFormat(file)
	if !ok || strings.Contains(file, "/") {
		c.String(http.StatusNotFound, "snapshots are .zip or .tar.gz\n")
		return
	}
	r, ok := s.openForDownload(c, name)
	if !ok {
		return
	}
	h := c.Query("h")
	if h == "" {
		h = strings.TrimPrefix(stem, name+"-")
		if h == stem {
			h = "" // not "<name>-<ref>": the default branch
		}
	}
	rv, err := resolveRev(r, h)
	if err != nil {
		c.String(http.StatusNotFound, "no such branch, tag or commit\n")
		return
	}
	sha := rv.Commit.Hash.String()
	downloadHeaders(c, format.ContentType(), name+"-"+snapshotLabel(rv)+"."+string(format), len(h) == 40 && h == sha)
	// The archive's top directory keeps its 7-digit abbreviation, not
	// shortHash, so snapshot contents stay what they always were.
	prefix := name + "-" + sha[:7]
	s.serveCached(c, name, sha+"."+string(format), func(w io.Writer) error {
		return archive.WriteSnapshot(c.Request.Context(), w, format, rv.Commit, prefix)
	})
}

// bundle serves /repo/NAME.bundle: every branch and tag, or with ?h= just
// one branch or tag.
func (s *Server) bundle(c *gin.Context, name string) {
	if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead {
		c.String(http.StatusMethodNotAllowed, "method not allowed\n")
		return
	}
	r, ok := s.openForDownload(c, name)
	if !ok {
		return
	}
	filename := name + ".bundle"
	only := c.Query("h")
	var refName string
	if only != "" {
		rv, err := resolveRev(r, only)
		if err != nil || rv.Ref == "" {
			c.String(http.StatusNotFound, "bundles are made of branches or tags\n")
			return
		}
		refName = string(rv.Ref)
		filename = name + "-" + fileLabel(rv.Name) + ".bundle"
	}
	refs, err := archive.BundleRefs(r.Storer, plumbing.ReferenceName(refName))
	if err != nil {
		s.log.Error("bundle refs", "repo", name, "err", err)
		c.String(http.StatusInternalServerError, "internal server error\n")
		return
	}
	if len(refs) == 0 {
		c.String(http.StatusNotFound, "this repository is empty\n")
		return
	}
	downloadHeaders(c, "application/x-git-bundle", filename, false)
	s.serveCached(c, name, archive.BundleKey(refs)+".bundle", func(w io.Writer) error {
		return archive.WriteBundle(c.Request.Context(), w, r.Storer, refs)
	})
}
