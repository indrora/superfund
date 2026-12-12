// Package web is Superfund's read-only web UI and smart-HTTP clone endpoint
// (DESIGN.md §14). Pages are server-rendered html/template; the only script
// is a couple of small vanilla web components (static/app.js), and the
// strict CSP allows nothing inline.
package web

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"charm.land/log/v2"
	"github.com/gin-gonic/gin"
	"github.com/indrora/superfund/internal/archive"
	"github.com/indrora/superfund/internal/config"
	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/githost"
	"github.com/indrora/superfund/internal/render"
	"github.com/indrora/superfund/internal/repo"
	"github.com/indrora/superfund/internal/sigs"
	"github.com/indrora/superfund/internal/store"
)

//go:embed static all:templates
var assets embed.FS

// pageCSP is the Content-Security-Policy for HTML pages. Images may come
// from https: so README badges work; nothing else leaves the origin.
const pageCSP = "default-src 'self'; img-src 'self' data: https:; script-src 'self'; style-src 'self'; " +
	"object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'"

// rawCSP is applied to raw file responses: even if a browser decided to
// render one, it gets no script, no origin, nothing.
const rawCSP = "default-src 'none'; img-src 'self'; style-src 'unsafe-inline'; sandbox"

// requestTimeout bounds page rendering (not clones, which can be long).
const requestTimeout = 30 * time.Second

// Options are the web server's dependencies.
type Options struct {
	Repos  *repo.Manager
	Git    *githost.Service
	Events *events.Log
	Store  *store.Store // optional: caches tree last-change lookups
	// Archives caches snapshots and bundles; nil builds them every time.
	Archives *archive.Cache
	// Search answers code searches; nil turns the search pages off.
	Search Searcher
	// MirrorInfo describes a configured mirror for its pages; optional.
	MirrorInfo func(name string) (MirrorInfo, bool)
	// TrustedKey names the SSH keys whose commit signatures count as
	// verified (the keys file and admin keys). Nil trusts no key.
	TrustedKey sigs.Trust
	Config     func() *config.Config
	Log        *log.Logger
}

// Server is the web UI.
type Server struct {
	opts      Options
	log       *log.Logger
	engine    *gin.Engine
	pages     map[string]*template.Template
	chromaCSS []byte
	started   time.Time
	graphs    graphIndex      // commit-graph index builds (graphindex.go)
	lastJobs  lastChangeIndex // background walks dating tree entries (lastchange.go)
}

// New builds the server and its routes.
func New(opts Options) (*Server, error) {
	if opts.Repos == nil || opts.Git == nil || opts.Events == nil || opts.Config == nil {
		return nil, errors.New("web: missing dependency")
	}
	if opts.Log == nil {
		opts.Log = log.Default()
	}
	s := &Server{opts: opts, log: opts.Log, chromaCSS: render.HighlightCSS(), started: time.Now()}
	var err error
	if s.pages, err = parseTemplates(); err != nil {
		return nil, err
	}

	gin.SetMode(gin.ReleaseMode)
	e := gin.New()
	e.RedirectTrailingSlash = false // /repo/*rest handles its own slashes
	e.HandleMethodNotAllowed = true
	cfg := opts.Config()
	// Only trust X-Forwarded-For from configured proxies (§14.3).
	if err := e.SetTrustedProxies(cfg.Server.HTTP.TrustedProxies); err != nil {
		return nil, fmt.Errorf("web: server.http.trusted_proxies: %w", err)
	}
	e.RemoteIPHeaders = []string{"X-Forwarded-For", "X-Real-IP"}
	e.Use(s.recovery, s.logRequests, securityHeaders)

	e.GET("/", s.index)
	e.HEAD("/", s.index)
	e.GET("/log", s.globalLog)
	e.GET("/search", s.globalSearch)
	e.GET("/static/*file", s.static)
	e.GET("/favicon.ico", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	e.GET("/robots.txt", func(c *gin.Context) {
		// Crawlers walking every blob of every commit help nobody.
		c.String(http.StatusOK, "User-agent: *\nDisallow: /repo/\n")
	})
	e.Any("/repo/*rest", s.dispatch)
	e.NoRoute(func(c *gin.Context) { s.notFound(c, "No such page.") })
	e.NoMethod(func(c *gin.Context) { c.String(http.StatusMethodNotAllowed, "method not allowed\n") })
	s.engine = e
	return s, nil
}

// MirrorInfo is what a mirror's pages show about its upstream.
type MirrorInfo struct {
	Upstream string
	LastSync time.Time
	// Status is the mirror's sync status ("in sync", "syncing", "out of
	// sync", "never synced"); Reason says why when it is out of sync.
	Status string
	Reason string
	// Indexed is when search last indexed the mirror (zero: never);
	// Indexing is "waiting", "queued" or "indexing" while a run is pending.
	Indexed  time.Time
	Indexing string
}

// Handler is the http.Handler to serve.
func (s *Server) Handler() http.Handler { return s.engine }

// securityHeaders sets the headers every response carries (§14.3).
func securityHeaders(c *gin.Context) {
	h := c.Writer.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "same-origin")
	h.Set("Content-Security-Policy", pageCSP)
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	c.Next()
}

