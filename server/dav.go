package main

import (
	"encoding/xml"
	"errors"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	davPrefix      = "/dav/"
	maxDAVFileSize = 60 << 20
	davMethods     = "OPTIONS, PROPFIND, MKCOL, GET, HEAD, PUT, DELETE"
)

// Validate the original URL before any cleaning, including encoded separators.
func davName(u *url.URL) (string, bool) {
	raw, ok := strings.CutPrefix(u.EscapedPath(), davPrefix)
	if !ok || strings.Contains(raw, "%2f") || strings.Contains(raw, "%2F") {
		return "", false
	}
	if raw == "" {
		return "", true
	}
	name := strings.TrimSuffix(strings.TrimPrefix(u.Path, davPrefix), "/")
	if name != "ArcMD" && !strings.HasPrefix(name, "ArcMD/") {
		return "", false
	}
	return name, fs.ValidPath(name) && !strings.Contains(name, "\\") && strings.IndexFunc(name, unicode.IsControl) < 0
}

type statusError int

func (e statusError) Error() string { return http.StatusText(int(e)) }

func davStatus(err error) int {
	var code statusError
	var large *http.MaxBytesError
	switch {
	case errors.As(err, &code):
		return int(code)
	case errors.As(err, &large):
		return 413
	case errors.Is(err, fs.ErrNotExist):
		return 404
	case errors.Is(err, fs.ErrPermission):
		return 403
	case errors.Is(err, io.ErrUnexpectedEOF):
		return 400
	}
	log.Printf("storage: %v", err)
	return 500
}

func serveDAV(w http.ResponseWriter, r *http.Request, store *storage) {
	h := w.Header()
	h.Set("Cache-Control", "private, no-store, no-transform")
	h.Set("X-Content-Type-Options", "nosniff")
	name, ok := davName(r.URL)
	if !ok {
		http.NotFound(w, r)
		return
	}
	h.Set("DAV", "1")
	h.Set("Allow", davMethods)
	if err := store.dav(w, r, name); err != nil {
		code := davStatus(err)
		http.Error(w, http.StatusText(code), code)
	}
}

func (store *storage) dav(w http.ResponseWriter, r *http.Request, name string) error {
	h := w.Header()
	collection := name == "" || name == "ArcMD" || strings.HasSuffix(r.URL.Path, "/")
	switch r.Method {
	case http.MethodOptions:
		w.WriteHeader(http.StatusNoContent)
	case "PROPFIND":
		depth := strings.TrimSpace(r.Header.Get("Depth"))
		if depth != "0" && depth != "1" {
			return statusError(403)
		}
		// The official plugin always requests the same four properties.
		if _, err := io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, 64<<10)); err != nil {
			return err
		}
		items, err := store.list(name, depth == "1")
		if err != nil {
			return err
		}
		if collection && !items[0].IsDir() {
			return statusError(404)
		}
		if !davAllowed(r, items[0]) {
			return statusError(412)
		}
		davMultiStatus(w, items)
	case http.MethodGet, http.MethodHead:
		if collection {
			return statusError(405)
		}
		item, data, err := store.open(name)
		if err != nil {
			return err
		}
		defer data.Close()
		// ServeContent handles conditional reads, ranges, HEAD and timestamps.
		// Never let the browser interpret user-provided HTML or SVG as active content.
		h.Set("Content-Type", "application/octet-stream")
		h.Set("ETag", item.ETag)
		http.ServeContent(w, r, name, item.ModTime(), data)
	case "MKCOL", http.MethodPut, http.MethodDelete:
		if name == "" || collection && r.Method != "MKCOL" {
			return statusError(405)
		}
		if r.Method == http.MethodPut {
			if r.ContentLength > maxDAVFileSize {
				return statusError(413)
			}
			if r.Header.Get("Content-Range") != "" {
				return statusError(400)
			}
			r.Body = http.MaxBytesReader(w, r.Body, maxDAVFileSize)
		} else if r.Method == "MKCOL" && r.ContentLength != 0 {
			return statusError(415)
		}
		item, code, err := store.change(name, r)
		if err != nil {
			return err
		}
		if item.ETag != "" {
			h.Set("ETag", item.ETag)
		}
		if item.FileInfo != nil {
			h.Set("Last-Modified", item.ModTime().UTC().Format(http.TimeFormat))
		}
		w.WriteHeader(code)
	default:
		return statusError(405)
	}
	return nil
}

// Only If-None-Match accepts weak tags. A wildcard must be the entire
// field, never part of a quoted tag. Our SHA-256 tags never contain commas.
func davAllowed(r *http.Request, item entry) bool {
	exists := item.FileInfo != nil
	matches := func(tags string, weak bool) bool {
		if !exists || tags == "" {
			return false
		}
		if strings.TrimSpace(tags) == "*" {
			return true
		}
		for s := range strings.SplitSeq(tags, ",") {
			s = strings.TrimSpace(s)
			if weak {
				s = strings.TrimPrefix(s, "W/")
			}
			if s != "" && s == item.ETag {
				return true
			}
		}
		return false
	}
	if tags := strings.Join(r.Header.Values("If-Match"), ","); tags != "" {
		if !matches(tags, false) {
			return false
		}
	} else if since := r.Header.Get("If-Unmodified-Since"); exists && since != "" {
		if t, err := http.ParseTime(since); err == nil && item.ModTime().Truncate(time.Second).After(t) {
			return false
		}
	}
	return !matches(strings.Join(r.Header.Values("If-None-Match"), ","), true)
}

type davResponse struct {
	XMLName    xml.Name  `xml:"response"`
	Href       string    `xml:"href"`
	Collection *struct{} `xml:"propstat>prop>resourcetype>collection,omitempty"`
	Length     string    `xml:"propstat>prop>getcontentlength,omitempty"`
	Modified   string    `xml:"propstat>prop>getlastmodified,omitempty"`
	ETag       string    `xml:"propstat>prop>getetag,omitempty"`
	Status     string    `xml:"propstat>status"`
}

func davMultiStatus(w http.ResponseWriter, items []entry) {
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = io.WriteString(w, xml.Header+`<multistatus xmlns="DAV:">`)
	enc := xml.NewEncoder(w)
	for _, item := range items {
		resp := davResponse{
			Href:     (&url.URL{Path: davPrefix + item.Path}).EscapedPath(),
			Status:   "HTTP/1.1 200 OK",
			Modified: item.ModTime().UTC().Format(http.TimeFormat),
		}
		if item.IsDir() {
			resp.Collection = &struct{}{}
			resp.Href = strings.TrimSuffix(resp.Href, "/") + "/"
		} else {
			resp.Length = strconv.FormatInt(item.Size(), 10)
			resp.ETag = item.ETag
		}
		if err := enc.Encode(resp); err != nil {
			return
		}
	}
	_, _ = io.WriteString(w, "</multistatus>")
}
