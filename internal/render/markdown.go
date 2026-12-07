package render

import (
	"bytes"
	"html/template"
	"net/url"
	"path"
	"regexp"
	"strings"

	"github.com/microcosm-cc/bluemonday"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	goldhtml "github.com/yuin/goldmark/renderer/html"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// LinkResolver maps a repository-relative link target in a Markdown file to
// a URL. target is already cleaned and relative to the repository root (no
// leading slash); image says whether it's an <img> (which should point at raw
// content) or a link (which should point at the browser).
type LinkResolver func(target string, image bool) string

// IsMarkdown reports whether a file name looks like Markdown.
func IsMarkdown(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".md", ".markdown", ".mdown", ".mkd", ".mkdn":
		return true
	}
	return false
}

// policy is the sanitizer applied to every rendered document. Raw HTML in
// Markdown is allowed through goldmark and then cleaned here, which is how
// READMEs keep things like <details> and <img align> without being able to
// run script.
var policy = func() *bluemonday.Policy {
	p := bluemonday.UGCPolicy()
	p.AllowAttrs("class").Matching(regexp.MustCompile(`^language-[\w+#.-]+$`)).OnElements("code")
	p.AllowAttrs("id").Matching(regexp.MustCompile(`^[\w-]+$`)).OnElements("h1", "h2", "h3", "h4", "h5", "h6")
	// GFM task lists.
	p.AllowAttrs("type").Matching(regexp.MustCompile(`^checkbox$`)).OnElements("input")
	p.AllowAttrs("checked", "disabled").OnElements("input")
	p.AllowAttrs("align").Matching(regexp.MustCompile(`^(left|right|center)$`)).OnElements("img", "p", "div", "h1", "h2", "h3", "td", "th")
	p.AllowAttrs("width", "height").Matching(regexp.MustCompile(`^\d{1,4}%?$`)).OnElements("img")
	p.RequireNoReferrerOnLinks(true)
	return p
}()

// Markdown renders source as sanitized HTML. resolve (may be nil) rewrites
// relative links and images so they work from the web UI.
func Markdown(source []byte, docDir string, resolve LinkResolver) template.HTML {
	md := goldmark.New(
		goldmark.WithExtensions(extension.GFM),
		goldmark.WithParserOptions(
			parser.WithAutoHeadingID(),
			parser.WithASTTransformers(util.Prioritized(&linkRewriter{dir: docDir, resolve: resolve}, 100)),
		),
		goldmark.WithRendererOptions(goldhtml.WithUnsafe()), // sanitized below
	)
	var b bytes.Buffer
	if err := md.Convert(source, &b); err != nil {
		return template.HTML("<p>could not render this document</p>")
	}
	return template.HTML(policy.SanitizeBytes(b.Bytes())) //nolint:gosec // sanitized
}

// linkRewriter points relative links and images at the right repo URLs.
type linkRewriter struct {
	dir     string // directory of the document, relative to the repo root
	resolve LinkResolver
}

func (lr *linkRewriter) Transform(doc *ast.Document, _ text.Reader, _ parser.Context) {
	if lr.resolve == nil {
		return
	}
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch v := n.(type) {
		case *ast.Link:
			v.Destination = lr.rewrite(v.Destination, false)
		case *ast.Image:
			v.Destination = lr.rewrite(v.Destination, true)
		}
		return ast.WalkContinue, nil
	})
}

func (lr *linkRewriter) rewrite(dest []byte, image bool) []byte {
	d := string(dest)
	if d == "" || strings.HasPrefix(d, "#") || strings.HasPrefix(d, "//") {
		return dest
	}
	u, err := url.Parse(d)
	if err != nil || u.Scheme != "" || u.Host != "" {
		return dest // absolute URL (or unparseable): leave for the sanitizer
	}
	p := u.Path
	if strings.HasPrefix(p, "/") {
		p = strings.TrimPrefix(path.Clean(p), "/")
	} else {
		p = path.Clean(path.Join(lr.dir, p))
	}
	if p == "." || strings.HasPrefix(p, "../") || p == ".." {
		p = "" // links can't climb out of the repo
	}
	out := lr.resolve(p, image)
	if u.Fragment != "" {
		out += "#" + u.Fragment
	}
	return []byte(out)
}
