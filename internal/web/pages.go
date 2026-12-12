package web

import (
	"cmp"
	"context"
	"errors"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/names"
	"github.com/indrora/superfund/internal/render"
	"github.com/indrora/superfund/internal/repo"
	"github.com/indrora/superfund/internal/sigs"
)

// maxRefPicker is how many branches and tags the ref picker lists each.
const maxRefPicker = 30

// --- index -----------------------------------------------------------------

type indexRow struct {
	Name, Description string
	Mirror, Locked    bool
	Last              time.Time
	Empty             bool
	Busy              bool // being moved; see indexRow
}

type indexPage struct {
	base
	Repos []indexRow
}

// index lists public repos, most recently changed first. Unlisted repos
// stay off it (§2).
func (s *Server) index(c *gin.Context) {
	metas, err := s.opts.Repos.List()
	if err != nil {
		s.serverError(c, err)
		return
	}
	rows := make([]indexRow, 0, len(metas))
	for _, m := range metas {
		if m.Visibility == repo.Unlisted {
			continue
		}
		rows = append(rows, s.indexRow(m))
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Last.After(rows[j].Last) })
	s.render(c, http.StatusOK, "index", indexPage{base: s.base("", "repos"), Repos: rows})
}

// indexRow reads what the index shows of one repo. It opens the repo with
// OpenRead, like every other page, and closes it again before the next
// one: OpenRead refuses a repo that a delete or rename is waiting on, so a
// busy index page can't keep it from moving, and a repo that is being moved
// is shown as busy rather than guessed at.
func (s *Server) indexRow(m repo.Meta) indexRow {
	row := indexRow{Name: m.Name, Description: m.Description, Mirror: m.Mirror, Locked: m.Locked, Last: m.Created}
	r, closeRepo, err := s.opts.Repos.OpenRead(m.Name)
	switch {
	case errors.Is(err, repo.ErrInUse):
		row.Busy = true
		return row
	case err != nil:
		return row // gone since List, or unreadable: nothing more to say
	}
	defer func() { _ = closeRepo() }()
	if rv, err := resolveRev(r, ""); err == nil {
		row.Last = rv.Commit.Committer.When
	} else {
		row.Empty = true
	}
	return row
}

// --- per-repo pages ----------------------------------------------------------

// repoPage is the common data of every page under /repo/NAME.
type repoPage struct {
	base
	Repo     repo.Meta
	Tab      string // code, commits, refs, log
	Rev      *rev   // nil for an empty repo
	Path     string // current path in the tree, "" for root
	Crumbs   []crumb
	HTTPURL  string
	SSHURL   string
	Branches []refInfo
	Tags     []refInfo
	View     string // tree, blob, commits: where the ref picker should link
	Mirror   *MirrorInfo
}

type crumb struct{ Name, Path string }

// repoURL is the one builder of links into a repo:
// /repo/NAME[/view][/path][?h=ref][&params]. Empty parts are left out;
// params are already encoded ("k=v").
func repoURL(name, view, fpath, ref string, params ...string) string {
	u := "/repo/" + name
	if view != "" {
		u += "/" + view
	}
	if fpath != "" {
		u += "/" + escapePath(fpath)
	}
	if ref != "" {
		params = append([]string{"h=" + url.QueryEscape(ref)}, params...)
	}
	if len(params) > 0 {
		u += "?" + strings.Join(params, "&")
	}
	return u
}

// ref is the ?h= value that keeps links on the current revision; "" for
// HEAD (and for an empty repo).
func (p repoPage) ref() string {
	if p.Rev == nil {
		return ""
	}
	return p.Rev.Query
}

// URL builds /repo/NAME/<view>/<path> on the current revision; view ""
// is the repo's summary.
func (p repoPage) URL(view, fpath string) string {
	return repoURL(p.Repo.Name, view, fpath, p.ref())
}

// With is URL plus one more query parameter (already encoded, "k=v").
func (p repoPage) With(view, fpath, param string) string {
	return repoURL(p.Repo.Name, view, fpath, p.ref(), param)
}

// PickURL is the URL for the same view at another ref (the ref picker).
func (p repoPage) PickURL(ref string) string {
	return repoURL(p.Repo.Name, cmp.Or(p.View, "tree"), p.Path, ref)
}

// errNoRepo means the name isn't a repository (or isn't a valid name).
var errNoRepo = errors.New("no such repository")

