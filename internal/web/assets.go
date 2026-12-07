package web

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"sync"

	"github.com/indrora/superfund/internal/render"
)

// assetVersion is a hash of every static asset in this build. Asset URLs
// carry it (?v=…), so they can be cached forever and an upgrade still gets
// fresh CSS and JS on the next page load.
var assetVersion = sync.OnceValue(func() string {
	h := sha256.New()
	_ = fs.WalkDir(assets, "static", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		b, err := fs.ReadFile(assets, p)
		if err != nil {
			return nil
		}
		h.Write([]byte(p))
		h.Write(b)
		return nil
	})
	h.Write(render.HighlightCSS())
	return hex.EncodeToString(h.Sum(nil))[:12]
})

// assetURL is the versioned URL of a static file ("style.css").
func assetURL(name string) string { return "/static/" + name + "?v=" + assetVersion() }
