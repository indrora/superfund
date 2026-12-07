package web

import (
	"strings"
	"testing"
)

func TestAssetVersioning(t *testing.T) {
	f := newFixture(t)
	_, body := f.get(t, "/")
	want := assetURL("style.css")
	if !strings.Contains(body, `href="`+want+`"`) {
		t.Fatalf("page doesn't link %s", want)
	}
	res, css := f.get(t, want)
	if cc := res.Header.Get("Cache-Control"); !strings.Contains(cc, "immutable") || !strings.Contains(css, "sigpop") {
		t.Errorf("versioned: Cache-Control %q", cc)
	}
	// An old or missing version must be revalidated, never cached for long.
	for _, u := range []string{"/static/style.css", "/static/style.css?v=old"} {
		res, _ := f.get(t, u)
		if cc := res.Header.Get("Cache-Control"); cc != "no-cache" {
			t.Errorf("%s: Cache-Control %q", u, cc)
		}
	}
}