// closersKey is where a request's open repositories wait to be closed.
const closersKey = "superfund.closers"

// openNamed validates name, loads its metadata and opens it for this
// request with OpenRead; dispatch closes it when the request ends. Every
// page, raw file and download goes through here, so they all agree on
// what exists.
func (s *Server) openNamed(c *gin.Context, name string) (repo.Meta, *git.Repository, error) {
	if err := names.Validate(name); err != nil {
		return repo.Meta{}, nil, errNoRepo
	}
	meta, err := s.opts.Repos.Get(name)
	if errors.Is(err, repo.ErrNotFound) {
		return repo.Meta{}, nil, errNoRepo
	} else if err != nil {
		return repo.Meta{}, nil, err
	}
	r, closeRepo, err := s.opts.Repos.OpenRead(name)
	if errors.Is(err, repo.ErrNotFound) {
		return repo.Meta{}, nil, errNoRepo // deleted meanwhile
	} else if err != nil {
		return repo.Meta{}, nil, err
	}
	closers, _ := c.Get(closersKey)
	list, _ := closers.([]func() error)
	c.Set(closersKey, append(list, closeRepo))
	return meta, r, nil
}

// busyRetryAfter is the Retry-After (seconds) sent while a repository is
// busy: a move waits at most repo.DefaultBusyWait for its readers, so the
// repository is usually back (or gone) within a few seconds.
const busyRetryAfter = "5"

// busyMessage explains a 503 for a repository being moved or deleted.
const busyMessage = "This repository is busy (being moved or deleted); try again in a moment."

// openFailed answers a request whose repository openNamed could not open:
// 404 if there is no such repository, 503 with Retry-After while it is
// being moved or deleted (repo.ErrInUse from OpenRead; nothing is wrong,
// so nothing is logged as an error), 500 otherwise. Pages get an HTML
// error page (html true); raw files, downloads and git clients get plain
// text, which git shows to the user.
func (s *Server) openFailed(c *gin.Context, name string, err error, html bool) {
	switch {
	case errors.Is(err, errNoRepo):
		if html {
			s.notFound(c, "No such repository.")
		} else {
			plainError(c, http.StatusNotFound, "repository not found")
		}
	case errors.Is(err, repo.ErrInUse):
		s.log.Debug("repository busy", "repo", name, "path", c.Request.URL.Path)
		c.Header("Retry-After", busyRetryAfter)
		if html {
			s.render(c, http.StatusServiceUnavailable, "error",
				errorPage{base: s.base("Busy", ""), Status: http.StatusServiceUnavailable, Message: busyMessage})
		} else {
			plainError(c, http.StatusServiceUnavailable, busyMessage)
		}
	default:
		if html {
			s.serverError(c, err)
		} else {
			s.log.Error("open repo", "repo", name, "path", c.Request.URL.Path, "err", err)
			plainError(c, http.StatusInternalServerError, "internal server error")
		}
	}
}

// plainError writes a one-line text/plain error. It sets Content-Type
// itself because c.String keeps one already set (a git handler may have
// set its protocol type before finding out it can't answer).
func plainError(c *gin.Context, status int, msg string) {
	c.Header("Content-Type", "text/plain; charset=utf-8")
	c.String(status, msg+"\n")
}

// releaseRepos closes what openNamed opened for this request.
func (s *Server) releaseRepos(c *gin.Context) {
	closers, _ := c.Get(closersKey)
	list, _ := closers.([]func() error)
	for _, fn := range list {
		if err := fn(); err != nil {
			s.log.Warn("close repository", "path", c.Request.URL.Path, "err", err)
		}
	}
}

// openRepo loads meta, the git repo and the revision for a repo page. It
// writes the error page itself and returns ok=false on failure. An empty
// repo gives Rev == nil and ok=true.
func (s *Server) openRepo(c *gin.Context, name, tab string) (*repoPage, *git.Repository, bool) {
	meta, r, err := s.openNamed(c, name)
	if err != nil {
		s.openFailed(c, name, err, true)
		return nil, nil, false
	}
	p := &repoPage{base: s.base(name, "repos"), Repo: meta, Tab: tab}
	if meta.Mirror && s.opts.MirrorInfo != nil {
		if mi, ok := s.opts.MirrorInfo(name); ok {
			p.Mirror = &mi
		}
	}
	p.HTTPURL, p.SSHURL = s.cloneURLs(c, name)

	h := c.Query("h")
	if id := c.Query("id"); id != "" {
		h = id // cgit's ?id= names a commit; treat it the same
	}
	rv, err := resolveRev(r, h)
	switch {
	case errors.Is(err, errEmptyRepo):
	case err != nil:
		s.notFound(c, "No such branch, tag or commit: "+h)
		return nil, nil, false
	default:
		p.Rev = rv
	}
	if p.Rev != nil {
		if b, t, err := listRefs(r); err == nil {
			p.Branches, p.Tags = b[:min(len(b), maxRefPicker)], t[:min(len(t), maxRefPicker)]
		}
	}
	return p, r, true
}

