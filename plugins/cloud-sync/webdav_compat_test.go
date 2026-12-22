package main

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestDAVPutSpacesIndexJianguoyunCompatibility(t *testing.T) {
	const original = `{"version":1,"spaces":{"Android":{"name":"Android"}}}`
	const updated = `{"version":1,"spaces":{"Android":{"name":"Android"},"Desktop":{"name":"Desktop"}}}`
	const concurrent = `{"version":1,"spaces":{"Android":{"name":"Android"},"Other":{"name":"Other"}}}`

	t.Run("unquoted ETag sent verbatim in If-Match", func(t *testing.T) {
		c := testDAV(t, "https://dav.jianguoyun.com/dav", "ArcMD")
		c.sleep = func(time.Duration) {}
		c.knownDirs["ArcMD"] = true
		c.knownDirs["ArcMD/.arcmd-sync"] = true
		env := newMockHostEnv()
		env.attach(t)
		var gotIfMatch string
		env.httpFn = func(req hostRequest, body []byte) (hostReply, []byte, error) {
			switch req.Method {
			case http.MethodGet:
				return hostReply{OK: true, Status: http.StatusOK, Headers: map[string]string{"ETag": "1a2b3c4d"}}, []byte(original), nil
			case http.MethodPut:
				gotIfMatch = req.Headers["If-Match"]
				if gotIfMatch != "1a2b3c4d" {
					return hostReply{OK: true, Status: http.StatusPreconditionFailed}, []byte("etag mismatch"), nil
				}
				return hostReply{OK: true, Status: http.StatusNoContent}, nil, nil
			default:
				t.Fatalf("unexpected %s", req.Method)
				return hostReply{}, nil, nil
			}
		}
		_, rev, err := loadRemoteSpacesIndex(c)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.PutSpacesIndex([]byte(updated), rev); err != nil {
			t.Fatalf("PutSpacesIndex failed: %v", err)
		}
		if gotIfMatch != "1a2b3c4d" {
			t.Fatalf("If-Match = %q, want unquoted 1a2b3c4d", gotIfMatch)
		}
	})

	t.Run("server rejects If-Match and LOCK while index unchanged falls back to verified PUT", func(t *testing.T) {
		for _, rejectStatus := range []int{http.StatusPreconditionFailed, http.StatusConflict} {
			c := testDAV(t, "https://dav.jianguoyun.com/dav", "ArcMD")
			c.sleep = func(time.Duration) {}
			c.knownDirs["ArcMD"] = true
			c.knownDirs["ArcMD/.arcmd-sync"] = true
			env := newMockHostEnv()
			env.attach(t)
			putCount := 0
			unconditionalPut := false
			env.httpFn = func(req hostRequest, body []byte) (hostReply, []byte, error) {
				switch req.Method {
				case http.MethodGet:
					return hostReply{OK: true, Status: http.StatusOK, Headers: map[string]string{"ETag": `"v1"`}}, []byte(original), nil
				case "LOCK":
					return hostReply{OK: true, Status: http.StatusMethodNotAllowed}, []byte("LOCK not supported"), nil
				case http.MethodPut:
					putCount++
					if req.Headers["If-Match"] != "" {
						return hostReply{OK: true, Status: rejectStatus}, []byte("conditional put unsupported"), nil
					}
					unconditionalPut = true
					if string(body) != updated {
						t.Fatalf("unexpected body %q", string(body))
					}
					return hostReply{OK: true, Status: http.StatusNoContent}, nil, nil
				default:
					t.Fatalf("unexpected %s", req.Method)
					return hostReply{}, nil, nil
				}
			}
			_, rev, err := loadRemoteSpacesIndex(c)
			if err != nil {
				t.Fatal(err)
			}
			if err := c.PutSpacesIndex([]byte(updated), rev); err != nil {
				t.Fatalf("status %d: PutSpacesIndex failed: %v", rejectStatus, err)
			}
			if !unconditionalPut || putCount < 2 {
				t.Fatalf("status %d: unconditionalPut=%v putCount=%d", rejectStatus, unconditionalPut, putCount)
			}
		}
	})

	t.Run("concurrent modification still returns errIndexChanged with HTTP details", func(t *testing.T) {
		c := testDAV(t, "https://dav.jianguoyun.com/dav", "ArcMD")
		c.sleep = func(time.Duration) {}
		c.knownDirs["ArcMD"] = true
		c.knownDirs["ArcMD/.arcmd-sync"] = true
		env := newMockHostEnv()
		env.attach(t)
		gets := 0
		env.httpFn = func(req hostRequest, body []byte) (hostReply, []byte, error) {
			switch req.Method {
			case http.MethodGet:
				gets++
				if gets == 1 {
					return hostReply{OK: true, Status: http.StatusOK, Headers: map[string]string{"ETag": `"v1"`}}, []byte(original), nil
				}
				return hostReply{OK: true, Status: http.StatusOK, Headers: map[string]string{"ETag": `"v2"`}}, []byte(concurrent), nil
			case http.MethodPut:
				if req.Headers["If-Match"] == "" {
					t.Fatal("overwrote concurrently changed index unconditionally")
				}
				return hostReply{OK: true, Status: http.StatusPreconditionFailed}, []byte("etag changed on server"), nil
			default:
				t.Fatalf("unexpected %s", req.Method)
				return hostReply{}, nil, nil
			}
		}
		_, rev, err := loadRemoteSpacesIndex(c)
		if err != nil {
			t.Fatal(err)
		}
		err = c.PutSpacesIndex([]byte(updated), rev)
		if !errors.Is(err, errIndexChanged) {
			t.Fatalf("err = %v, want errIndexChanged", err)
		}
		if !strings.Contains(err.Error(), "HTTP 412") || !strings.Contains(err.Error(), "etag changed on server") {
			t.Fatalf("expected HTTP status and summary in error, got %q", err.Error())
		}
	})

	t.Run("server rejects If-None-Match on first creation while index is still absent", func(t *testing.T) {
		c := testDAV(t, "https://dav.jianguoyun.com/dav", "ArcMD")
		c.sleep = func(time.Duration) {}
		c.knownDirs["ArcMD"] = true
		c.knownDirs["ArcMD/.arcmd-sync"] = true
		env := newMockHostEnv()
		env.attach(t)
		unconditionalPut := false
		env.httpFn = func(req hostRequest, body []byte) (hostReply, []byte, error) {
			switch req.Method {
			case http.MethodGet:
				return hostReply{OK: true, Status: http.StatusConflict}, []byte("parent missing"), nil
			case http.MethodPut:
				if req.Headers["If-None-Match"] == "*" {
					return hostReply{OK: true, Status: http.StatusPreconditionFailed}, []byte("If-None-Match unsupported"), nil
				}
				unconditionalPut = true
				return hostReply{OK: true, Status: http.StatusCreated}, nil, nil
			default:
				t.Fatalf("unexpected %s", req.Method)
				return hostReply{}, nil, nil
			}
		}
		if err := c.PutSpacesIndex([]byte(updated), nil); err != nil {
			t.Fatalf("PutSpacesIndex failed: %v", err)
		}
		if !unconditionalPut {
			t.Fatal("expected fallback unconditional PUT when index was still absent")
		}
	})
}

