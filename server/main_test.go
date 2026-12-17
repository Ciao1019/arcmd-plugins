package main

import (
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSingleAccount(t *testing.T) {
	s := davTestStore(t)
	for _, cfg := range [][2]string{{"", "test"}, {"name", ""}, {"name", "CHANGE_ME"}, {"a:b", "pass"}} {
		if _, err := handler(s, cfg[0], cfg[1]); err == nil {
			t.Fatal("accepted unset or invalid credentials")
		}
	}
	const secret = "a-temporary:test-password"
	h, err := handler(s, "name", secret)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		path, user, pass string
		want             int
	}{
		{"/", "", "", 404}, {"/api/admin/setup", "", "", 404}, {"/dav/", "", "", 401}, {"/dav/", "name", "wrong", 401},
		{"/dav/", "other", secret, 401}, {"/dav/", "name", secret, 207},
	} {
		r := httptest.NewRequest("PROPFIND", c.path, nil)
		if c.user != "" {
			r.SetBasicAuth(c.user, c.pass)
		}
		r.Header.Set("Depth", "0")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.want || w.Code == 401 && w.Header().Get("WWW-Authenticate") == "" {
			t.Fatalf("unexpected %s result: %d", c.path, w.Code)
		}
	}
}

type interrupted struct{}

func (interrupted) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestMountedFilesAndInterruptedUpload(t *testing.T) {
	dir := t.TempDir()
	s, err := openStorage(dir)
	if err != nil {
		t.Fatal(err)
	}
	root := "/dav/ArcMD/"
	requestDAV(t, s, "MKCOL", root, "", 201)
	requestDAV(t, s, "MKCOL", root+"notes/", "", 201)
	name := "ArcMD/notes/hello.md"
	body := "# Hello\n"
	tag := requestDAV(t, s, "PUT", "/dav/"+name, body, 201).Header().Get("ETag")
	_, _, err = s.change(name, httptest.NewRequest("PUT", "/dav/"+name, io.MultiReader(strings.NewReader("partial"), interrupted{})))
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected upload failure, got %v", err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil || string(data) != body {
		t.Fatalf("original file lost: %q %v", data, err)
	}
	items, err := os.ReadDir(dir)
	if err != nil || len(items) != 1 || items[0].Name() != "ArcMD" {
		t.Fatal("unexpected extra files on the mount")
	}
	s, err = openStorage(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got := requestDAV(t, s, "GET", "/dav/"+name, "", 200)
	if got.Body.String() != body || got.Header().Get("ETag") != tag {
		t.Fatal("contents or tag changed after restart")
	}
	if err := os.Symlink("notes", filepath.Join(dir, "ArcMD", "link")); err == nil {
		requestDAV(t, s, "GET", root+"link/hello.md", "", 403)
		requestDAV(t, s, "PUT", root+"link/note.md", "test", 403)
	}
}

func TestCredentialAndOriginChecks(t *testing.T) {
	s := davTestStore(t)
	for _, cfg := range [][2]string{{"a\u00a0b", "secret"}, {"u\x00", "secret"}, {"u", "a\nb"}, {"u", " secret"}} {
		if _, err := handler(s, cfg[0], cfg[1]); err == nil {
			t.Fatal("accepted invalid credentials")
		}
	}
	h, err := handler(s, "name", "word:two")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		key, val string
		code     int
	}{
		{"Authorization", "Basic ignored", 401},
		{"Sec-Fetch-Site", "cross-site", 403},
		{"Origin", "https://other.example", 403},
	} {
		r := httptest.NewRequest("MKCOL", "/dav/ArcMD/", nil)
		r.SetBasicAuth("name", "word:two")
		r.Header.Add(tc.key, tc.val)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.code {
			t.Fatalf("%s: got %d, want %d", tc.key, w.Code, tc.code)
		}
	}
}

func TestDAVNoSymlinkAliases(t *testing.T) {
	s := davTestStore(t)
	requestDAV(t, s, "MKCOL", "/dav/ArcMD/", "", 201)
	outside := filepath.Join(t.TempDir(), "private.md")
	if err := os.WriteFile(outside, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(s.root.Name(), "ArcMD", "link.md")); err != nil {
		t.Skip(err)
	}
	for _, method := range []string{"GET", "HEAD", "DELETE", "PUT", "PROPFIND"} {
		requestDAV(t, s, method, "/dav/ArcMD/link.md", "", 403, "Depth", "0")
	}
	if b, err := os.ReadFile(outside); err != nil || string(b) != "private" {
		t.Fatal("changed outside file")
	}
}
