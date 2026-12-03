// Package webui serves the web UI embedded in the binary.
//
// The UI is built from apps/web and copied into ./dist by `mise run web:embed`. When
// dist has no index.html (e.g. a fresh clone), a placeholder page explains how to
// build it.
package webui

import (
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

//go:embed all:dist
var embedded embed.FS

const placeholder = `<!doctype html>
<meta charset="utf-8">
<title>TELETYPE</title>
<style>body{font:16px/1.5 system-ui,sans-serif;max-width:40rem;margin:4rem auto;padding:0 1rem}</style>
<h1>TELETYPE</h1>
<p>The runtime is running, but this binary was built without the web UI.</p>
<p>Build it with <code>mise run web:embed</code>, then rebuild the runtime. During development, run
<code>mise run dev:web</code> instead.</p>
`

// Handler serves the embedded UI as a single-page app: unknown paths without a file
// extension fall back to index.html.
func Handler() http.Handler {
	dist, err := fs.Sub(embedded, "dist")
	if err != nil {
		panic(err)
	}
	index, err := fs.ReadFile(dist, "index.html")
	if err != nil {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(placeholder))
		})
	}
	files := http.FileServerFS(dist)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if p == "" || p == "index.html" || (path.Ext(p) == "" && !exists(dist, p)) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			_, _ = w.Write(index)
			return
		}
		if strings.HasPrefix(p, "assets/") {
			// Vite fingerprints asset filenames, so they can be cached forever.
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		files.ServeHTTP(w, r)
	})
}

func exists(fsys fs.FS, name string) bool {
	_, err := fs.Stat(fsys, name)
	return err == nil
}
