package webdavstore

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
)

const propfindBody = `<?xml version="1.0" encoding="utf-8"?>` +
	`<d:propfind xmlns:d="DAV:"><d:prop><d:resourcetype/><d:getcontentlength/><d:getlastmodified/></d:prop></d:propfind>`

// errMissing means the server has nothing at the address.
var errMissing = errors.New("nothing there")

type multistatus struct {
	XMLName   xml.Name `xml:"DAV: multistatus"`
	Responses []struct {
		Href     string `xml:"DAV: href"`
		Status   string `xml:"DAV: status"`
		Propstat []struct {
			Status string `xml:"DAV: status"`
			Prop   struct {
				ResourceType struct {
					Collection *struct{} `xml:"DAV: collection"`
				} `xml:"DAV: resourcetype"`
				Length   *string `xml:"DAV: getcontentlength"`
				Modified string  `xml:"DAV: getlastmodified"`
			} `xml:"DAV: prop"`
		} `xml:"DAV: propstat"`
	} `xml:"DAV: response"`
}

type entry struct {
	path    string // decoded and cleaned
	dir     bool
	size    int64 // -1 if the server did not say
	modTime time.Time
}

// statusOK reports whether a "HTTP/1.1 200 OK" line, if any, is a success.
func statusOK(line string) bool {
	f := strings.Fields(line)
	return line == "" || (len(f) >= 2 && strings.HasPrefix(f[1], "2"))
}

func parseMultistatus(r io.Reader, base *url.URL) ([]entry, error) {
	var ms multistatus
	if err := xml.NewDecoder(r).Decode(&ms); err != nil {
		return nil, fmt.Errorf("unreadable directory listing: %w", err)
	}
	var out []entry
	for _, resp := range ms.Responses {
		u, err := url.Parse(strings.TrimSpace(resp.Href))
		if err != nil {
			return nil, errors.New("unreadable address in directory listing")
		}
		if !statusOK(resp.Status) {
			return nil, fmt.Errorf("incomplete directory listing: %q for one entry", resp.Status)
		}
		e := entry{path: path.Clean("/" + base.ResolveReference(u).Path), size: -1}
		found := false
		for _, ps := range resp.Propstat {
			if !statusOK(ps.Status) {
				// "Not found" is how a folder says it has no length. Any other
				// failure may hide that an entry is a folder.
				if st := strings.Fields(ps.Status); len(st) < 2 || st[1] != "404" {
					return nil, fmt.Errorf("incomplete directory listing: %q for a property", ps.Status)
				}
				continue
			}
			found = true
			if ps.Prop.ResourceType.Collection != nil {
				e.dir = true
			}
			if ps.Prop.Length != nil {
				if n, err := strconv.ParseInt(strings.TrimSpace(*ps.Prop.Length), 10, 64); err == nil && n >= 0 {
					e.size = n
				}
			}
			if t, err := http.ParseTime(strings.TrimSpace(ps.Prop.Modified)); err == nil {
				e.modTime = t
			}
		}
		if !found {
			return nil, errors.New("incomplete directory listing: an entry has no properties")
		}
		out = append(out, e)
	}
	if len(out) == 0 {
		return nil, errors.New("empty directory listing")
	}
	return out, nil
}

// propfind returns the entries at u, or errMissing.
func (s *store) propfind(ctx context.Context, u *url.URL, depth, name string) ([]entry, error) {
	res, err := s.do(ctx, "PROPFIND", u, map[string]string{
		"Depth":        depth,
		"Content-Type": "application/xml; charset=utf-8",
	}, []byte(propfindBody))
	if err != nil {
		return nil, err
	}
	defer drain(res)
	switch res.StatusCode {
	case http.StatusMultiStatus:
	case http.StatusNotFound, http.StatusConflict:
		return nil, errMissing
	default:
		return nil, statusError("list", name, res.StatusCode)
	}
	entries, err := parseMultistatus(res.Body, res.Request.URL)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("webdav: list %s: %w", name, err)
	}
	return entries, nil
}

// children removes the folder's own entry from a Depth 1 listing. A proxy may
// report paths under another prefix than the one requested, so the folder is
// also recognised as the parent of everything else.
func children(entries []entry, want string) ([]entry, error) {
	self := -1
	for i, e := range entries {
		if e.path == path.Clean("/"+want) {
			self = i
			break
		}
		if self < 0 || len(e.path) < len(entries[self].path) {
			self = i
		}
	}
	dir := entries[self].path
	if !entries[self].dir {
		return nil, errors.New("not a folder")
	}
	var out []entry
	for i, e := range entries {
		if i == self {
			continue
		}
		if path.Dir(e.path) != dir {
			return nil, errors.New("directory listing does not include the folder itself")
		}
		out = append(out, e)
	}
	return out, nil
}
