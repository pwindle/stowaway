package server

import (
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"
)

// Fixed types: the Windows registry can say anything about .js.
var contentTypes = map[string]string{
	".css":   "text/css; charset=utf-8",
	".html":  "text/html; charset=utf-8",
	".ico":   "image/x-icon",
	".js":    "text/javascript; charset=utf-8",
	".json":  "application/json; charset=utf-8",
	".png":   "image/png",
	".svg":   "image/svg+xml",
	".txt":   "text/plain; charset=utf-8",
	".woff2": "font/woff2",
}

// serveStatic serves one file of the UI. There are no directory listings.
func (s *Server) serveStatic(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/")
	if name == "" {
		name = "index.html"
	}
	// ValidPath refuses "..", empty elements and leading slashes. Backslashes
	// and colons could mean something to a file system on Windows.
	if !fs.ValidPath(name) || strings.ContainsAny(name, "\\:\x00") {
		http.NotFound(w, r)
		return
	}
	data, err := fs.ReadFile(s.ui, name) // fails for directories
	if err != nil {
		http.NotFound(w, r)
		return
	}
	ct := contentTypes[strings.ToLower(path.Ext(name))]
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	if r.Method != http.MethodHead {
		w.Write(data)
	}
}
