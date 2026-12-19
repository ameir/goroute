package web

import (
	"bytes"
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"time"
)

//go:embed all:dist
var content embed.FS

// spaHandler serves the static export from dist and falls back to index.html
// for extensionless GET/HEAD paths that do not map to a real file, so client
// deep links survive a reload. Dashboard navigation is path-based, e.g.
// /providers/opencode or /combos/salam, so those must resolve to index.html
// and let the client router take over. Assets, files with extensions, and
// /_next/ keep the FileServer 404.
type spaHandler struct {
	files     http.Handler
	fsys      fs.FS
	indexHTML []byte
	indexTime time.Time
}

func Handler() http.Handler {
	distFS, err := fs.Sub(content, "dist")
	if err != nil {
		panic(err)
	}
	indexHTML, err := fs.ReadFile(distFS, "index.html")
	if err != nil {
		panic(err)
	}
	info, err := fs.Stat(distFS, "index.html")
	if err != nil {
		panic(err)
	}
	return &spaHandler{
		files:     http.FileServer(http.FS(distFS)),
		fsys:      distFS,
		indexHTML: indexHTML,
		indexTime: info.ModTime(),
	}
}

func (h *spaHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if (r.Method == http.MethodGet || r.Method == http.MethodHead) && h.shouldFallback(r.URL.Path) {
		http.ServeContent(w, r, "index.html", h.indexTime, bytes.NewReader(h.indexHTML))
		return
	}
	h.files.ServeHTTP(w, r)
}

func (h *spaHandler) shouldFallback(urlPath string) bool {
	if !strings.HasPrefix(urlPath, "/") {
		urlPath = "/" + urlPath
	}
	clean := path.Clean(urlPath)
	if clean == "/" || strings.HasPrefix(clean, "/_next/") {
		return false
	}
	if path.Ext(clean) != "" {
		return false
	}
	if _, err := fs.Stat(h.fsys, strings.TrimPrefix(clean, "/")); err == nil {
		return false
	}
	return true
}