// recovery turns a panic into a 500 and a log line with the stack.
func (s *Server) recovery(c *gin.Context) {
	defer func() {
		if p := recover(); p != nil {
			if errors.Is(asError(p), http.ErrAbortHandler) {
				panic(p) // net/http's own way of aborting a response
			}
			s.log.Error("panic in web handler", "path", c.Request.URL.Path, "panic", p, "stack", string(debug.Stack()))
			if !c.Writer.Written() {
				c.String(http.StatusInternalServerError, "internal server error\n")
			}
			c.Abort()
		}
	}()
	c.Next()
}

func asError(p any) error {
	if err, ok := p.(error); ok {
		return err
	}
	return nil
}

// logRequests logs each request at debug level (errors at warn).
func (s *Server) logRequests(c *gin.Context) {
	start := time.Now()
	c.Next()
	status := c.Writer.Status()
	kv := []any{"method", c.Request.Method, "path", c.Request.URL.Path, "status", status,
		"ip", c.ClientIP(), "took", time.Since(start).Round(time.Microsecond)}
	if status >= 500 {
		s.log.Warn("http", kv...)
	} else {
		s.log.Debug("http", kv...)
	}
}

// static serves embedded assets plus the generated chroma stylesheet.
func (s *Server) static(c *gin.Context) {
	name := strings.TrimPrefix(c.Param("file"), "/")
	// Versioned URLs (see assetURL) never change; anything else must be
	// revalidated so an upgrade can't leave a stale stylesheet behind.
	if c.Query("v") == assetVersion() {
		c.Header("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		c.Header("Cache-Control", "no-cache")
	}
	if name == "chroma.css" {
		c.Data(http.StatusOK, "text/css; charset=utf-8", s.chromaCSS)
		return
	}
	if name == "" || strings.Contains(name, "..") {
		s.notFound(c, "No such file.")
		return
	}
	b, err := fs.ReadFile(assets, "static/"+name)
	if err != nil {
		s.notFound(c, "No such file.")
		return
	}
	ct := "application/octet-stream"
	switch {
	case strings.HasSuffix(name, ".css"):
		ct = "text/css; charset=utf-8"
	case strings.HasSuffix(name, ".js"):
		ct = "text/javascript; charset=utf-8"
	case strings.HasSuffix(name, ".svg"):
		ct = "image/svg+xml"
	}
	c.Data(http.StatusOK, ct, b)
}

// dispatch routes everything under /repo/. gin's router can't express
// "/repo/:name.git/info/refs" next to "/repo/:name/tree/*path", so the
// path is split by hand:
//
//	/repo/NAME[.git]/info/refs            smart HTTP advertisement
//	/repo/NAME[.git]/git-upload-pack      smart HTTP fetch
//	/repo/NAME[.git]/git-receive-pack     refused: push is SSH only
//	/repo/NAME                            summary
//	/repo/NAME/{tree,blob,raw}/PATH       browse
//	/repo/NAME/commits[/PATH]             history
//	/repo/NAME/commit/SHA                 one commit
//	/repo/NAME/refs                       branches and tags
//	/repo/NAME/log                        event log
//	/repo/NAME/search?q=                  code search in one repo
//	/repo/NAME/snapshot/NAME-REF.zip      snapshot (.zip or .tar.gz)
//	/repo/NAME.bundle                     git bundle
func (s *Server) dispatch(c *gin.Context) {
	// Repos opened by openNamed keep their pack files open (OpenRead):
	// close them when the request ends, or they stay open until GC and, on
	// Windows, block renaming or deleting the repository.
	defer s.releaseRepos(c)
	rest := strings.TrimPrefix(c.Param("rest"), "/")
	name, sub, _ := strings.Cut(rest, "/")
	if strings.HasSuffix(name, ".bundle") && sub == "" {
		s.bundle(c, strings.ToLower(strings.TrimSuffix(name, ".bundle")))
		return
	}
	gitSuffix := strings.HasSuffix(name, ".git")
	name = strings.ToLower(strings.TrimSuffix(name, ".git"))
	if name == "" {
		c.Redirect(http.StatusFound, "/")
		return
	}

	// Git's HTTP endpoints, with or without ".git" on the name.
	switch sub {
	case "info/refs":
		s.infoRefs(c, name)
		return
	case "git-upload-pack":
		s.uploadPack(c, name)
		return
	case "git-receive-pack":
		s.refusePush(c)
		return
	}
	if strings.HasPrefix(sub, "objects/") || sub == "HEAD" {
		// The dumb HTTP protocol: not served (§14.1).
		c.String(http.StatusForbidden, "this server only speaks smart HTTP; please use a newer git\n")
		return
	}

	if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead {
		c.String(http.StatusMethodNotAllowed, "the web UI is read-only\n")
		return
	}
	if gitSuffix {
		// Someone pasted the clone URL into a browser.
		target := "/repo/" + name
		if sub != "" {
			target += "/" + sub
		}
		c.Redirect(http.StatusMovedPermanently, target)
		return
	}

	view, p, _ := strings.Cut(sub, "/")
	if view == "snapshot" {
		// Like clones, downloads may take a while: no page deadline.
		s.snapshot(c, name, p)
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), requestTimeout)
	defer cancel()
	c.Request = c.Request.WithContext(ctx)

	switch view {
	case "":
		s.summary(c, name)
	case "tree":
		s.tree(c, name, p)
	case "blob":
		s.blob(c, name, p)
	case "raw":
		s.raw(c, name, p)
	case "commits":
		s.commits(c, name, p)
	case "commit":
		s.commit(c, name, p)
	case "refs":
		s.refs(c, name)
	case "log":
		s.repoLog(c, name)
	case "search":
		s.repoSearch(c, name)
	default:
		s.notFound(c, "No such page.")
	}
}

