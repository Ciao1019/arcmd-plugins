package main

import (
	"errors"
	"net/http"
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
					if req.Method != "PUT" || etag == "" && req.Headers["If-None-Match"] != "*" || etag != "" && req.Headers["If-Match"] != `"abc"` {
						t.Fatalf("missing conditional header for %q: method %s", etag, req.Method)
					}
					return encodeTestFrame(hostReply{OK: true, Status: http.StatusPreconditionFailed}, nil)
				})
				if err := b.PutSpacesIndex([]byte("{}"), etag); !errors.Is(err, errIndexChanged) {
					t.Fatalf("precondition failure = %v", err)
				}
			}
		})
	}
	t.Cleanup(func() { setNativeHostBridge(nil) })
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
