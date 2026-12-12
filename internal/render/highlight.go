// Package render turns repository content into safe HTML for the web UI
// (DESIGN.md §14.2): syntax-highlighted source, sanitized Markdown, and
// unified diffs.
package render

import (
	"bytes"
	"errors"
	"html/template"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/alecthomas/chroma/v2"
	chromahtml "github.com/alecthomas/chroma/v2/formatters/html"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/alecthomas/chroma/v2/styles"
)

// MaxHighlightSize is the largest file that gets syntax highlighting. Bigger
// text files are shown plain; this keeps one huge file from tying up the
// server (§14.2).
const MaxHighlightSize = 1 << 20

// MaxLines is the most lines Highlight renders. Every line becomes a
// table row with its own anchor, about 130 bytes of HTML even when the
// line is empty, so the byte limits alone don't bound the page: 4 MB of
// newlines would be over 500 MB of HTML. 20,000 lines of code is a few
// MB of HTML, already more than a browser displays comfortably, and few
// hand-written files are longer.
const MaxLines = 20_000

// ErrTooLong is returned by Highlight for text of more than MaxLines lines.
var ErrTooLong = errors.New("render: too many lines to show")

// StyleName is the chroma style used for code in the UI's light scheme,
// DarkStyleName the one used in its dark scheme.
const (
	StyleName     = "github"
	DarkStyleName = "github-dark"
)

var formatter = chromahtml.New(
	chromahtml.WithClasses(true), // CSS classes, so the strict CSP needs no inline styles
	chromahtml.WithLineNumbers(true),
	chromahtml.LineNumbersInTable(true),
	chromahtml.WithLinkableLineNumbers(true, "L"),
	chromahtml.TabWidth(4),
)

// HighlightCSS returns the stylesheet for highlighted code: the light
// style and the dark one, each under a media query so that exactly one
// applies, following the UI's own dark scheme (static/style.css).
//
// The two are kept apart rather than layering dark over light: the styles
// don't colour the same set of tokens, and a token only the light style
// colours would keep its dark-on-white colour on a dark page.
func HighlightCSS() []byte {
	var b bytes.Buffer
	// styles.Get falls back to a default style for an unknown name. A
	// light fallback as the dark style would be unreadable, so without a
	// dark style the light one serves both schemes, unwrapped.
	dark, ok := styles.Registry[DarkStyleName]
	if !ok || dark == nil {
		_ = formatter.WriteCSS(&b, styles.Get(StyleName))
		return b.Bytes()
	}
	// "not all and (…dark)" rather than "(…light)": a browser without the
	// feature then gets the light style instead of none.
	b.WriteString("@media not all and (prefers-color-scheme: dark) {\n")
	_ = formatter.WriteCSS(&b, styles.Get(StyleName))
	b.WriteString("}\n@media (prefers-color-scheme: dark) {\n")
	_ = formatter.WriteCSS(&b, dark)
	b.WriteString("}\n")
	return b.Bytes()
}

// IsBinary reports whether content looks like binary data: a NUL byte in the
// first 8000 bytes (git's own heuristic) or invalid UTF-8 there.
func IsBinary(content []byte) bool {
	head := content
	if len(head) > 8000 {
		head = head[:8000]
	}
	if bytes.IndexByte(head, 0) >= 0 {
		return true
	}
	// Don't fail on a multi-byte rune cut off at the 8000-byte boundary.
	for i := 0; i < 4 && len(head) > 0 && !utf8.Valid(head); i++ {
		head = head[:len(head)-1]
	}
	return !utf8.Valid(head)
}

// Language returns the display name of the lexer chosen for a file, or "".
func Language(filename string, content []byte) string {
	if l := pickLexer(filename, content); l != nil && l.Config() != nil && l != lexers.Fallback {
		return l.Config().Name
	}
	return ""
}

func pickLexer(filename string, content []byte) chroma.Lexer {
	if l := lexers.Match(path.Base(filename)); l != nil {
		return l
	}
	// Content sniffing is only worth it for small files.
	if len(content) < 64*1024 {
		if l := lexers.Analyse(string(content)); l != nil {
			return l
		}
	}
	return nil
}

// CountLines is the number of lines in text; a last line without a
// newline counts.
func CountLines(content []byte) int {
	n := bytes.Count(content, []byte("\n"))
	if len(content) > 0 && content[len(content)-1] != '\n' {
		n++
	}
	return n
}

// Highlight renders text as a highlighted table with linkable line numbers
// (#L1, #L2, ...). Files over MaxHighlightSize are rendered without
// highlighting but still with line numbers. Text of more than MaxLines
// lines gives ErrTooLong.
func Highlight(filename string, content []byte) (template.HTML, error) {
	if CountLines(content) > MaxLines {
		return "", ErrTooLong
	}
	var lexer chroma.Lexer
	if len(content) <= MaxHighlightSize {
		lexer = pickLexer(filename, content)
	}
	if lexer == nil {
		lexer = lexers.Fallback
	}
	lexer = chroma.Coalesce(lexer)
	src := strings.ReplaceAll(string(content), "\r\n", "\n")
	it, err := lexer.Tokenise(nil, src)
	if err != nil {
		return "", err
	}
	var b bytes.Buffer
	if err := formatter.Format(&b, styles.Get(StyleName), it); err != nil {
		return "", err
	}
	// chroma escapes all token text, so its output is safe to embed.
	return template.HTML(b.String()), nil //nolint:gosec
}