func TestDAVRateLimitRetryAndBatchChunking(t *testing.T) {
	c := testDAV(t, "https://dav.jianguoyun.com/dav", "ArcMD")
	var slept []time.Duration
	c.sleep = func(d time.Duration) { slept = append(slept, d) }
	env := newMockHostEnv()
	env.attach(t)

	attempts := 0
	env.httpFn = func(req hostRequest, body []byte) (hostReply, []byte, error) {
		attempts++
		if attempts == 1 {
			return hostReply{OK: true, Status: http.StatusTooManyRequests, Headers: map[string]string{"Retry-After": "2"}}, []byte("rate limited"), nil
		}
		if attempts == 2 {
			return hostReply{OK: true, Status: http.StatusServiceUnavailable}, []byte("busy"), nil
		}
		return hostReply{OK: true, Status: http.StatusOK, Headers: map[string]string{"ETag": `"ok"`}}, []byte("hello"), nil
	}
	data, meta, err := c.Get("Work", "note.md")
	if err != nil || string(data) != "hello" || meta.ETag != "ok" {
		t.Fatalf("Get after retry: data=%q meta=%+v err=%v", data, meta, err)
	}
	if len(slept) != 2 || slept[0] != 2*time.Second || slept[1] != davRetryBackoffs[1] {
		t.Fatalf("unexpected retry sleeps: %v", slept)
	}

	// Verify GetBatch retries individual 503 responses and returns all items.
	slept = nil
	seen := map[string]int{}
	env.httpFn = func(req hostRequest, body []byte) (hostReply, []byte, error) {
		seen[req.URL]++
		if strings.HasSuffix(req.URL, "/b.md") && seen[req.URL] == 1 {
			return hostReply{OK: true, Status: http.StatusServiceUnavailable}, []byte("rate limit"), nil
		}
		return hostReply{OK: true, Status: http.StatusOK}, []byte("ok:" + req.URL[strings.LastIndex(req.URL, "/")+1:]), nil
	}
	res, err := c.GetBatch("Work", []string{"a.md", "b.md", "c.md", "d.md"})
	if err != nil || len(res) != 4 {
		t.Fatalf("GetBatch: len=%d err=%v", len(res), err)
	}
	for i, name := range []string{"a.md", "b.md", "c.md", "d.md"} {
		if res[i].Err != nil || string(res[i].Data) != "ok:"+name {
			t.Fatalf("GetBatch[%d]: data=%q err=%v", i, res[i].Data, res[i].Err)
		}
	}
	if len(slept) == 0 {
		t.Fatal("expected backoff sleep on batch 503 retry")
	}
}

