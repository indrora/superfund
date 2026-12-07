package web

import (
	"fmt"
	"html/template"
	"io/fs"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/indrora/superfund/internal/gitutil"
)

// parseTemplates builds one template set per page: the shared layout and
// partials plus that page's file, so every page can define "content".
func parseTemplates() (map[string]*template.Template, error) {
	shared, err := template.New("").Funcs(funcs).ParseFS(assets, "templates/_*.html")
	if err != nil {
		return nil, fmt.Errorf("web: shared templates: %w", err)
	}
	files, err := fs.Glob(assets, "templates/*.html")
	if err != nil {
		return nil, err
	}
	pages := map[string]*template.Template{}
	for _, f := range files {
		name := strings.TrimSuffix(path.Base(f), ".html")
		if strings.HasPrefix(name, "_") {
			continue
		}
		t, err := shared.Clone()
		if err != nil {
			return nil, err
		}
		if t, err = t.ParseFS(assets, f); err != nil {
			return nil, fmt.Errorf("web: template %s: %w", f, err)
		}
		pages[name] = t
	}
	return pages, nil
}

var funcs = template.FuncMap{
	"asset": assetURL,
	"short": shortHash,
	"iso":   func(t time.Time) string { return t.UTC().Format(time.RFC3339) },
	"date": func(t time.Time) string {
		if t.IsZero() {
			return ""
		}
		return t.UTC().Format("2006-01-02 15:04 UTC")
	},
	"size": humanSize,
	"plural": func(n int, one, many string) string {
		if n == 1 {
			return fmt.Sprintf("%d %s", n, one)
		}
		return fmt.Sprintf("%d %s", n, many)
	},
	"pathq":     escapePath,
	"subject":   subject,
	"dirOfPath": dirOf,
	"add":       func(a, b int) int { return a + b },
	"diffClass": func(k byte) string {
		switch k {
		case '+':
			return "add"
		case '-':
			return "del"
		case '@':
			return "hunk"
		}
		return "ctx"
	},
	"diffSign": func(k byte) string {
		switch k {
		case '+':
			return "+"
		case '-':
			return "-"
		}
		return " "
	},
	"lineNo": func(n int) string {
		if n == 0 {
			return ""
		}
		return fmt.Sprint(n)
	},
}

// shortHash abbreviates a commit hash for display, everywhere the same.
func shortHash(h string) string { return gitutil.ShortHash(h) }

// escapePath escapes each segment of a repo path for use in a URL path.
func escapePath(p string) string {
	if p == "" {
		return ""
	}
	parts := strings.Split(p, "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return strings.Join(parts, "/")
}

func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit && exp < 4; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTP"[exp])
}
