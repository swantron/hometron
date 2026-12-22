package main

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"net/http"
	"path"
	"time"
)

// The dashboard: one page (web/index.html), its stylesheet and scripts (web/assets), its
// service worker and manifest, and generated icons, all built into the binary.

//go:embed web
var webFS embed.FS

func webRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		b, _ := webFS.ReadFile("web/index.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Write(b)
	})

	static := func(path, ctype string, body func() []byte, cache string) {
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", ctype)
			w.Header().Set("Cache-Control", cache)
			w.Write(body())
		})
	}
	embedded := func(name string) func() []byte {
		return func() []byte { b, _ := webFS.ReadFile("web/" + name); return b }
	}
	static("/sw.js", "text/javascript; charset=utf-8", embedded("sw.js"), "no-cache") // browsers re-check it anyway
	static("/manifest.webmanifest", "application/manifest+json", embedded("manifest.webmanifest"), "no-cache")
	for path, size := range map[string]int{"/icon-192.png": 192, "/icon-512.png": 512, "/apple-touch-icon.png": 180} {
		static(path, "image/png", func() []byte { return iconPNG(size) }, "public, max-age=604800")
	}

	// The page's stylesheet and scripts (web/assets). no-cache plus an ETag: the browser
	// re-checks on every load and gets a 304 unless a deploy changed the file.
	mux.HandleFunc("GET /assets/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		ctype := map[string]string{".js": "text/javascript; charset=utf-8", ".css": "text/css; charset=utf-8"}[path.Ext(name)]
		b, err := webFS.ReadFile("web/assets/" + name)
		if ctype == "" || err != nil {
			http.NotFound(w, r)
			return
		}
		sum := sha256.Sum256(b)
		w.Header().Set("Content-Type", ctype)
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:8])+`"`)
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(b))
	})

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok\n")) })
}