func TestDAVGetFollows302RedirectToSignedCDN(t *testing.T) {
	c := testDAV(t, "https://dav.jianguoyun.com/dav", "ArcMD")
	c.sleep = func(time.Duration) {}
	env := newMockHostEnv()
	env.attach(t)

	const indexURL = "https://dav.jianguoyun.com/dav/ArcMD/.arcmd-sync/spaces.json"
	const cdnURL = "https://cdn.jianguoyun.com/signed/spaces.json?e=1&sig=abc"
	var davAuth, cdnAuth string
	env.httpFn = func(req hostRequest, body []byte) (hostReply, []byte, error) {
		switch req.URL {
		case indexURL:
			davAuth = req.Headers["Authorization"]
			if !req.NoRedirect {
				t.Fatal("WebDAV GET must keep NoRedirect so the host cannot replay auth to the CDN")
			}
			return hostReply{OK: true, Status: http.StatusFound, Headers: map[string]string{"Location": cdnURL}}, nil, nil
		case cdnURL:
			cdnAuth = req.Headers["Authorization"]
			if got := req.Headers["Accept-Encoding"]; got != "identity" {
				t.Fatalf("redirected GET Accept-Encoding = %q, want identity", got)
			}
			return hostReply{OK: true, Status: http.StatusOK, Headers: map[string]string{"ETag": `"cdn-etag"`}}, []byte(`{"version":1}`), nil
		default:
			t.Fatalf("unexpected URL %s", req.URL)
			return hostReply{}, nil, nil
		}
	}

	data, meta, err := c.Get("", remoteSpacesIndexPath)
	if err != nil || string(data) != `{"version":1}` || meta.ETag != "" || meta.RawETag != "" {
		t.Fatalf("Get through 302: data=%q meta=%+v err=%v", data, meta, err)
	}
	if davAuth == "" {
		t.Fatal("original WebDAV GET lost the Authorization header")
	}
	if cdnAuth != "" {
		t.Fatalf("Authorization leaked to the CDN host: %q", cdnAuth)
	}
}

func TestDAVGetFollowsRelativeRedirectOnSameOrigin(t *testing.T) {
	c := testDAV(t, "https://dav.jianguoyun.com/dav", "ArcMD")
	c.sleep = func(time.Duration) {}
	env := newMockHostEnv()
	env.attach(t)

	const noteURL = "https://dav.jianguoyun.com/dav/ArcMD/Work/note.md"
	const signedURL = "https://dav.jianguoyun.com/dav/signed/note.md?sig=1"
	var signedAuth string
	env.httpFn = func(req hostRequest, body []byte) (hostReply, []byte, error) {
		switch req.URL {
		case noteURL:
			return hostReply{OK: true, Status: http.StatusTemporaryRedirect, Headers: map[string]string{"Location": "/dav/signed/note.md?sig=1"}}, nil, nil
		case signedURL:
			signedAuth = req.Headers["Authorization"]
			return hostReply{OK: true, Status: http.StatusOK}, []byte("# note"), nil
		default:
			t.Fatalf("unexpected URL %s", req.URL)
			return hostReply{}, nil, nil
		}
	}

	data, _, err := c.Get("Work", "note.md")
	if err != nil || string(data) != "# note" {
		t.Fatalf("Get through relative redirect: data=%q err=%v", data, err)
	}
	if signedAuth == "" {
		t.Fatal("same-origin redirect should keep the Authorization header")
	}
}

