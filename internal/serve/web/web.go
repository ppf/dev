// Package web is the phone page dev serve gives at /: static HTML, CSS, JS and fonts that read /v1/board and post to /v1.
package web

import (
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

//go:embed static
var static embed.FS

// types fixes the page's own types, as a system's mime tables may name JS otherwise.
var types = map[string]string{".css": "text/css; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".woff2": "font/woff2", ".txt": "text/plain; charset=utf-8",
	".ico": "image/x-icon", ".svg": "image/svg+xml", ".webmanifest": "application/manifest+json"}

// csp lets the page load and call only its own Mac, and allows framing only on the same origin (/manager).
const csp = "default-src 'self'; frame-ancestors 'self'; base-uri 'none'; form-action 'self'"

// Handler serves the page's files, index.html at /.
func Handler() http.Handler {
	sub, err := fs.Sub(static, "static")
	if err != nil {
		panic(err)
	}
	files := http.FileServerFS(sub)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/manager" {
			r2 := *r
			u := *r.URL
			u.Path = "/manager.html"
			r2.URL = &u
			r = &r2
		} else if r.URL.Path != "/" && strings.HasSuffix(r.URL.Path, "/") {
			// No directory listing (fonts/)
			http.NotFound(w, r)
			return
		}
		if t, ok := types[path.Ext(r.URL.Path)]; ok {
			w.Header().Set("Content-Type", t)
		}
		w.Header().Set("Content-Security-Policy", csp)
		// A reload after an upgrade gets the new files
		w.Header().Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	})
}