// openPath is openRepo for the views of a path in the tree (tree, blob,
// commits): it also cleans rawPath and sets View, Path and Crumbs.
func (s *Server) openPath(c *gin.Context, name, tab, view, rawPath string) (*repoPage, *git.Repository, bool) {
	p, r, ok := s.openRepo(c, name, tab)
	if !ok {
		return nil, nil, false
	}
	fpath, valid := cleanPath(rawPath)
	if !valid {
		s.notFound(c, "No such path.")
		return nil, nil, false
	}
	p.View, p.Path = view, fpath
	acc := ""
	for part := range strings.SplitSeq(fpath, "/") {
		if part == "" {
			break // the root: no crumbs
		}
		acc = path.Join(acc, part)
		p.Crumbs = append(p.Crumbs, crumb{Name: part, Path: acc})
	}
	return p, r, true
}

// setTitle titles the page "what · repo · site"; what "" leaves the
// default, "repo · site".
func (p *repoPage) setTitle(what string) {
	if what != "" {
		p.Title = what + " · " + p.Repo.Name + " · " + p.Site
	}
}

// --- summary / tree ----------------------------------------------------------

type treePage struct {
	repoPage
	Entries []treeEntry
	// LastPending: some entries' last commits are still being worked out
	// (a long history); a later view has them.
	LastPending bool
	Latest      *object.Commit
	Readme      template.HTML
	ReadmeName  string
	ReadmePlain string // non-Markdown READMEs are shown preformatted
}

func (s *Server) summary(c *gin.Context, name string) {
	s.treeView(c, name, "", true)
}

func (s *Server) tree(c *gin.Context, name, p string) {
	s.treeView(c, name, p, false)
}

func (s *Server) treeView(c *gin.Context, name, rawPath string, summary bool) {
	page, r, ok := s.openPath(c, name, "code", "tree", rawPath)
	if !ok {
		return
	}
	fpath := page.Path
	if summary && page.Repo.Description != "" {
		page.Title = name + ": " + page.Repo.Description + " · " + page.Site
	} else if !summary {
		page.setTitle(fpath)
	}
	data := treePage{repoPage: *page}
	if page.Rev == nil {
		s.render(c, http.StatusOK, "empty", data)
		return
	}
	commit := page.Rev.Commit
	if !isDir(commit, fpath) {
		// A file: show it in the blob view instead.
		c.Redirect(http.StatusFound, page.URL("blob", fpath))
		return
	}
	entries, err := listTree(commit, fpath)
	if errors.Is(err, errNoPath) {
		s.notFound(c, "No such path at "+page.Rev.Name+".")
		return
	} else if err != nil {
		s.serverError(c, err)
		return
	}
	entryNames := make([]string, len(entries))
	for i, e := range entries {
		entryNames[i] = e.Name
	}
	last, pending := s.lastChanges(c.Request.Context(), r, name, commit, fpath, entryNames)
	data.LastPending = pending
	for i := range entries {
		entries[i].Last = last[entries[i].Name]
	}
	data.Entries = entries
	data.Latest = commit
	if fpath != "" {
		// The newest commit touching this directory, for the header bar.
		if cs, _, _, err := pathPage(c.Request.Context(), r, commit, fpath, 0, 1); err == nil && len(cs) > 0 {
			data.Latest = cs[0]
		}
	}
	s.findReadme(&data, commit, fpath)
	s.render(c, http.StatusOK, "tree", data)
}

