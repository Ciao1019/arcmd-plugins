package main

import (
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

const davTestRoot = "/dav/"

func davTestStore(t *testing.T) *storage {
	t.Helper()
	s, err := openStorage(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func requestDAV(t *testing.T, s *storage, method, target, body string, want int, headers ...string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	serveDAV(w, req, s)
	if w.Code != want {
		t.Fatalf("%s %s: got %d, want %d: %s", method, target, w.Code, want, w.Body)
	}
	return w
}

func TestDAVDiscoveryAndFiles(t *testing.T) {
	s := davTestStore(t)
	root := davTestRoot + "ArcMD/"
	opts := requestDAV(t, s, "OPTIONS", davTestRoot, "", 204)
	if opts.Header().Get("DAV") != "1" || !strings.Contains(opts.Header().Get("Allow"), "PROPFIND") {
		t.Fatal("missing DAV capabilities")
	}
	find := func(target, depth string, n int) []davResponse {
		t.Helper()
		w := requestDAV(t, s, "PROPFIND", target, `<D:propfind xmlns:D="DAV:"><D:allprop/></D:propfind>`, 207, "Depth", depth)
		var listing struct {
			XMLName xml.Name      `xml:"DAV: multistatus"`
			Items   []davResponse `xml:"response"`
		}
		if err := xml.Unmarshal(w.Body.Bytes(), &listing); err != nil || len(listing.Items) != n {
			t.Fatalf("unexpected PROPFIND response (%v): %s", err, w.Body)
		}
		return listing.Items
	}
	if item := find(davTestRoot, "0", 1)[0]; item.Href != davTestRoot || item.Collection == nil {
		t.Fatalf("bad root: %+v", item)
	}
	requestDAV(t, s, "PROPFIND", root, "", 404, "Depth", "1")
	requestDAV(t, s, "MKCOL", root+"missing/", "", 409)
	requestDAV(t, s, "MKCOL", root, "", 201)
	requestDAV(t, s, "MKCOL", root, "", 405)
	dir := root + url.PathEscape("资料 & 目录") + "/"
	requestDAV(t, s, "MKCOL", dir, "", 201)
	file := dir + url.PathEscape("笔记 # + 100% 中文.md")
	body := "# 笔记\n"
	put := requestDAV(t, s, "PUT", file, body, 201)
	tag, mod := put.Header().Get("ETag"), put.Header().Get("Last-Modified")
	if _, err := http.ParseTime(mod); err != nil || !strings.HasPrefix(tag, `"`) || !strings.HasSuffix(tag, `"`) {
		t.Fatalf("expected strong quoted ETag and HTTP date, got %q and %q", tag, mod)
	}
	find(dir, "0", 1)
	find(root, "1", 2)
	items := find(dir, "1", 2)
	if items[0].Collection == nil || items[0].Href != dir || items[1].Collection != nil || items[1].Href != file ||
		items[1].Length != strconv.Itoa(len(body)) || items[1].ETag != tag || items[1].Modified != mod || items[1].Status != "HTTP/1.1 200 OK" {
		t.Fatalf("unexpected properties: %+v", items)
	}
	for _, method := range []string{"GET", "HEAD"} {
		w := requestDAV(t, s, method, file, "", 200)
		if w.Header().Get("ETag") != tag || w.Header().Get("Last-Modified") != mod || w.Header().Get("Content-Length") != items[1].Length ||
			method == "GET" && w.Body.String() != body || method == "HEAD" && w.Body.Len() != 0 {
			t.Fatalf("unexpected %s response: %+v", method, w)
		}
	}
	requestDAV(t, s, "GET", file, "", 304, "If-Modified-Since", mod)
	requestDAV(t, s, "GET", file, "", 304, "If-None-Match", "W/"+tag)
	requestDAV(t, s, "GET", file, "", 412, "If-Match", "W/"+tag)
	requestDAV(t, s, "GET", file, "", 200, "If-Match", `"old", `+tag)
	requestDAV(t, s, "DELETE", dir, "", 405)
	requestDAV(t, s, "DELETE", strings.TrimSuffix(dir, "/"), "", 405)
	requestDAV(t, s, "DELETE", file, "", 412, "If-Match", `"stale"`)
	requestDAV(t, s, "DELETE", file, "", 204, "If-Match", tag)
	requestDAV(t, s, "GET", file, "", 404)
	requestDAV(t, s, "MKCOL", dir+".arcmd/", "", 201)
	requestDAV(t, s, "MKCOL", dir+".arcmd/templates/", "", 201)
}

func TestDAVIndexConcurrentUpdate(t *testing.T) {
	s := davTestStore(t)
	root := davTestRoot + "ArcMD/"
	requestDAV(t, s, "MKCOL", root, "", 201)
	requestDAV(t, s, "MKCOL", root+".arcmd-sync/", "", 201)
	index := root + ".arcmd-sync/spaces.json"
	requestDAV(t, s, "PUT", index, "missing", 412, "If-Match", "*")
	w := requestDAV(t, s, "PUT", index, "base", 201, "If-None-Match", "*")
	tag := w.Header().Get("ETag")
	requestDAV(t, s, "PUT", index, "duplicate", 412, "If-None-Match", "*")
	results := make(chan int, 2)
	for _, data := range []string{"desktop", "laptop"} {
		go func() {
			req := httptest.NewRequest("PUT", index, strings.NewReader(data))
			req.Header.Set("If-Match", tag)
			w := httptest.NewRecorder()
			serveDAV(w, req, s)
			results <- w.Code
		}()
	}
	first, second := <-results, <-results
	if min(first, second) != 204 || max(first, second) != 412 {
		t.Fatalf("two updates from the same revision returned %d, %d", first, second)
	}
	current := requestDAV(t, s, "GET", index, "", 200)
	if current.Header().Get("ETag") == tag || current.Body.String() != "desktop" && current.Body.String() != "laptop" {
		t.Fatalf("unexpected index response: %+v", current)
	}
}

func TestDAVRejectUnsafePathsAndMethods(t *testing.T) {
	// Check URL decoding independently of platform-specific filename rules.
	name := "ArcMD/资料 & <目录>/笔记 ?# + 100% 中文.md"
	raw := (&url.URL{Path: davTestRoot + name}).EscapedPath()
	if got, ok := davName(httptest.NewRequest("GET", raw, nil).URL); !ok || got != name {
		t.Fatalf("special characters did not round-trip: %q", got)
	}
	for _, target := range []string{
		"/", "/dav", "/dav//ArcMD/", "/dav/other/ArcMD/", "/dav%2FArcMD/",
		davTestRoot + "other/", davTestRoot + "ArcMDx/a", davTestRoot + "ArcMD/../a",
		davTestRoot + "ArcMD/%2e%2E/a", davTestRoot + "ArcMD/./a", davTestRoot + "ArcMD//a",
		davTestRoot + "ArcMD/a%2Fb", davTestRoot + "ArcMD/a%5cb", davTestRoot + "ArcMD/%00",
		davTestRoot + "ArcMD/%0A", davTestRoot + "ArcMD/%FF",
	} {
		requestDAV(t, nil, "PUT", target, "test", 404)
	}
	root := davTestRoot + "ArcMD/"
	requestDAV(t, nil, "PUT", root, "", 405)
	requestDAV(t, nil, "PUT", root+"a", "", 400, "Content-Range", "bytes 0-1/2")
	requestDAV(t, nil, "PROPFIND", root, "", 403, "Depth", "infinity")
	requestDAV(t, nil, "PROPFIND", root, strings.Repeat(" ", 65537), 413, "Depth", "1")
	requestDAV(t, nil, "MKCOL", root, "unknown body", 415)
	for _, method := range []string{"POST", "PATCH", "MOVE", "LOCK", "UNLOCK"} {
		requestDAV(t, nil, method, root, "", 405)
	}
}

type davFiller struct{}

func (davFiller) Read(buf []byte) (int, error) { return len(buf), nil }

func TestDAVFileSizeLimit(t *testing.T) {
	s := davTestStore(t)
	requestDAV(t, s, "MKCOL", davTestRoot+"ArcMD/", "", 201)
	for _, length := range []int64{maxDAVFileSize, maxDAVFileSize + 1, -1} {
		req := httptest.NewRequest("PUT", davTestRoot+"ArcMD/a.md", io.LimitReader(davFiller{}, maxDAVFileSize+1))
		req.ContentLength = length
		want := 413
		if length == maxDAVFileSize {
			req.Body = io.NopCloser(io.LimitReader(davFiller{}, length))
			want = 201
		}
		w := httptest.NewRecorder()
		serveDAV(w, req, s)
		if w.Code != want {
			t.Fatalf("Content-Length %d: got %d, want %d", length, w.Code, want)
		}
	}
}

func TestDAVConditionalHeaders(t *testing.T) {
	s := davTestStore(t)
	const target = "/dav/ArcMD/note.md"
	requestDAV(t, s, "MKCOL", "/dav/ArcMD/", "", 201)
	tag := requestDAV(t, s, "PUT", target, "hello world", 201).Header().Get("ETag")
	requestDAV(t, s, "DELETE", target, "", 412, "If-Match", `"opaque,*,token"`)
	requestDAV(t, s, "PUT", target, "no", 412, "If-Match", "W/"+tag)
	requestDAV(t, s, "PUT", target, "no", 412, "If-None-Match", "W/"+tag)
	requestDAV(t, s, "PUT", target, "no", 412, "If-Unmodified-Since", "Wed, 01 Jan 2020 00:00:00 GMT")
	requestDAV(t, s, "PROPFIND", target, "", 412, "If-Match", `"old"`, "Depth", "0")
	w := requestDAV(t, s, "GET", target, "", 206, "Range", "bytes=6-10", "If-Range", tag)
	if w.Body.String() != "world" || w.Header().Get("Content-Range") != "bytes 6-10/11" {
		t.Fatal("incorrect range")
	}
	requestDAV(t, s, "PUT", target, "new", 204, "If-Match", `"a,b", `+tag, "If-Unmodified-Since", "Wed, 01 Jan 2020 00:00:00 GMT")
}

func TestDAVIncompleteUpload(t *testing.T) {
	s := davTestStore(t)
	const target = "/dav/ArcMD/note.md"
	requestDAV(t, s, "MKCOL", "/dav/ArcMD/", "", 201)
	requestDAV(t, s, "PUT", target, "saved", 201)
	req := httptest.NewRequest("PUT", target, strings.NewReader("partial"))
	req.ContentLength++
	w := httptest.NewRecorder()
	serveDAV(w, req, s)
	if w.Code != 400 || requestDAV(t, s, "GET", target, "", 200).Body.String() != "saved" {
		t.Fatal("accepted an incomplete request")
	}
}

func TestDAVCommitRechecksVersion(t *testing.T) {
	s := davTestStore(t)
	const target = "/dav/ArcMD/note.md"
	requestDAV(t, s, "MKCOL", "/dav/ArcMD/", "", 201)
	tag := requestDAV(t, s, "PUT", target, "base", 201).Header().Get("ETag")
	reader, writer := io.Pipe()
	defer writer.Close()
	defer reader.Close()
	req := httptest.NewRequest("PUT", target, reader)
	req.Header.Set("If-Match", tag)
	result := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		serveDAV(w, req, s)
		result <- w.Code
	}()
	if _, err := io.WriteString(writer, "first"); err != nil {
		t.Fatal(err)
	}
	// A different client commits while the first client's body is in flight.
	requestDAV(t, s, "PUT", target, "second", 204, "If-Match", tag)
	writer.Close()
	if code := <-result; code != 412 {
		t.Fatalf("stale upload: got %d", code)
	}
	if body := requestDAV(t, s, "GET", target, "", 200).Body.String(); body != "second" {
		t.Fatalf("lost update: %q", body)
	}
}