func TestDAVGetBatchFollowsRedirect(t *testing.T) {
	c := testDAV(t, "https://dav.jianguoyun.com/dav", "ArcMD")
	c.sleep = func(time.Duration) {}
	env := newMockHostEnv()
	env.attach(t)

	var redirects int
	env.httpFn = func(req hostRequest, body []byte) (hostReply, []byte, error) {
		switch {
		case strings.HasPrefix(req.URL, "https://cdn.jianguoyun.com/"):
			if req.Headers["Authorization"] != "" || !req.NoRedirect {
				t.Error("unsafe batch redirect")
			}
			return hostReply{OK: true, Status: http.StatusOK}, []byte("cdn-body"), nil
		case strings.HasSuffix(req.URL, "/b.md"):
			redirects++
			return hostReply{OK: true, Status: http.StatusFound, Headers: map[string]string{"Location": "https://cdn.jianguoyun.com/b.md?sig=1"}}, nil, nil
		default:
			return hostReply{OK: true, Status: http.StatusOK}, []byte("plain-body"), nil
		}
	}

	res, err := c.GetBatch("Work", []string{"a.md", "b.md"})
	if err != nil || len(res) != 2 {
		t.Fatalf("GetBatch: len=%d err=%v", len(res), err)
	}
	if res[0].Err != nil || string(res[0].Data) != "plain-body" {
		t.Fatalf("GetBatch[0]: data=%q err=%v", res[0].Data, res[0].Err)
	}
	if res[1].Err != nil || string(res[1].Data) != "cdn-body" {
		t.Fatalf("GetBatch[1] through redirect: data=%q err=%v", res[1].Data, res[1].Err)
	}
	if redirects != 1 {
		t.Fatalf("original batch GET issued %d times, want 1", redirects)
	}
}

func TestDAVGetRejectsUnsafeRedirects(t *testing.T) {
	const origin = "https://dav.example"
	for _, location := range []string{"http://dav.example/x", "http://other.example/x", "https://user:pass@dav.example/x", "file:///x", "https://:443/x", "://", ""} {
		t.Run(location, func(t *testing.T) {
			c := testDAV(t, origin, "")
			c.allowInsecure = true
			env := newMockHostEnv()
			env.attach(t)
			calls := 0
			env.httpFn = func(req hostRequest, _ []byte) (hostReply, []byte, error) {
				calls++
				return hostReply{OK: true, Status: 302, Headers: map[string]string{"Location": location}}, nil, nil
			}
			if _, _, err := c.Get("", "note.md"); err == nil || calls != 1 {
				t.Fatalf("unexpected redirect: calls=%d err=%v", calls, err)
			}
		})
	}
}

func TestDAVRedirectLoopAndCredentialScope(t *testing.T) {
	c := testDAV(t, "https://dav.example", "")
	env := newMockHostEnv()
	env.attach(t)
	calls := 0
	env.httpFn = func(req hostRequest, _ []byte) (hostReply, []byte, error) {
		calls++
		first := calls == 1
		if !req.NoRedirect || (req.Headers["Authorization"] != "") != first || (req.Headers["If-Match"] != "") != first {
			t.Errorf("wrong request policy at hop %d", calls)
		}
		location := "https://dav.example/note.md"
		if calls%2 == 1 {
			location = "//dav.example:8443/other"
		}
		return hostReply{OK: true, Status: 308, Headers: map[string]string{"Location": location}}, nil, nil
	}
	_, err := c.doGet(c.urlFor("note.md"), map[string]string{"If-Match": `"abc"`})
	if err == nil || calls != davMaxRedirects+1 {
		t.Fatalf("loop: calls=%d err=%v", calls, err)
	}
}

