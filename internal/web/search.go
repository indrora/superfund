package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/indrora/superfund/internal/repo"
	"github.com/indrora/superfund/internal/search"
)

// Searcher is what the web UI needs from the search service.
type Searcher interface {
	Search(ctx context.Context, req search.Request) (*search.Results, error)
}

type searchPage struct {
	repoPage
	Query    string
	Results  *search.Results
	Error    string
	Disabled bool
	PerRepo  bool
}

// ResultURL links a result line to the file at the first ref that has it.
func (p searchPage) ResultURL(f search.File, line int) string {
	u := "/repo/" + f.Repo + "/blob/" + escapePath(f.Path)
	if len(f.Branches) > 0 {
		u += "?h=" + url.QueryEscape(f.Branches[0])
	}
	if line > 0 {
		u += "#L" + strconv.Itoa(line)
	}
	return u
}

// globalSearch is /search?q=: every listed repo (§10.2).
func (s *Server) globalSearch(c *gin.Context) {
	data := searchPage{repoPage: repoPage{base: s.base("Search", "search")}, Query: c.Query("q")}
	if s.opts.Search == nil {
		data.Disabled = true
		s.render(c, http.StatusOK, "search", data)
		return
	}
	var hidden []string
	metas, err := s.opts.Repos.List()
	if err != nil {
		s.serverError(c, err)
		return
	}
	for _, m := range metas {
		if m.Visibility == repo.Unlisted {
			hidden = append(hidden, m.Name)
		}
	}
	s.runSearch(c, &data, search.Request{Query: data.Query, Hidden: hidden})
}

// repoSearch is /repo/NAME/search?q=.
func (s *Server) repoSearch(c *gin.Context, name string) {
	page, _, ok := s.openRepo(c, name, "search")
	if !ok {
		return
	}
	data := searchPage{repoPage: *page, Query: c.Query("q"), PerRepo: true}
	data.Title = "Search · " + name + " · " + page.Site
	if s.opts.Search == nil {
		data.Disabled = true
		s.render(c, http.StatusOK, "search", data)
		return
	}
	s.runSearch(c, &data, search.Request{Query: data.Query, Repo: name})
}

func (s *Server) runSearch(c *gin.Context, data *searchPage, req search.Request) {
	status := http.StatusOK
	if req.Query != "" {
		res, err := s.opts.Search.Search(c.Request.Context(), req)
		switch {
		case errors.Is(err, search.ErrBadQuery):
			data.Error = err.Error()
			status = http.StatusBadRequest
		case err != nil:
			s.log.Warn("search failed", "query", req.Query, "err", err)
			data.Error = "The search failed. Try a narrower query."
			status = http.StatusInternalServerError
		default:
			data.Results = res
		}
	}
	s.render(c, status, "search", *data)
}
