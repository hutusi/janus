package server

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"net/http"
	"path"
	"strings"
	"time"
)

//go:embed static
var staticFS embed.FS

// assetURLs maps a file in static/ to the URL it is served at, and assetFiles
// maps that URL back to its content. The URL carries a hash of the content, so a
// browser may keep the file forever and still pick up a new one on the first page
// load after an upgrade.
var assetURLs, assetFiles = loadAssets()

func loadAssets() (urls map[string]string, files map[string][]byte) {
	entries, err := staticFS.ReadDir("static")
	if err != nil {
		panic(err) // the directory is compiled in
	}
	urls, files = make(map[string]string), make(map[string][]byte)
	for _, e := range entries {
		data, err := staticFS.ReadFile("static/" + e.Name())
		if err != nil {
			panic(err)
		}
		sum := sha256.Sum256(data)
		ext := path.Ext(e.Name())
		url := fmt.Sprintf("/static/%s-%s%s", strings.TrimSuffix(e.Name(), ext), hex.EncodeToString(sum[:6]), ext)
		urls[e.Name()], files[url] = url, data
	}
	return urls, files
}

// assetURL is the "asset" template function. An unknown name fails the render, so
// a typo in a template is caught by the first test that loads the page.
func assetURL(name string) (string, error) {
	url, ok := assetURLs[name]
	if !ok {
		return "", fmt.Errorf("no static file %q", name)
	}
	return url, nil
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	data, ok := assetFiles[r.URL.Path]
	if !ok {
		http.NotFound(w, r)
		return
	}
	// Explicit, because nosniff makes browsers refuse a stylesheet or script with
	// the wrong type and ServeContent could take one from the host's mime.types.
	w.Header().Set("Content-Type", assetTypes[path.Ext(r.URL.Path)])
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
}

var assetTypes = map[string]string{
	".css": "text/css; charset=utf-8",
	".js":  "text/javascript; charset=utf-8",
}

// contentSecurityPolicy lets a page load only what this binary serves, and no
// inline script or style. The dashboard renders text that anyone who can push or
// open a merge request controls (branch names, commit titles, log output). The
// templates escape it; this is what holds if one ever fails to.
const contentSecurityPolicy = "default-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// securityHeaders sets the browser protections on every response. nosniff matters
// most for logs: they are arbitrary bytes a pipeline wrote, and must stay the
// text/plain they are labelled as.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY") // frame-ancestors, for older browsers
		next.ServeHTTP(w, r)
	})
}