func TestDAVSignedURLFailureDoesNotResetIndex(t *testing.T) {
	c := testDAV(t, "https://dav.example", "")
	env := newMockHostEnv()
	env.attach(t)
	const signed = "https://cdn.example/download?sig=private"
	for _, status := range []int{0, 403, 404, 409} {
		env.httpFn = func(req hostRequest, _ []byte) (hostReply, []byte, error) {
			if req.URL != signed {
				return hostReply{OK: true, Status: 303, Headers: map[string]string{"Location": signed}}, nil, nil
			}
			if status == 0 {
				return hostReply{}, nil, errors.New("GET " + signed + " failed")
			}
			return hostReply{OK: true, Status: status}, []byte("expired " + signed), nil
		}
		_, _, err := loadRemoteSpacesIndex(c)
		if err == nil || errors.Is(err, errRemoteNotFound) || strings.Contains(err.Error(), "private") {
			t.Fatalf("status=%d, want a download error without the signed link, got %v", status, err)
		}
	}
}

func TestDAVRedirectedIndexUsesDAVValidator(t *testing.T) {
	const original = `{"version":1,"spaces":{}}`
	const cdn = "https://cdn.example/index"
	for _, changed := range []bool{false, true} {
		c := testDAV(t, "https://dav.example", "")
		c.knownDirs[".arcmd-sync"] = true
		env := newMockHostEnv()
		env.attach(t)
		var recheck, wrote bool
		env.httpFn = func(req hostRequest, _ []byte) (hostReply, []byte, error) {
			if req.URL == cdn {
				if req.Method != "GET" || req.Headers["Authorization"] != "" || req.Headers["If-Match"] != "" {
					t.Error("sent WebDAV credentials, condition or write to CDN")
				}
				body := original
				if recheck && changed {
					body = "changed"
				}
				return hostReply{OK: true, Status: 200, Headers: map[string]string{"ETag": `"cdn"`}}, []byte(body), nil
			}
			switch req.Method {
			case "GET":
				recheck = req.Headers["If-Match"] == `"dav"`
				return hostReply{OK: true, Status: 302, Headers: map[string]string{"Location": cdn}}, nil, nil
			case "PROPFIND":
				xml := davOpen + davEntry("/.arcmd-sync/spaces.json", `<D:getetag>"dav"</D:getetag>`) + davClose
				return hostReply{OK: true, Status: 207}, []byte(xml), nil
			case "PUT":
				if !recheck || req.Headers["If-Match"] != `"dav"` {
					t.Error("missing DAV precondition")
				}
				wrote = true
				return hostReply{OK: true, Status: 204}, nil, nil
			default:
				return hostReply{}, nil, errors.New("unexpected " + req.Method)
			}
		}
		_, rev, err := loadRemoteSpacesIndex(c)
		if err != nil {
			t.Fatal(err)
		}
		err = c.PutSpacesIndex([]byte("new"), rev)
		if !recheck || wrote == changed || (err == nil) == changed || errors.Is(err, errIndexChanged) != changed {
			t.Fatalf("changed=%v recheck=%v wrote=%v err=%v", changed, recheck, wrote, err)
		}
	}
}

func TestDAV409MissingDirectoryCompatibility(t *testing.T) {
	c := testDAV(t, "https://dav.jianguoyun.com/dav", "ArcMD")
	c.sleep = func(time.Duration) {}
	env := newMockHostEnv()
	env.attach(t)

	mkcolCalled := 0
	env.httpFn = func(req hostRequest, body []byte) (hostReply, []byte, error) {
		switch req.Method {
		case "PROPFIND":
			if req.URL == "https://dav.jianguoyun.com/dav/" {
				return hostReply{OK: true, Status: http.StatusMultiStatus}, []byte(davOpen + davClose), nil
			}
			return hostReply{OK: true, Status: http.StatusConflict}, []byte("missing parent"), nil
		case "MKCOL":
			mkcolCalled++
			return hostReply{OK: true, Status: http.StatusCreated}, nil, nil
		default:
			t.Fatalf("unexpected %s %s", req.Method, req.URL)
			return hostReply{}, nil, nil
		}
	}

	if spaces, err := c.ListSpaces(); err != nil || len(spaces) != 0 {
		t.Fatalf("ListSpaces on 409 root: spaces=%v err=%v", spaces, err)
	}
	if objs, err := c.List("Work"); err != nil || len(objs) != 0 {
		t.Fatalf("List on 409 space: objs=%v err=%v", objs, err)
	}
	if err := c.ensureDir("Work", "sub"); err != nil {
		t.Fatalf("ensureDir on 409 parent: %v", err)
	}
	if mkcolCalled != 3 {
		t.Fatalf("mkcolCalled = %d, want 3 (ArcMD, Work, sub)", mkcolCalled)
	}
}
