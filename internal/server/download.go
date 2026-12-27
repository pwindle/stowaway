package server

import (
	"archive/zip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"stowaway/internal/repo"
)

// stallTimeout is how long a download may make no progress.
const stallTimeout = 2 * time.Minute

// rollingWriter replaces the server's write timeout, which would cut off large
// downloads, by a limit on every single write.
type rollingWriter struct {
	http.ResponseWriter
	rc *http.ResponseController
}

func newRollingWriter(w http.ResponseWriter) rollingWriter {
	return rollingWriter{w, http.NewResponseController(w)}
}

func (w rollingWriter) Write(p []byte) (int, error) {
	_ = w.rc.SetWriteDeadline(time.Now().Add(stallTimeout)) // unsupported in tests only
	return w.ResponseWriter.Write(p)
}

func (w rollingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// downloadLink gives the page a URL the browser can download by itself, as it
// cannot send the session key with it.
func (s *Server) downloadLink(_ http.ResponseWriter, r *http.Request) (any, error) {
	id, ok := r.Context().Value(sessionKey{}).(digest)
	if !ok {
		return nil, &apiError{http.StatusForbidden, "unauthorized", "Only a signed-in browser needs download links."}
	}
	var q struct {
		Path string `json:"path"`
	}
	if err := decode(r, &q); err != nil {
		return nil, err
	}
	u, err := url.ParseRequestURI(q.Path)
	if err != nil || !isDownload(u) || strings.Contains(q.Path, "#") {
		return nil, badRequest("path must be a file or zip download of a backup.")
	}
	target, ticket, ok := downloadTarget(u)
	if !ok || ticket != "" || u.Query().Has("ticket") {
		return nil, badRequest("path must be a file or zip download of a backup.")
	}
	return struct {
		URL string `json:"url"`
	}{q.Path + "&ticket=" + s.auth.newTicket(id, target)}, nil
}

// isDownload reports whether u is /api/snapshots/{id}/file or zip, with a query.
func isDownload(u *url.URL) bool {
	p := strings.Split(u.EscapedPath(), "/")
	return u.Scheme == "" && u.Host == "" && u.RawQuery != "" && len(p) == 5 && p[0] == "" &&
		p[1] == "api" && p[2] == "snapshots" && p[3] != "" && p[3] != "." && p[3] != ".." &&
		(p[4] == "file" || p[4] == "zip")
}

// downloadFile sends one file of a snapshot. path names it inside the snapshot;
// the local file system is never consulted.
func (s *Server) downloadFile(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("path")
	if p == "" {
		s.fail(w, r, badRequest("path is required."))
		return
	}
	rp, err := s.svc.Repo(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	f, e, err := rp.OpenFile(r.Context(), r.PathValue("id"), p)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	defer f.Close()
	if e.Type != repo.TypeFile {
		s.fail(w, r, badRequest("This is not a file."))
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", attachment(e.Name))
	http.ServeContent(newRollingWriter(w), r, "", e.ModTime, f) // handles Range
}

// downloadZip streams the selected files and directories as a zip.
func (s *Server) downloadZip(w http.ResponseWriter, r *http.Request) {
	paths := r.URL.Query()["path"]
	if len(paths) == 0 {
		s.fail(w, r, badRequest("path is required."))
		return
	}
	ctx := r.Context()
	rp, err := s.svc.Repo(ctx)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	snap, err := rp.Snapshot(ctx, r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// Find everything selected before the answer starts, to report mistakes.
	var selected []repo.Entry
	for _, p := range paths {
		e, err := lookup(ctx, rp, snap.ID, p)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		selected = append(selected, e)
	}

	name := "stowaway-" + snap.ID[:min(len(snap.ID), 8)]
	if len(selected) == 1 && selected[0].Path != "/" {
		name = selected[0].Name
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", attachment(name+".zip"))
	if r.Method == http.MethodHead {
		return
	}
	z := &zipper{repo: rp, snapshot: snap.ID, zw: zip.NewWriter(newRollingWriter(w)), used: map[string]bool{}}
	for _, e := range selected {
		if e.Path == "/" {
			err = z.children(ctx, "/", "", 0)
		} else {
			err = z.add(ctx, e, "", 0)
		}
		if err != nil {
			break
		}
	}
	if err == nil {
		err = z.zw.Close()
	}
	if err != nil {
		if ctx.Err() == nil {
			s.logf("server: zip: %s", scrub(err.Error()))
		}
		// Break the connection: a truncated zip must not look complete.
		panic(http.ErrAbortHandler)
	}
}

// lookup finds the entry at a snapshot path through its parent directory.
func lookup(ctx context.Context, rp Repository, snapshot, p string) (repo.Entry, error) {
	if !strings.HasPrefix(p, "/") {
		return repo.Entry{}, badRequest("path must start with /.")
	}
	p = path.Clean(p)
	if p == "/" {
		return repo.Entry{Path: "/", Type: repo.TypeDir}, nil
	}
	entries, err := rp.List(ctx, snapshot, path.Dir(p))
	if err != nil {
		return repo.Entry{}, err
	}
	for _, e := range entries {
		if e.Name == path.Base(p) {
			e.Path = p
			return e, nil
		}
	}
	return repo.Entry{}, fmt.Errorf("%q: %w", p, repo.ErrNotFound)
}

const maxDepth = 512

type zipper struct {
	repo     Repository
	snapshot string
	zw       *zip.Writer
	used     map[string]bool // names in the zip, lower case
}

func (z *zipper) children(ctx context.Context, dir, prefix string, depth int) error {
	entries, err := z.repo.List(ctx, z.snapshot, dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		// Do not rely on e.Path: it must be below dir for the walk to end.
		if e.Name == "" || e.Name == "." || e.Name == ".." || strings.Contains(e.Name, "/") {
			continue // not a child: following it could go round for ever
		}
		e.Path = path.Join(dir, e.Name)
		if err := z.add(ctx, e, prefix, depth); err != nil {
			return err
		}
	}
	return nil
}

func (z *zipper) add(ctx context.Context, e repo.Entry, prefix string, depth int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if depth > maxDepth {
		return fmt.Errorf("directories are nested too deeply at %q", e.Path)
	}
	switch e.Type {
	case repo.TypeDir:
		name := z.unique(prefix, zipName(e.Name), "")
		h := &zip.FileHeader{Name: name + "/", Modified: e.ModTime}
		if _, err := z.zw.CreateHeader(h); err != nil {
			return err
		}
		return z.children(ctx, e.Path, name+"/", depth+1)
	case repo.TypeFile:
		f, _, err := z.repo.OpenFile(ctx, z.snapshot, e.Path)
		if err != nil {
			return err
		}
		defer f.Close()
		base := zipName(e.Name)
		ext := path.Ext(base)
		if ext == base {
			ext = ""
		}
		name := z.unique(prefix, strings.TrimSuffix(base, ext), ext)
		out, err := z.zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: e.ModTime})
		if err != nil {
			return err
		}
		_, err = io.Copy(out, f)
		return err
	}
	return nil // links and special files are left out
}

// unique returns prefix+stem+ext, numbered if that name is taken.
func (z *zipper) unique(prefix, stem, ext string) string {
	name := prefix + stem + ext
	for i := 2; z.used[strings.ToLower(name)]; i++ {
		name = prefix + stem + " (" + strconv.Itoa(i) + ")" + ext
	}
	z.used[strings.ToLower(name)] = true
	return name
}

// zipName turns an entry name into one harmless path component: never "..",
// a drive, or something with a separator.
func zipName(s string) string {
	s = strings.ToValidUTF8(s, "_")
	s = strings.Map(func(c rune) rune {
		switch {
		case c == '/' || c == '\\' || c == ':':
			return '_'
		case unicode.IsControl(c):
			return -1
		}
		return c
	}, s)
	if strings.Trim(s, ". ") == "" {
		return "_" // also "..", which Windows may see in ".. "
	}
	return s
}

// attachment builds a Content-Disposition value that is safe for any file name
// (RFC 6266 and 5987).
func attachment(name string) string {
	name = strings.ToValidUTF8(name, "_")
	name = strings.Map(func(c rune) rune {
		switch {
		case unicode.IsControl(c) || unicode.Is(unicode.Bidi_Control, c):
			return -1 // bidi controls can disguise the extension
		case c == '/' || c == '\\':
			return '_'
		}
		return c
	}, name)
	for len(name) > 240 {
		_, n := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-n]
	}
	if strings.Trim(name, ". ") == "" {
		name = "download"
	}
	var plain, encoded strings.Builder
	for _, c := range name {
		if c < 0x20 || c > 0x7e || c == '"' || c == '\\' || c == '%' {
			plain.WriteByte('_')
		} else {
			plain.WriteRune(c)
		}
	}
	for _, b := range []byte(name) {
		if 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z' || '0' <= b && b <= '9' || strings.IndexByte("!#$&+-.^_`|~", b) >= 0 {
			encoded.WriteByte(b)
		} else {
			fmt.Fprintf(&encoded, "%%%02X", b)
		}
	}
	return `attachment; filename="` + plain.String() + `"; filename*=UTF-8''` + encoded.String()
}
