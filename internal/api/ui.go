package api

import (
	"embed"
	"io/fs"
	"mime"
	"net/http"
	"path"
)

// The dashboard is a shell, one stylesheet, one script and two images: a brand
// mark for the sidebar and login card, and a tab icon. They are embedded so the
// binary stays self-contained and the page cannot drift from the handlers it
// talks to.
//
//go:embed web/index.html web/style.css web/app.js web/logo.png web/favicon.png
var uiFS embed.FS

// ui serves the embedded dashboard.
//
// The set of paths is a closed list rather than a directory listing, because
// this handler is the whole surface of the owner UI and there is nothing else
// it should ever be able to reach. Unknown paths are a 404, and so is a
// directory.
func ui() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		name := "web/index.html"
		if p := path.Clean(r.URL.Path); p != "/" {
			name = "web" + p
		}
		data, err := fs.ReadFile(uiFS, name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		switch ct := mime.TypeByExtension(path.Ext(name)); {
		case ct != "":
			w.Header().Set("Content-Type", ct)
		case path.Ext(name) == ".css":
			w.Header().Set("Content-Type", "text/css; charset=utf-8")
		case path.Ext(name) == ".js":
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		}
		// The assets are versioned with the binary, so a stale page is a real
		// hazard after an upgrade: always revalidate rather than guess.
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(data)
	})
}