// render executes a page template into a buffer first, so a template error
// becomes a clean 500 instead of half a page.
func (s *Server) render(c *gin.Context, status int, page string, data any) {
	t, ok := s.pages[page]
	if !ok {
		s.log.Error("missing template", "page", page)
		c.String(http.StatusInternalServerError, "internal server error\n")
		return
	}
	var b bytes.Buffer
	if err := t.ExecuteTemplate(&b, "layout", data); err != nil {
		s.log.Error("template failed", "page", page, "err", err)
		c.String(http.StatusInternalServerError, "internal server error\n")
		return
	}
	c.Data(status, "text/html; charset=utf-8", b.Bytes())
}

// base is what every page's layout needs.
type base struct {
	Site  string
	Title string
	Nav   string // "repos" or "log": which top-nav item is current
}

func (s *Server) base(title, nav string) base {
	site := s.opts.Config().Server.Name
	if site == "" {
		site = "Superfund"
	}
	if title == "" {
		title = site
	} else {
		title += " · " + site
	}
	return base{Site: site, Title: title, Nav: nav}
}

type errorPage struct {
	base
	Status  int
	Message string
}

func (s *Server) notFound(c *gin.Context, msg string) {
	s.render(c, http.StatusNotFound, "error", errorPage{base: s.base("Not found", ""), Status: 404, Message: msg})
}

func (s *Server) serverError(c *gin.Context, err error) {
	s.log.Error("web request failed", "path", c.Request.URL.Path, "err", err)
	s.render(c, http.StatusInternalServerError, "error",
		errorPage{base: s.base("Error", ""), Status: 500, Message: "Something went wrong reading this repository."})
}

// cloneURLs returns the HTTP(S) and SSH clone URLs for a repo.
func (s *Server) cloneURLs(c *gin.Context, name string) (httpURL, sshURL string) {
	cfg := s.opts.Config()
	h := strings.TrimSuffix(cfg.Server.HTTP.PublicURL, "/")
	if h == "" {
		scheme := "http"
		if c.Request.TLS != nil {
			scheme = "https"
		}
		host := c.Request.Host
		if host == "" {
			host = net.JoinHostPort(cfg.Server.HTTP.Host, fmt.Sprint(cfg.Server.HTTP.Port))
		}
		h = scheme + "://" + host
	}
	sh := strings.TrimSuffix(cfg.Server.SSH.PublicURL, "/")
	if sh == "" {
		host := cfg.Server.SSH.Host
		if host == "" || host == "0.0.0.0" || host == "::" {
			// Bound to every interface: guess from the web request's host.
			if hh, _, err := net.SplitHostPort(c.Request.Host); err == nil {
				host = hh
			} else if c.Request.Host != "" {
				host = c.Request.Host
			}
		}
		sh = fmt.Sprintf("ssh://%s@%s", cfg.Server.SSH.User, net.JoinHostPort(host, fmt.Sprint(cfg.Server.SSH.Port)))
	}
	return h + "/repo/" + name + ".git", sh + "/repo/" + name + ".git"
}
