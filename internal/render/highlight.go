// Package render turns repository content into safe HTML for the web UI
// (DESIGN.md §14.2): syntax-highlighted source, sanitized Markdown, and
// unified diffs.
package render

import (
	"bytes"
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

// StyleName is the chroma style used for code. Light, to match the UI.
const StyleName = "github"

var formatter = chromahtml.New(
	chromahtml.WithClasses(true), // CSS classes, so the strict CSP needs no inline styles
	chromahtml.WithLineNumbers(true),
	chromahtml.LineNumbersInTable(true),
	chromahtml.WithLinkableLineNumbers(true, "L"),
	chromahtml.TabWidth(4),
)

// HighlightCSS returns the stylesheet for highlighted code.
func HighlightCSS() []byte {
	var b bytes.Buffer
	_ = formatter.WriteCSS(&b, styles.Get(StyleName))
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

// Highlight renders text as a highlighted table with linkable line numbers
// (#L1, #L2, ...). Files over MaxHighlightSize are rendered without
// highlighting but still with line numbers.
func Highlight(filename string, content []byte) (template.HTML, error) {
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
