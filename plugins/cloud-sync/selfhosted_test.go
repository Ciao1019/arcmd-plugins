package main

import (
	"encoding/base64"
	"net/http"
	"strings"
	"testing"
)

func TestSelfHostedUsesFixedDAVAndSeparateCredentials(t *testing.T) {
	e := newMockHostEnv()
	e.attach(t)
	e.secrets["webdavPassword"] = "unrelated"
	e.secrets["selfHostedPassword"] = "p:a ss"
	cfg := map[string]any{
		"provider": "selfhosted", "selfHostedDomain": " Sync.Example.com:8443 ", "selfHostedUsername": "alice",
		"webdavURL": "http://other.invalid/", "webdavRoot": "ignored", "allowInsecureHTTP": true,
	}
	e.config = cfg
	client, err := backendFromConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var called bool
	e.httpFn = func(req hostRequest, _ []byte) (hostReply, []byte, error) {
		called = true
		wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:p:a ss"))
		if req.Method != "PROPFIND" || req.URL != "https://sync.example.com:8443/dav/" ||
			req.Headers["Authorization"] != wantAuth || req.AllowInsecureHTTP || !req.NoRedirect {
			t.Error("unexpected connection test settings or credentials")
		}
		return hostReply{OK: true, Status: http.StatusMultiStatus}, []byte(`<multistatus xmlns="DAV:"/>`), nil
	}
	if err := client.Test(); err != nil || !called || client.Name() != "自托管" {
		t.Fatalf("connection test: called=%v err=%v", called, err)
	}
	id := client.TargetID("notes")
	if !strings.HasSuffix(id, "|ArcMD/notes") || strings.Contains(id, "alice") || strings.Contains(id, "p:a ss") {
		t.Error("unexpected root or credentials in target ID")
	}
	e.secrets["selfHostedPassword"] = "changed"
	rotated, err := backendFromConfig(cfg)
	if err != nil || rotated.TargetID("notes") != id {
		t.Fatal("password rotation should preserve sync state")
	}
	cfg["selfHostedUsername"] = "bob"
	other, err := backendFromConfig(cfg)
	if err != nil || other.TargetID("notes") == id {
		t.Fatal("accounts should have separate sync state")
	}
	cfg["provider"] = "webdav"
	cfg["webdavRoot"] = "ArcMD"
	cfg["webdavURL"] = "https://sync.example.com:8443/dav/"
	dav, err := backendFromConfig(cfg)
	if err != nil || dav.TargetID("notes") != "webdav|https://sync.example.com:8443/dav|ArcMD/notes" || dav.TargetID("notes") == id {
		t.Fatal("existing WebDAV target should be unchanged and distinct")
	}
}

func TestSelfHostedRequiresDomainAndCredentials(t *testing.T) {
	for _, domain := range []string{"sync.example.com", "127.0.0.1:443", "[::1]:8443"} {
		if !validSelfHostedDomain(domain) {
			t.Errorf("rejected %q", domain)
		}
	}
	for _, domain := range []string{"", "https://example.com", "example.com/", "host/dav/", "host?", "host#",
		"user@host", "host:0", "host:65536", "host:", "host:abc", "a..b", "-host", "host name", "[host]", "host%25"} {
		if validSelfHostedDomain(domain) {
			t.Errorf("accepted %q", domain)
		}
	}
	e := newMockHostEnv()
	e.attach(t)
	e.secrets["webdavPassword"] = "unrelated"
	cfg := map[string]any{"provider": "selfhosted", "selfHostedDomain": "sync.example.com", "selfHostedUsername": "alice"}
	if _, err := backendFromConfig(cfg); err == nil {
		t.Fatal("must not fall back to a saved WebDAV password")
	}
	e.secrets["selfHostedPassword"] = "secret"
	e.config = map[string]any{"provider": "selfhosted", "selfHostedDomain": "new.example.com", "selfHostedUsername": "alice"}
	if _, err := backendFromConfig(cfg); err == nil {
		t.Fatal("settings changed while reading credentials")
	}
	e.config = cfg
	for _, user := range []string{"", "first last", "name:pass", "x\x00y"} {
		cfg["selfHostedUsername"] = user
		if _, err := backendFromConfig(cfg); err == nil {
			t.Errorf("accepted invalid username %q", user)
		}
	}
}