// findReadme renders the directory's README, if there is one.
func (s *Server) findReadme(data *treePage, commit *object.Commit, dir string) {
	var best *treeEntry
	rank := func(n string) int {
		l := strings.ToLower(n)
		switch {
		case l == "readme.md" || l == "readme.markdown":
			return 3
		case l == "readme":
			return 2
		case strings.HasPrefix(l, "readme."):
			return 1
		}
		return 0
	}
	for i := range data.Entries {
		e := &data.Entries[i]
		if e.Dir || e.Submodule || e.Symlink || rank(e.Name) == 0 {
			continue
		}
		if best == nil || rank(e.Name) > rank(best.Name) {
			best = e
		}
	}
	if best == nil || best.Size > maxBlobView {
		return
	}
	content, _, err := readBlob(commit, best.Path, maxBlobView)
	if err != nil || content == nil || render.IsBinary(content) {
		return
	}
	data.ReadmeName = best.Name
	if render.IsMarkdown(best.Name) {
		data.Readme = render.Markdown(content, dir, data.linkResolver())
	} else {
		data.ReadmePlain = string(content)
	}
}

// linkResolver points Markdown links at the blob view and images at raw,
// on the current revision.
func (p repoPage) linkResolver() render.LinkResolver {
	return func(target string, image bool) string {
		if image {
			return p.URL("raw", target)
		}
		if target == "" {
			return p.URL("tree", "")
		}
		return p.URL("blob", target)
	}
}

// --- blob / raw --------------------------------------------------------------

type blobPage struct {
	repoPage
	Name     string
	Size     int64
	Lines    int
	Language string
	Binary   bool
	TooBig   bool
	Image    bool
	Markdown bool
	Plain    bool // ?plain=1: show Markdown as source
	Code     template.HTML
	Rendered template.HTML
}

// imageTypes are the image formats the blob view shows inline and raw
// serves as images. SVG is left out on purpose: it can carry script.
var imageTypes = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
	".gif": "image/gif", ".webp": "image/webp", ".ico": "image/x-icon", ".bmp": "image/bmp",
}

func (s *Server) blob(c *gin.Context, name, rawPath string) {
	page, _, ok := s.openPath(c, name, "code", "blob", rawPath)
	if !ok {
		return
	}
	fpath := page.Path
	if page.Rev == nil {
		s.notFound(c, "No such file.")
		return
	}
	page.setTitle(fpath)
	commit := page.Rev.Commit
	if isDir(commit, fpath) {
		c.Redirect(http.StatusFound, page.URL("tree", fpath))
		return
	}
	content, size, err := readBlob(commit, fpath, maxBlobView)
	if errors.Is(err, errNoPath) {
		s.notFound(c, "No such file at "+page.Rev.Name+".")
		return
	} else if err != nil {
		s.serverError(c, err)
		return
	}
	data := blobPage{repoPage: *page, Name: path.Base(fpath), Size: size}
	_, data.Image = imageTypes[strings.ToLower(path.Ext(fpath))]
	switch {
	case data.Image:
	case content == nil:
		data.TooBig = true
	case render.IsBinary(content):
		data.Binary = true
	default:
		data.Lines = render.CountLines(content)
		data.Language = render.Language(fpath, content)
		data.Markdown = render.IsMarkdown(fpath)
		data.Plain = c.Query("plain") == "1"
		if data.Markdown && !data.Plain {
			data.Rendered = render.Markdown(content, dirOf(fpath), data.linkResolver())
		} else {
			code, err := render.Highlight(fpath, content)
			if errors.Is(err, render.ErrTooLong) {
				// Small in bytes but too many lines: one table row each
				// would make a huge page. Point at raw, as for big files.
				data.TooBig = true
			} else if err != nil {
				s.serverError(c, err)
				return
			}
			data.Code = code
		}
	}
	s.render(c, http.StatusOK, "blob", data)
}

