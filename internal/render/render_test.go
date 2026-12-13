package render

import (
	"strings"
	"testing"

	fdiff "github.com/go-git/go-git/v5/plumbing/format/diff"
)

func resolver(target string, image bool) string {
	if image {
		return "/raw/" + target
	}
	return "/blob/" + target
}

func TestMarkdownSanitizesAndRewrites(t *testing.T) {
	src := []byte(`# Title

<script>alert(1)</script>
<img src="x" onerror="alert(1)">
<a href="javascript:alert(1)">js</a>
<details><summary>more</summary>hidden</details>

[doc](docs/guide.md) [abs](/top.md) [up](../../../etc/passwd) [ext](https://example.com/) [frag](#title)
![logo](img/logo.png)

- [x] done
`)
	out := string(Markdown(src, "sub", resolver))
	for _, bad := range []string{"<script", "onerror", "javascript:"} {
		if strings.Contains(out, bad) {
			t.Errorf("output contains %q:\n%s", bad, out)
		}
	}
	for _, good := range []string{
		`href="/blob/sub/docs/guide.md"`,
		`href="/blob/top.md"`,
		`href="/blob/"`, // ../../../ can't escape the repo
		`href="https://example.com/"`,
		`href="#title"`,
		`src="/raw/sub/img/logo.png"`,
		`<details>`,
		`id="title"`,
		`type="checkbox"`,
	} {
		if !strings.Contains(out, good) {
			t.Errorf("output lacks %q:\n%s", good, out)
		}
	}
}

func TestIsBinary(t *testing.T) {
	cases := map[string]bool{
		"hello\nworld\n":                false,
		"héllo ünïcode":                 false,
		"PNG\x00\x01":                   true,
		"\xff\xfe\xfd not utf8":         true,
		strings.Repeat("a", 7999) + "é": false, // multi-byte rune straddling the 8000-byte window
	}
	for in, want := range cases {
		if got := IsBinary([]byte(in)); got != want {
			t.Errorf("IsBinary(%.20q) = %v, want %v", in, got, want)
		}
	}
}

func TestHighlight(t *testing.T) {
	out, err := Highlight("main.go", []byte("package main\n\nfunc main() { println(\"<b>\") }\n"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if !strings.Contains(s, `id="L3"`) || strings.Contains(s, "<b>") || !strings.Contains(s, "&lt;b&gt;") {
		t.Fatalf("highlight output:\n%s", s)
	}
	if Language("main.go", nil) != "Go" {
		t.Errorf("Language = %q", Language("main.go", nil))
	}
	if !strings.Contains(string(HighlightCSS()), ".chroma") {
		t.Error("no chroma CSS")
	}
}

// The highlight stylesheet carries a light and a dark style, each inside
// its own media query, so one never shows through the other.
func TestHighlightCSSSchemes(t *testing.T) {
	css := string(HighlightCSS())
	light := strings.Index(css, "@media not all and (prefers-color-scheme: dark) {")
	dark := strings.Index(css, "@media (prefers-color-scheme: dark) {")
	if light != 0 || dark <= light {
		t.Fatalf("media queries at %d (light) and %d (dark); want light first, at the start", light, dark)
	}
	for name, part := range map[string]string{"light": css[light:dark], "dark": css[dark:]} {
		if !strings.Contains(part, ".chroma") {
			t.Errorf("no chroma rules in the %s part", name)
		}
		if open, shut := strings.Count(part, "{"), strings.Count(part, "}"); open != shut {
			t.Errorf("%s part: %d opening braces, %d closing", name, open, shut)
		}
	}
	if css[light:dark] == strings.Replace(css[dark:], "@media (prefers-color-scheme: dark) {", "@media not all and (prefers-color-scheme: dark) {", 1) {
		t.Error("the dark part is the light style again")
	}
}

type chunk struct {
	content string
	op      fdiff.Operation
}

func (c chunk) Content() string       { return c.content }
func (c chunk) Type() fdiff.Operation { return c.op }

func TestHunks(t *testing.T) {
	lines := func(from, to int) string {
		var b strings.Builder
		for i := from; i <= to; i++ {
			b.WriteString("l")
			b.WriteString(string(rune('0' + i%10)))
			b.WriteString("\n")
		}
		return b.String()
	}
	// 10 equal lines, one changed line, 10 equal lines.
	rows := hunks([]fdiff.Chunk{
		chunk{lines(1, 10), fdiff.Equal},
		chunk{"old\n", fdiff.Delete},
		chunk{"new\n", fdiff.Add},
		chunk{lines(12, 21), fdiff.Equal},
	})
	var kinds strings.Builder
	for _, r := range rows {
		kinds.WriteByte(r.Kind)
	}
	// separator, 3 context, -, +, 3 context (trailing lines dropped)
	if got := kinds.String(); got != "@   -+   " {
		t.Fatalf("kinds = %q", got)
	}
	if rows[0].Text != "@@ -8 +8 @@" {
		t.Errorf("separator = %q", rows[0].Text)
	}
	if rows[4].Old != 11 || rows[5].New != 11 || rows[6].Old != 12 || rows[6].New != 12 {
		t.Errorf("line numbers wrong: %+v", rows[4:7])
	}
}
