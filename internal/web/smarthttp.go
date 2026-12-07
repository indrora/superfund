package web

import (
	"compress/gzip"
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/indrora/superfund/internal/githost"
	"github.com/indrora/superfund/internal/gitproto"
	"github.com/indrora/superfund/internal/names"
	"github.com/indrora/superfund/internal/repo"
)

// maxUploadRequest bounds a git-upload-pack request body (wants and haves;
// no pack data flows this way). Generous: a client with a lot of unrelated
// history sends a lot of haves.
const maxUploadRequest = 16 << 20

// gitHeaders marks a smart-HTTP response as uncacheable (§14.1).
func gitHeaders(c *gin.Context, contentType string) {
	h := c.Writer.Header()
	h.Set("Content-Type", contentType)
	h.Set("Cache-Control", "no-cache, max-age=0, must-revalidate")
	h.Set("Pragma", "no-cache")
	h.Set("Expires", "Fri, 01 Jan 1980 00:00:00 GMT")
}

// gitRepo validates the name from the URL and checks the repo exists. It
// writes the error response itself and returns false on failure.
func (s *Server) gitRepo(c *gin.Context, name string) bool {
	if err := names.Validate(name); err != nil {
		c.String(http.StatusNotFound, "repository not found\n")
		return false
	}
	if !s.opts.Repos.Exists(name) {
		c.String(http.StatusNotFound, "repository not found\n")
		return false
	}
	return true
}

// infoRefs serves GET .../info/refs?service=git-upload-pack.
func (s *Server) infoRefs(c *gin.Context, name string) {
	if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead {
		c.String(http.StatusMethodNotAllowed, "method not allowed\n")
		return
	}
	switch c.Query("service") {
	case "git-upload-pack":
	case "git-receive-pack":
		s.refusePush(c)
		return
	default:
		c.String(http.StatusForbidden, "this server only speaks smart HTTP; please use a newer git\n")
		return
	}
	// openNamed, like the pages: it refuses a repository being moved (503,
	// and git shows the text to the user), and dispatch closes the
	// repository when the request ends so the advertisement doesn't keep
	// its files open.
	_, r, err := s.openNamed(c, name)
	if err != nil {
		s.openFailed(c, name, err, false)
		return
	}
	gitHeaders(c, "application/x-git-upload-pack-advertisement")
	c.Status(http.StatusOK)
	if c.Request.Method == http.MethodHead {
		return
	}
	enc := pktline.NewEncoder(c.Writer)
	if err := enc.EncodeString("# service=git-upload-pack\n"); err != nil {
		return
	}
	if err := enc.Flush(); err != nil {
		return
	}
	if err := gitproto.AdvertiseUpload(r.Storer, c.Writer); err != nil {
		s.log.Warn("advertise failed", "repo", name, "err", err)
	}
}

// uploadPack serves POST .../git-upload-pack: one stateless negotiation
// round, and the pack once the client says "done".
func (s *Server) uploadPack(c *gin.Context, name string) {
	if c.Request.Method != http.MethodPost {
		c.String(http.StatusMethodNotAllowed, "method not allowed\n")
		return
	}
	if ct := c.GetHeader("Content-Type"); ct != "application/x-git-upload-pack-request" {
		c.String(http.StatusUnsupportedMediaType, "expected application/x-git-upload-pack-request\n")
		return
	}
	if !s.gitRepo(c, name) {
		return
	}

	var body io.Reader = http.MaxBytesReader(c.Writer, c.Request.Body, maxUploadRequest)
	switch c.GetHeader("Content-Encoding") {
	case "", "identity":
	case "gzip", "x-gzip":
		zr, err := gzip.NewReader(body)
		if err != nil {
			c.String(http.StatusBadRequest, "bad gzip body\n")
			return
		}
		defer zr.Close()
		// Bound the decompressed size too.
		body = io.LimitReader(zr, maxUploadRequest)
	default:
		c.String(http.StatusUnsupportedMediaType, "unsupported Content-Encoding\n")
		return
	}

	gitHeaders(c, "application/x-git-upload-pack-result")
	c.Status(http.StatusOK)
	// From here on errors can only be reported inside the protocol, which
	// UploadPack does (ERR packets / side-band) where it can.
	err := s.opts.Git.UploadPack(c.Request.Context(), name, nil, gitproto.HTTPUpload, body, c.Writer, nil)
	if err != nil && !c.Writer.Written() && errors.Is(err, repo.ErrInUse) {
		// UploadPack couldn't open the repository (it is being moved) and
		// wrote nothing: gin sends the 200 above only with the first byte,
		// so the client can still get a 503 it understands instead of an
		// empty 200 that git reports as a protocol error.
		s.openFailed(c, name, err, false)
		return
	}
	if err != nil && !errors.Is(err, githost.ErrDenied) {
		s.log.Warn("http fetch failed", "repo", name, "ip", c.ClientIP(), "err", err)
	}
}

// refusePush answers any receive-pack request: the web side is read-only
// (§14.1). git shows this text to the user.
func (s *Server) refusePush(c *gin.Context) {
	c.String(http.StatusForbidden, "this server is read-only over HTTP; push over SSH instead\n")
}