// raw serves a file's bytes. Text is always text/plain and only a few safe
// image types get their real type; nothing is ever served as HTML (§14.3).
func (s *Server) raw(c *gin.Context, name, rawPath string) {
	_, r, err := s.openNamed(c, name)
	if err != nil {
		s.openFailed(c, name, err, false)
		return
	}
	fpath, valid := cleanPath(rawPath)
	rv, err := resolveRev(r, c.Query("h"))
	if !valid || err != nil {
		c.String(http.StatusNotFound, "not found\n")
		return
	}
	f, err := rv.Commit.File(fpath)
	if err != nil {
		c.String(http.StatusNotFound, "not found\n")
		return
	}
	rd, err := f.Reader()
	if err != nil {
		c.String(http.StatusInternalServerError, "internal server error\n")
		return
	}
	defer rd.Close()

	h := c.Writer.Header()
	h.Set("Content-Security-Policy", rawCSP)
	h.Set("X-Content-Type-Options", "nosniff")
	if rv.Query != "" && len(rv.Query) == 40 {
		// Addressed by commit: immutable.
		h.Set("Cache-Control", "public, max-age=86400, immutable")
	} else {
		h.Set("Cache-Control", "no-cache")
	}

	// Sniff the start to tell text from binary.
	head := make([]byte, 8000)
	n, _ := io.ReadFull(rd, head)
	head = head[:n]
	ct, ok := imageTypes[strings.ToLower(path.Ext(fpath))]
	switch {
	case ok:
	case !render.IsBinary(head):
		ct = "text/plain; charset=utf-8"
	default:
		ct = "application/octet-stream"
		h.Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(path.Base(fpath)))
	}
	h.Set("Content-Type", ct)
	h.Set("Content-Length", strconv.FormatInt(f.Size, 10))
	c.Status(http.StatusOK)
	if c.Request.Method == http.MethodHead {
		return
	}
	if _, err := c.Writer.Write(head); err != nil {
		return
	}
	_, _ = io.Copy(c.Writer, rd)
}

// --- commits / commit ----------------------------------------------------------

type commitsPage struct {
	repoPage
	Rows    []graphRow
	Graph   bool // whole history: rows carry the graph; a path's history is a plain list
	All     bool // graph of every branch and tag
	Page    int
	More    bool
	Partial bool // path history: the search stopped before the root
}

// PageURL links to another page of the same history.
func (p commitsPage) PageURL(n int) string { return p.listURL(p.All, n) }

// AllURL toggles between this ref's history and every branch's.
func (p commitsPage) AllURL() string { return p.listURL(!p.All, 1) }

func (p commitsPage) listURL(all bool, n int) string {
	var params []string
	if all {
		params = append(params, "all=1")
	}
	if n > 1 {
		params = append(params, "page="+strconv.Itoa(n))
	}
	return repoURL(p.Repo.Name, "commits", p.Path, p.ref(), params...)
}

func (s *Server) commits(c *gin.Context, name, rawPath string) {
	page, r, ok := s.openPath(c, name, "commits", "commits", rawPath)
	if !ok {
		return
	}
	fpath := page.Path
	page.setTitle("Commits")
	data := commitsPage{repoPage: *page, Page: 1}
	if page.Rev == nil {
		s.render(c, http.StatusOK, "empty", treePage{repoPage: *page})
		return
	}
	if n, err := strconv.Atoi(c.Query("page")); err == nil && n > 1 {
		data.Page = n
	}
	skip := (data.Page - 1) * commitsPerPage
	if skip > maxCommitsSkip {
		s.notFound(c, "That page is too far back; browse from an older commit instead.")
		return
	}
	var err error
	if fpath != "" {
		// History of a path: parentage is simplified away, so no graph.
		var cs []*object.Commit
		cs, data.More, data.Partial, err = pathPage(c.Request.Context(), r, page.Rev.Commit, fpath, skip, commitsPerPage)
		if errors.Is(err, context.Canceled) {
			// The client went away mid-walk: nobody to render for, and
			// nothing went wrong on our side worth a 500 and an error log.
			c.Abort()
			return
		}
		for _, c := range cs {
			data.Rows = append(data.Rows, graphRow{Commit: c})
		}
	} else {
		var branches, tags []refInfo
		if branches, tags, err = listRefs(r); err != nil {
			s.serverError(c, err)
			return
		}
		data.All = c.Query("all") == "1"
		view, tips := graphView(page.Rev), []plumbing.Hash{page.Rev.Commit.Hash}
		if data.All {
			if all := tipsOf(branches, tags); len(all) > 0 {
				view, tips = graphViewAll, all
			}
		}
		data.Graph = true
		data.Rows, data.More, err = s.graphPage(c.Request.Context(), r, name, view, tips, skip, commitsPerPage)
		if errors.Is(err, context.Canceled) {
			c.Abort() // the client went away: nobody to render for, nothing to log
			return
		}
		labels := refLabels(branches, tags)
		for i := range data.Rows {
			data.Rows[i].Refs = labels[data.Rows[i].Commit.Hash.String()]
		}
	}
	if err != nil {
		s.serverError(c, err)
		return
	}
	for i := range data.Rows {
		data.Rows[i].Sig = sigs.Commit(data.Rows[i].Commit, s.opts.TrustedKey)
	}
	s.render(c, http.StatusOK, "commits", data)
}

