package main

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// The first two devices read the same revision before either may update it.
type concurrentIndexReads struct {
	*memBackend
	reads    atomic.Int32
	bothRead chan struct{}
}

func (b *concurrentIndexReads) Get(prefix, rel string) ([]byte, RemoteObject, error) {
	data, meta, err := b.memBackend.Get(prefix, rel)
	if prefix == "" && rel == remoteSpacesIndexPath {
		switch b.reads.Add(1) {
		case 1:
			<-b.bothRead
		case 2:
			close(b.bothRead)
		}
	}
	return data, meta, err
}

func TestConcurrentRemoteSpaceIndexUpdates(t *testing.T) {
	newMockHostEnv().attach(t)
	for _, initial := range []string{"missing", "existing"} {
		t.Run(initial, func(t *testing.T) {
			b := &concurrentIndexReads{memBackend: newMemBackend("test"), bothRead: make(chan struct{})}
			if initial == "existing" {
				_, err := b.Put("", remoteSpacesIndexPath, []byte(`{"version":1,"spaces":{"Drafts":{"name":"Drafts"}}}`))
				if err != nil {
					t.Fatal(err)
				}
			}
			done := make(chan error, 2)
			for _, name := range []string{"Albums", "Notes"} {
				go func() {
					done <- publishRemoteSpacesIndex(b, []spaceInfo{{ID: name, Name: name}}, map[string]string{name: name}, nil)
				}()
			}
			for range 2 {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			idx, _, err := loadRemoteSpacesIndex(b)
			if err != nil {
				t.Fatal(err)
			}
			if idx.Spaces["Albums"].Name != "Albums" || idx.Spaces["Notes"].Name != "Notes" || initial == "existing" && idx.Spaces["Drafts"].Name != "Drafts" {
				t.Fatalf("lost concurrent metadata: %+v", idx.Spaces)
			}
		})
	}
}

func TestRemoteSpaceIndexRefusesUnreadableMetadata(t *testing.T) {
	newMockHostEnv().attach(t)
	for _, raw := range []string{"invalid", `{"version":2,"spaces":{}}`, `{"version":1}`} {
		b := newMemBackend("test")
		if _, err := b.Put("", remoteSpacesIndexPath, []byte(raw)); err != nil {
			t.Fatal(err)
		}
		if _, err := listRemoteSpaces(b); err == nil {
			t.Fatalf("invalid index shown as empty: %q", raw)
		}
		err := publishRemoteSpacesIndex(b, []spaceInfo{{ID: "a", Name: "A"}}, map[string]string{"a": "A"}, nil)
		if err == nil {
			t.Fatalf("invalid index reset: %q", raw)
		}
		got, _, err := b.Get("", remoteSpacesIndexPath)
		if err != nil || string(got) != raw {
			t.Fatalf("stored index %q, error %v", got, err)
		}
	}
}

func TestRemoteSpaceIndexWritePreconditions(t *testing.T) {
	s3, err := newS3Client("https://s3.example.invalid", "test", "bucket", "user", "key", "ArcMD", true, false)
	if err != nil {
		t.Fatal(err)
	}
	dav, err := newWebDAVClient("https://dav.example.invalid", "user", "key", "ArcMD", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range []RemoteBackend{s3, dav} {
		t.Run(b.Name(), func(t *testing.T) {
			for _, etag := range []string{"", "abc"} {
				setNativeHostBridge(func(frame []byte) ([]byte, error) {
					var req hostRequest
					if _, err := decodeTestFrame(frame, &req); err != nil {
						t.Fatal(err)
					}
					if req.Method == "PROPFIND" {
						return encodeTestFrame(hostReply{OK: true, Status: http.StatusMultiStatus}, nil)
					}
					if req.Method == "GET" {
						return encodeTestFrame(hostReply{OK: true, Status: http.StatusOK, Headers: map[string]string{"ETag": `"other"`}}, []byte(`{"version":1,"spaces":{"Other":{"name":"Other"}}}`))
					}
					if req.Method != "PUT" || etag == "" && req.Headers["If-None-Match"] != "*" || etag != "" && req.Headers["If-Match"] != `"abc"` {
						t.Fatalf("missing conditional header for %q: method %s", etag, req.Method)
					}
					return encodeTestFrame(hostReply{OK: true, Status: http.StatusPreconditionFailed}, nil)
				})
				var previous *indexRevision
				if etag != "" {
					previous = &indexRevision{etag: etag}
				}
				if err := b.PutSpacesIndex([]byte("{}"), previous); !errors.Is(err, errIndexChanged) {
					t.Fatalf("precondition failure = %v", err)
				}
			}
		})
	}
	t.Cleanup(func() { setNativeHostBridge(nil) })
}

func TestBackblazeConditionalIndexFallback(t *testing.T) {
	const b2 = "s3.us-west-004.backblazeb2.com"
	previous := &indexRevision{etag: "abc", contentHash: sha256HexBytes([]byte("old"))}
	for _, tc := range []struct {
		name, host             string
		rev                    *indexRevision
		putStatus, readStatus  int
		current                string
		wantWrite, wantChanged bool
	}{
		{"create", b2, nil, 501, 404, "", true, false},
		{"update", b2, previous, 501, 200, "old", true, false},
		{"concurrent creation", b2, nil, 501, 200, "other", false, true},
		{"concurrent deletion", b2, previous, 501, 404, "", false, true},
		{"concurrent update", b2, previous, 501, 200, "other", false, true},
		{"missing hash", b2, &indexRevision{etag: "abc"}, 501, 200, "old", false, true},
		{"unreadable index", b2, previous, 501, 403, "", false, false},
		{"precondition failed", b2, previous, 412, 0, "", false, true},
		{"access denied", b2, previous, 403, 0, "", false, false},
		{"other S3 gateway", "notbackblazeb2.com", nil, 501, 0, "", false, false},
		{"unrelated domain", b2 + ".example", previous, 501, 0, "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := newS3Client("https://"+tc.host, "us-west-004", "bucket", "user", "key", "ArcMD", false, false)
			if err != nil {
				t.Fatal(err)
			}
			env := newMockHostEnv()
			env.attach(t)
			var conditional, read, wrote bool
			env.httpFn = func(req hostRequest, body []byte) (hostReply, []byte, error) {
				switch req.Method {
				case http.MethodPut:
					if string(body) != "new" || req.Headers["Content-Type"] != mimeForPath(remoteSpacesIndexPath) {
						t.Fatal("incorrect index upload")
					}
					match, none := req.Headers["If-Match"], req.Headers["If-None-Match"]
					if !conditional {
						if tc.rev == nil && none != "*" || tc.rev != nil && match != `"abc"` {
							t.Fatalf("missing precondition: match=%q none=%q", match, none)
						}
						conditional = true
						return hostReply{OK: true, Status: tc.putStatus}, nil, nil
					}
					if !read || wrote || !tc.wantWrite || match != "" || none != "" {
						t.Fatal("unexpected index overwrite")
					}
					wrote = true
					return hostReply{OK: true, Status: http.StatusOK}, nil, nil
				case http.MethodGet:
					if !conditional || read || tc.readStatus == 0 {
						t.Fatal("unexpected recheck")
					}
					read = true
					return hostReply{OK: true, Status: tc.readStatus}, []byte(tc.current), nil
				default:
					t.Fatalf("unexpected request %s", req.Method)
					return hostReply{}, nil, nil
				}
			}
			err = c.PutSpacesIndex([]byte("new"), tc.rev)
			if !conditional || read != (tc.readStatus != 0) || wrote != tc.wantWrite || (err == nil) != tc.wantWrite || errors.Is(err, errIndexChanged) != tc.wantChanged {
				t.Fatalf("conditional=%v read=%v wrote=%v err=%v", conditional, read, wrote, err)
			}
		})
	}
}

func TestBackblazeIndexFallbackAfterHead(t *testing.T) {
	c, err := newS3Client("https://s3.us-west-004.backblazeb2.com", "us-west-004", "bucket", "user", "key", "ArcMD", false, false)
	if err != nil {
		t.Fatal(err)
	}
	env := newMockHostEnv()
	env.attach(t)
	steps := []struct {
		method, match string
		status        int
	}{
		{"HEAD", "", 200},
		{"GET", `"strong"`, 200},
		{"PUT", `"strong"`, 501},
		{"GET", "", 200},
		{"PUT", "", 200},
	}
	env.httpFn = func(req hostRequest, _ []byte) (hostReply, []byte, error) {
		if len(steps) == 0 || req.Method != steps[0].method || req.Headers["If-Match"] != steps[0].match {
			t.Fatalf("unexpected %s If-Match=%q", req.Method, req.Headers["If-Match"])
		}
		status := steps[0].status
		steps = steps[1:]
		return hostReply{OK: true, Status: status, Headers: map[string]string{"ETag": `"strong"`}}, []byte("old"), nil
	}
	rev := &indexRevision{etag: `W/"weak"`, contentHash: sha256HexBytes([]byte("old"))}
	if err := c.PutSpacesIndex([]byte("new"), rev); err != nil || len(steps) != 0 {
		t.Fatalf("remaining steps=%v, err=%v", steps, err)
	}
}

func TestBoundDeviceOnlyPublishesLocalMetadataEdits(t *testing.T) {
	newMockHostEnv().attach(t)
	backend := newMemBackend("test")
	first := spaceInfo{ID: "original", Name: "Work", Icon: "A"}
	second := spaceInfo{ID: "copy", Name: "My local alias", Icon: "A"}
	publish := func(sp spaceInfo) {
		t.Helper()
		if err := publishRemoteSpacesIndex(backend, []spaceInfo{sp}, map[string]string{sp.ID: "Work"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	publish(first)
	publish(second)
	first.Icon = "B"
	publish(first)
	publish(second)
	check := func(name, icon string) {
		t.Helper()
		idx, _, err := loadRemoteSpacesIndex(backend)
		got := idx.Spaces["Work"]
		if err != nil || got.Name != name || got.Icon != icon || got.RemoteID != "original" {
			t.Fatalf("metadata=%+v, err=%v", got, err)
		}
	}
	check("Work", "B")
	second.Name = "Edited locally"
	publish(second)
	check("Edited locally", "B")
}

func TestRemoteSpaceIndexRetriesFailedPublish(t *testing.T) {
	newMockHostEnv().attach(t)
	backend := newMemBackend("test")
	device := spaceInfo{ID: "device", Name: "Work", Icon: "before"}
	publish := func() error {
		return publishRemoteSpacesIndex(backend, []spaceInfo{device}, map[string]string{"device": "Work"}, nil)
	}
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	device.Icon = "after"
	denied := errors.New("index write denied")
	backend.failPutRel, backend.failPutErr = remoteSpacesIndexPath, denied
	if err := publish(); !errors.Is(err, denied) {
		t.Fatalf("expected write failure, got %v", err)
	}
	backend.failPutErr = nil
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	idx, _, err := loadRemoteSpacesIndex(backend)
	if err != nil || idx.Spaces["Work"].Icon != "after" {
		t.Fatalf("failed write lost local metadata update: %+v, %v", idx, err)
	}
}

func TestDAVWeakIndexValidatorPreservesConcurrentUpdates(t *testing.T) {
	const original = `{"version":1,"spaces":{}}`
	const changed = `{"version":1,"spaces":{"Other":{"name":"Other"}}}`
	for _, tc := range []struct {
		name                  string
		property              string
		conditionalReadStatus int
		conditionalReadBody   string
		putStatus             int
		underLock             string
		lockStatus            int
		wantPut               bool
		wantChanged           bool
	}{
		{"strong DAV property", `"stored"`, 200, original, 204, "", 0, true, false},
		{"concurrent writer on strong DAV property", `"stored"`, 200, changed, 0, "", 0, false, true},
		{"concurrent writer before PUT on strong DAV property", `"stored"`, 200, original, 412, "", 0, false, true},
		{"weak GET refuses DAV validator", `"stored"`, 412, original, 204, original, 200, true, false},
		{"only weak validator", `W/"stored"`, 0, "", 204, original, 200, true, false},
		{"concurrent writer before lock", `W/"stored"`, 0, "", 0, changed, 200, false, true},
		{"locking unavailable", `W/"stored"`, 0, "", 0, "", 405, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testDAV(t, "https://dav.example", "")
			c.knownDirs[".arcmd-sync"] = true
			env := newMockHostEnv()
			env.attach(t)
			locked, unlocked, put := false, false, false
			env.httpFn = func(req hostRequest, body []byte) (hostReply, []byte, error) {
				if !req.NoRedirect {
					t.Fatalf("redirects enabled for %s", req.Method)
				}
				switch req.Method {
				case "GET":
					if req.Headers["Accept-Encoding"] != "identity" {
						t.Fatal("compressed index representation requested")
					}
					if tag := req.Headers["If-Match"]; tag != "" {
						if tag != `"stored"` || tc.conditionalReadStatus == 0 {
							t.Fatalf("unexpected conditional read %q", tag)
						}
						return hostReply{OK: true, Status: tc.conditionalReadStatus}, []byte(tc.conditionalReadBody), nil
					}
					data := original
					if locked {
						data = tc.underLock
					}
					return hostReply{OK: true, Status: 200, Headers: map[string]string{"ETag": `W/"wire"`}}, []byte(data), nil
				case "PROPFIND":
					xml := davOpen + davEntry("/.arcmd-sync/spaces.json", "<D:getetag>"+tc.property+"</D:getetag>") + davClose
					return hostReply{OK: true, Status: 207}, []byte(xml), nil
				case "LOCK":
					if tc.lockStatus == 0 || req.Headers["If-Match"] != "*" {
						t.Fatal("unexpected lock request")
					}
					locked = tc.lockStatus == 200
					return hostReply{OK: true, Status: tc.lockStatus, Headers: map[string]string{"Lock-Token": "<urn:uuid:test>"}}, nil, nil
				case "UNLOCK":
					if !locked || req.Headers["Lock-Token"] != "<urn:uuid:test>" {
						t.Fatal("wrong unlock token")
					}
					locked, unlocked = false, true
					return hostReply{OK: true, Status: 204}, nil, nil
				case "PUT":
					if tc.putStatus == 0 || string(body) != "new" {
						t.Fatal("unexpected index overwrite")
					}
					if locked {
						if req.Headers["If"] != "(<urn:uuid:test>)" || req.Headers["If-Match"] != "" {
							t.Fatal("missing DAV lock precondition")
						}
					} else if req.Headers["If-Match"] != `"stored"` {
						t.Fatal("missing strong If-Match")
					}
					put = tc.putStatus >= 200 && tc.putStatus < 300
					return hostReply{OK: true, Status: tc.putStatus}, nil, nil
				default:
					t.Fatalf("unexpected %s", req.Method)
					return hostReply{}, nil, nil
				}
			}
			_, rev, err := loadRemoteSpacesIndex(c)
			if err != nil {
				t.Fatal(err)
			}
			err = c.PutSpacesIndex([]byte("new"), rev)
			if tc.wantPut != (err == nil) || tc.wantChanged != errors.Is(err, errIndexChanged) || put != tc.wantPut || locked || unlocked != (tc.lockStatus == 200) {
				t.Fatalf("put=%v locked=%v unlocked=%v err=%v", put, locked, unlocked, err)
			}
		})
	}
}

func TestS3WeakIndexValidatorAndHeadFallback(t *testing.T) {
	const original = `{"version":1,"spaces":{}}`
	const changed = `{"version":1,"spaces":{"Other":{"name":"Other"}}}`
	for _, tc := range []struct {
		name                  string
		getETag               string
		headStatus            int
		headETag              string
		conditionalReadStatus int
		conditionalReadBody   string
		putStatus             int
		wantPut               bool
		wantChanged           bool
	}{
		{"weak GET falls back to strong HEAD", `W/"wire"`, 200, `"stored"`, 200, original, 200, true, false},
		{"missing GET ETag falls back to strong HEAD", "", 200, `"stored"`, 200, original, 200, true, false},
		{"concurrent writer detected on conditional read", `W/"wire"`, 200, `"stored"`, 200, changed, 0, false, true},
		{"concurrent writer before conditional read", `W/"wire"`, 200, `"stored"`, 412, "", 0, false, true},
		{"deleted before HEAD fallback", `W/"wire"`, 404, "", 0, "", 0, false, true},
		{"concurrent writer before PUT", `W/"wire"`, 200, `"stored"`, 200, original, 412, false, true},
		{"weak HEAD cannot satisfy If-Match", `W/"wire"`, 200, `W/"still-weak"`, 0, "", 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testS3(t)
			env := newMockHostEnv()
			env.attach(t)
			put := false
			env.httpFn = func(req hostRequest, body []byte) (hostReply, []byte, error) {
				if !req.NoRedirect {
					return hostReply{}, nil, fmt.Errorf("redirects enabled for %s", req.Method)
				}
				switch req.Method {
				case "GET":
					if req.Headers["Accept-Encoding"] != "identity" {
						return hostReply{}, nil, errors.New("compressed S3 index representation requested")
					}
					if !strings.Contains(req.Headers["Authorization"], "accept-encoding") {
						return hostReply{}, nil, fmt.Errorf("Accept-Encoding not signed in SigV4: %q", req.Headers["Authorization"])
					}
					if tag := req.Headers["If-Match"]; tag != "" {
						if tag != `"stored"` || tc.conditionalReadStatus == 0 {
							return hostReply{}, nil, fmt.Errorf("unexpected conditional read %q", tag)
						}
						return hostReply{OK: true, Status: tc.conditionalReadStatus}, []byte(tc.conditionalReadBody), nil
					}
					headers := map[string]string{}
					if tc.getETag != "" {
						headers["ETag"] = tc.getETag
					}
					return hostReply{OK: true, Status: 200, Headers: headers}, []byte(original), nil
				case "HEAD":
					if tc.headStatus == 0 {
						return hostReply{}, nil, errors.New("unexpected HEAD request")
					}
					headers := map[string]string{}
					if tc.headETag != "" {
						headers["ETag"] = tc.headETag
					}
					return hostReply{OK: true, Status: tc.headStatus, Headers: headers}, nil, nil
				case "PUT":
					if tc.putStatus == 0 || string(body) != "new" {
						return hostReply{}, nil, errors.New("unexpected index overwrite")
					}
					if req.Headers["If-Match"] != `"stored"` {
						return hostReply{}, nil, fmt.Errorf("missing strong If-Match: %q", req.Headers["If-Match"])
					}
					put = tc.putStatus >= 200 && tc.putStatus < 300
					return hostReply{OK: true, Status: tc.putStatus}, nil, nil
				default:
					return hostReply{}, nil, fmt.Errorf("unexpected %s", req.Method)
				}
			}
			_, rev, err := loadRemoteSpacesIndex(c)
			if err != nil {
				t.Fatal(err)
			}
			err = c.PutSpacesIndex([]byte("new"), rev)
			if tc.wantPut != (err == nil) || tc.wantChanged != errors.Is(err, errIndexChanged) || put != tc.wantPut {
				t.Fatalf("put=%v wantPut=%v wantChanged=%v err=%v", put, tc.wantPut, tc.wantChanged, err)
			}
		})
	}
}

func TestS3PutSpacesIndexNotImplementedFallback(t *testing.T) {
	const original = `{"version":1,"spaces":{"A":{"name":"A"}}}`
	const updated = `{"version":1,"spaces":{"A":{"name":"A"},"B":{"name":"B"}}}`
	const concurrent = `{"version":1,"spaces":{"A":{"name":"A"},"C":{"name":"C"}}}`
	const notImplXML = `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NotImplemented</Code><Message>A header you provided implies functionality that is not implemented</Message></Error>`

	t.Run("create fallback on HTTP 400 NotImplemented when index still absent", func(t *testing.T) {
		c := testS3(t)
		env := newMockHostEnv()
		env.attach(t)
		unconditional := false
		env.httpFn = func(req hostRequest, body []byte) (hostReply, []byte, error) {
			switch req.Method {
			case http.MethodPut:
				if req.Headers["If-None-Match"] == "*" {
					return hostReply{OK: true, Status: http.StatusBadRequest}, []byte(notImplXML), nil
				}
				unconditional = true
				return hostReply{OK: true, Status: http.StatusOK}, nil, nil
			case http.MethodGet:
				return hostReply{OK: true, Status: http.StatusNotFound}, nil, nil
			default:
				return hostReply{}, nil, fmt.Errorf("unexpected %s", req.Method)
			}
		}
		if err := c.PutSpacesIndex([]byte(updated), nil); err != nil {
			t.Fatalf("PutSpacesIndex failed: %v", err)
		}
		if !unconditional {
			t.Fatal("expected fallback unconditional PUT")
		}
	})

	t.Run("create fallback detects concurrent creation via GET", func(t *testing.T) {
		c := testS3(t)
		env := newMockHostEnv()
		env.attach(t)
		env.httpFn = func(req hostRequest, body []byte) (hostReply, []byte, error) {
			switch req.Method {
			case http.MethodPut:
				if req.Headers["If-None-Match"] == "*" {
					return hostReply{OK: true, Status: http.StatusBadRequest}, []byte(notImplXML), nil
				}
				return hostReply{}, nil, errors.New("unexpected unconditional overwrite")
			case http.MethodGet:
				return hostReply{OK: true, Status: http.StatusOK, Headers: map[string]string{"ETag": `"created"`}}, []byte(concurrent), nil
			default:
				return hostReply{}, nil, fmt.Errorf("unexpected %s", req.Method)
			}
		}
		if err := c.PutSpacesIndex([]byte(updated), nil); !errors.Is(err, errIndexChanged) {
			t.Fatalf("err = %v, want errIndexChanged", err)
		}
	})

	t.Run("update fallback on HTTP 400 and 501 NotImplemented when unchanged", func(t *testing.T) {
		for _, status := range []int{http.StatusBadRequest, http.StatusNotImplemented} {
			c := testS3(t)
			env := newMockHostEnv()
			env.attach(t)
			unconditional := false
			env.httpFn = func(req hostRequest, body []byte) (hostReply, []byte, error) {
				switch req.Method {
				case http.MethodGet:
					return hostReply{OK: true, Status: http.StatusOK, Headers: map[string]string{"ETag": `"v1"`}}, []byte(original), nil
				case http.MethodPut:
					if req.Headers["If-Match"] != "" {
						return hostReply{OK: true, Status: status}, []byte(notImplXML), nil
					}
					unconditional = true
					return hostReply{OK: true, Status: http.StatusOK}, nil, nil
				default:
					return hostReply{}, nil, fmt.Errorf("unexpected %s", req.Method)
				}
			}
			_, rev, err := loadRemoteSpacesIndex(c)
			if err != nil {
				t.Fatal(err)
			}
			if err := c.PutSpacesIndex([]byte(updated), rev); err != nil {
				t.Fatalf("status %d: PutSpacesIndex failed: %v", status, err)
			}
			if !unconditional {
				t.Fatalf("status %d: expected fallback unconditional PUT", status)
			}
		}
	})

	t.Run("update fallback aborts if remote changed concurrently", func(t *testing.T) {
		c := testS3(t)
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
				if req.Headers["If-Match"] != "" {
					return hostReply{OK: true, Status: http.StatusBadRequest}, []byte(notImplXML), nil
				}
				return hostReply{}, nil, errors.New("unexpected unconditional overwrite")
			default:
				return hostReply{}, nil, fmt.Errorf("unexpected %s", req.Method)
			}
		}
		_, rev, err := loadRemoteSpacesIndex(c)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.PutSpacesIndex([]byte(updated), rev); !errors.Is(err, errIndexChanged) {
			t.Fatalf("err = %v, want errIndexChanged", err)
		}
	})
}