type commitView struct {
	repoPage
	Commit  *object.Commit
	Subject string
	Body    string
	Parents []string
	Sig     *sigs.Info
	Files   []render.FileDiff
	Stats   render.DiffStats
}

func (s *Server) commit(c *gin.Context, name, sha string) {
	sha = strings.ToLower(strings.Trim(sha, "/"))
	page, r, ok := s.openRepo(c, name, "commits")
	if !ok {
		return
	}
	rv, err := resolveRev(r, sha)
	if err != nil || !isHex(sha) {
		s.notFound(c, "No such commit.")
		return
	}
	commit := rv.Commit
	if len(sha) < 40 {
		c.Redirect(http.StatusFound, repoURL(name, "commit", commit.Hash.String(), ""))
		return
	}
	// Browse links from a commit page stay on that commit.
	page.Rev = rv
	data := commitView{repoPage: *page, Commit: commit, Subject: subject(commit.Message), Body: body(commit.Message),
		Sig: sigs.Commit(commit, s.opts.TrustedKey)}
	data.setTitle(data.Subject)
	for _, p := range commit.ParentHashes {
		data.Parents = append(data.Parents, p.String())
	}

	ctx := c.Request.Context()
	to, err := commit.Tree()
	if err != nil {
		s.serverError(c, err)
		return
	}
	var from *object.Tree
	if commit.NumParents() > 0 {
		parent, err := commit.Parent(0)
		if err != nil {
			s.serverError(c, err)
			return
		}
		if from, err = parent.Tree(); err != nil {
			s.serverError(c, err)
			return
		}
	}
	changes, err := object.DiffTreeWithOptions(ctx, from, to, object.DefaultDiffTreeOptions)
	if err != nil {
		s.serverError(c, err)
		return
	}
	patch, err := changes.PatchContext(ctx)
	if err != nil {
		s.serverError(c, err)
		return
	}
	data.Files, data.Stats = render.BuildDiff(patch)
	s.render(c, http.StatusOK, "commit", data)
}

// --- refs ------------------------------------------------------------------------

func (s *Server) refs(c *gin.Context, name string) {
	page, r, ok := s.openRepo(c, name, "refs")
	if !ok {
		return
	}
	data := *page
	data.setTitle("Branches and tags")
	if page.Rev != nil {
		b, t, err := listRefs(r)
		if err != nil {
			s.serverError(c, err)
			return
		}
		data.Branches, data.Tags = b, t
	}
	s.render(c, http.StatusOK, "refs", data)
}

// --- event logs ------------------------------------------------------------------

type logRow struct {
	events.Event
	Text     string
	ShowAddr bool
	ShowRepo bool
}

type logPage struct {
	repoPage
	Rows []logRow
	Next string // cursor for older events
}

func (s *Server) eventRows(evs []events.Event, showRepo bool) []logRow {
	showAddr := s.opts.Config().Log.WebShowRemoteAddr
	rows := make([]logRow, 0, len(evs))
	for _, ev := range evs {
		rows = append(rows, logRow{Event: ev, Text: ev.Summary(), ShowAddr: showAddr && ev.Actor.RemoteAddr != "", ShowRepo: showRepo && ev.Repo != ""})
	}
	return rows
}

func (s *Server) repoLog(c *gin.Context, name string) {
	page, _, ok := s.openRepo(c, name, "log")
	if !ok {
		return
	}
	evs, next, err := s.opts.Events.List(events.Query{Repo: name, Before: c.Query("before")})
	if err != nil {
		s.notFound(c, "Bad log position.")
		return
	}
	data := logPage{repoPage: *page, Rows: s.eventRows(evs, false), Next: next}
	data.setTitle("Log")
	s.render(c, http.StatusOK, "log", data)
}

// globalLog is the server-wide event log (§12.2): global events plus
// those of repos with global_log on.
func (s *Server) globalLog(c *gin.Context) {
	evs, next, err := s.opts.Events.List(events.Query{Before: c.Query("before")})
	if err != nil {
		s.notFound(c, "Bad log position.")
		return
	}
	data := logPage{repoPage: repoPage{base: s.base("Log", "log")}, Rows: s.eventRows(evs, true), Next: next}
	s.render(c, http.StatusOK, "log", data)
}

// dirOf is the directory of a repo path, "" for the root.
func dirOf(p string) string {
	if d := path.Dir(p); d != "." {
		return d
	}
	return ""
}
