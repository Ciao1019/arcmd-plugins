package main

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"
	"sync"
	"testing"
	"time"
)

func syncOneSpace(backend RemoteBackend, sp spaceInfo, prefix string) (syncStats, error) {
	return syncSpaceFiles(backend, sp, prefix, true)
}

type mockHostFile struct {
	data    []byte
	modNano int64
	dirty   bool
}

type mockHostEnv struct {
	mu      sync.Mutex
	config  map[string]any
	secrets map[string]string
	state   map[string][]byte
	spaces  []spaceInfo
	files   map[string]map[string]*mockHostFile // spaceID -> rel -> file
	reads   map[string]int
	trashed []string
	folds   bool // the disk takes names that differ only in case for the same file
	httpFn  func(req hostRequest, body []byte) (hostReply, []byte, error)
}

func newMockHostEnv() *mockHostEnv {
	return &mockHostEnv{
		config:  map[string]any{},
		secrets: map[string]string{},
		state:   map[string][]byte{},
		files:   map[string]map[string]*mockHostFile{},
		reads:   map[string]int{},
	}
}

// at is the name that the file rel has in space.
func (e *mockHostEnv) at(space, rel string) string {
	return heldAs(e.folds, e.files[space], rel)
}

func heldAs[T any](folds bool, files map[string]T, rel string) string {
	if _, ok := files[rel]; !ok && folds {
		for held := range files {
			if strings.EqualFold(held, rel) {
				return held
			}
		}
	}
	return rel
}

func (e *mockHostEnv) setFile(spaceID, rel string, data []byte, modNano int64, dirty bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.files[spaceID] == nil {
		e.files[spaceID] = map[string]*mockHostFile{}
	}
	if modNano == 0 {
		modNano = time.Now().UnixNano()
	}
	e.files[spaceID][rel] = &mockHostFile{
		data:    append([]byte(nil), data...),
		modNano: modNano,
		dirty:   dirty,
	}
}

func (e *mockHostEnv) hasFile(spaceID, rel string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.files[spaceID] != nil && e.files[spaceID][rel] != nil
}

func (e *mockHostEnv) getFile(spaceID, rel string) ([]byte, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.files[spaceID] == nil || e.files[spaceID][rel] == nil {
		return nil, false
	}
	return append([]byte(nil), e.files[spaceID][rel].data...), true
}

func (e *mockHostEnv) attach(t *testing.T) {
	t.Helper()
	setNativeHostBridge(e.handleFrame)
	t.Cleanup(func() { setNativeHostBridge(nil) })
}

func (e *mockHostEnv) handleFrame(frame []byte) ([]byte, error) {
	var req hostRequest
	body, err := decodeTestFrame(frame, &req)
	if err != nil {
		return nil, err
	}
	rep, rbody := e.dispatch(req, body)
	return encodeTestFrame(rep, rbody)
}

func (e *mockHostEnv) dispatch(req hostRequest, body []byte) (hostReply, []byte) {
	e.mu.Lock()
	defer e.mu.Unlock()

	switch req.Op {
	case "config.get":
		return hostReply{OK: true, Config: e.config}, nil
	case "secrets.get":
		return hostReply{OK: true, Value: e.secrets[req.Key]}, nil
	case "state.get":
		if b, ok := e.state[req.Key]; ok {
			return hostReply{OK: true}, append([]byte(nil), b...)
		}
		return hostReply{OK: true}, nil
	case "state.set":
		e.state[req.Key] = append([]byte(nil), body...)
		return hostReply{OK: true}, nil
	case "state.set_batch":
		items, err := decodeBatchBytes(body)
		if err != nil {
			return hostReply{OK: false, Code: "invalid_argument", Error: err.Error()}, nil
		}
		for _, item := range items {
			var entry struct {
				Key string `json:"key"`
			}
			val, err := decodeFrameBytes(item, &entry)
			if err != nil {
				return hostReply{OK: false, Code: "invalid_argument", Error: err.Error()}, nil
			}
			e.state[entry.Key] = append([]byte(nil), val...)
		}
		return hostReply{OK: true}, nil
	case "state.delete":
		delete(e.state, req.Key)
		return hostReply{OK: true, Deleted: true}, nil
	case "spaces.list":
		return hostReply{OK: true, Spaces: append([]spaceInfo(nil), e.spaces...)}, nil
	case "space.list_files":
		var out []spaceFileEntry
		for rel, f := range e.files[req.SpaceID] {
			out = append(out, spaceFileEntry{
				Path:            rel,
				Size:            int64(len(f.data)),
				ModTimeUnixNano: f.modNano,
				Dirty:           f.dirty,
			})
		}
		return hostReply{OK: true, Files: out}, nil
	case "space.read_file":
		e.reads[req.SpaceID+":"+req.Path]++
		f := e.files[req.SpaceID][e.at(req.SpaceID, req.Path)]
		if f == nil {
			return hostReply{OK: false, Code: "not_found", Error: "not found"}, nil
		}
		return hostReply{
			OK: true,
			File: &spaceFileMeta{
				Path:            req.Path,
				Size:            int64(len(f.data)),
				ModTimeUnixNano: f.modNano,
				SHA256:          sha256HexBytes(f.data),
				Dirty:           f.dirty,
			},
		}, append([]byte(nil), f.data...)
	case "space.write_file":
		if e.files[req.SpaceID] == nil {
			e.files[req.SpaceID] = map[string]*mockHostFile{}
		}
		cur := e.files[req.SpaceID][e.at(req.SpaceID, req.Path)]
		if cur != nil {
			if cur.dirty {
				return hostReply{OK: false, Code: "dirty", Error: "dirty"}, nil
			}
			if req.ExpectedSHA256 == "" || sha256HexBytes(cur.data) != req.ExpectedSHA256 {
				return hostReply{OK: false, Code: "conflict", Error: "conflict"}, nil
			}
		} else if req.ExpectedSHA256 != "" {
			return hostReply{OK: false, Code: "conflict", Error: "missing"}, nil
		}
		mt := req.ModTimeUnixNano
		if mt == 0 {
			mt = time.Now().UnixNano()
		}
		e.files[req.SpaceID][e.at(req.SpaceID, req.Path)] = &mockHostFile{
			data:    append([]byte(nil), body...),
			modNano: mt,
		}
		return hostReply{
			OK: true,
			File: &spaceFileMeta{
				Path:            req.Path,
				Size:            int64(len(body)),
				ModTimeUnixNano: mt,
				SHA256:          sha256HexBytes(body),
			},
		}, nil
	case "space.write_conflict":
		if e.files[req.SpaceID] == nil {
			e.files[req.SpaceID] = map[string]*mockHostFile{}
		}
		ext := path.Ext(req.Path)
		stem := strings.TrimSuffix(req.Path, ext)
		var cfRel string
		for i := 1; i < 100; i++ {
			cand := fmt.Sprintf("%s (冲突副本 2026-12-04 0900)%s", stem, ext)
			if i > 1 {
				cand = fmt.Sprintf("%s (冲突副本 2026-12-04 0900)-%d%s", stem, i, ext)
			}
			if e.files[req.SpaceID][cand] == nil {
				cfRel = cand
				break
			}
		}
		mt := time.Now().UnixNano()
		e.files[req.SpaceID][cfRel] = &mockHostFile{data: append([]byte(nil), body...), modNano: mt}
		return hostReply{
			OK: true,
			File: &spaceFileMeta{
				Path:            cfRel,
				Size:            int64(len(body)),
				ModTimeUnixNano: mt,
				SHA256:          sha256HexBytes(body),
			},
		}, nil
	case "space.delete_file":
		f := e.files[req.SpaceID][e.at(req.SpaceID, req.Path)]
		if f == nil {
			return hostReply{OK: false, Code: "not_found", Error: "not found"}, nil
		}
		if f.dirty {
			return hostReply{OK: false, Code: "dirty", Error: "dirty"}, nil
		}
		if req.ExpectedSHA256 != "" && sha256HexBytes(f.data) != req.ExpectedSHA256 {
			return hostReply{OK: false, Code: "conflict", Error: "changed"}, nil
		}
		delete(e.files[req.SpaceID], e.at(req.SpaceID, req.Path))
		e.trashed = append(e.trashed, req.SpaceID+":"+req.Path)
		return hostReply{OK: true, Deleted: true}, nil
	case "http.request":
		if e.httpFn != nil {
			e.mu.Unlock()
			rep, rbody, herr := e.httpFn(req, body)
			e.mu.Lock()
			if herr != nil {
				return hostReply{OK: false, Code: "network_error", Error: herr.Error()}, nil
			}
			return rep, rbody
		}
		return hostReply{OK: false, Code: "internal", Error: "no httpFn"}, nil
	case "http.batch":
		if e.httpFn == nil {
			return hostReply{OK: false, Code: "internal", Error: "no httpFn"}, nil
		}
		items, err := decodeBatchBytes(body)
		if err != nil {
			return hostReply{OK: false, Code: "invalid_argument", Error: err.Error()}, nil
		}
		results := make([][]byte, len(items))
		httpFn := e.httpFn
		e.mu.Unlock()
		for i, raw := range items {
			var sub hostRequest
			sbody, derr := decodeFrameBytes(raw, &sub)
			if derr != nil {
				f, _ := encodeFrameBytes(hostReply{OK: false, Code: "invalid_argument", Error: derr.Error()}, nil)
				results[i] = f
				continue
			}
			rep, rbody, herr := httpFn(sub, sbody)
			if herr != nil {
				f, _ := encodeFrameBytes(hostReply{OK: false, Code: "network_error", Error: herr.Error()}, nil)
				results[i] = f
				continue
			}
			f, _ := encodeFrameBytes(rep, rbody)
			results[i] = f
		}
		e.mu.Lock()
		return hostReply{OK: true}, encodeBatchBytes(results)
	default:
		return hostReply{OK: false, Code: "invalid_argument", Error: "unknown op"}, nil
	}
}

type memRemoteObj struct {
	data    []byte
	etag    string
	modUnix int64
}

type memBackend struct {
	mu          sync.Mutex
	targetBase  string
	objects     map[string]memRemoteObj // key: prefix/rel
	failPutRel  string
	failPutErr  error
	putAttempts map[string]int
	folds       bool // names that differ only in case are the same file there
}

func newMemBackend(targetBase string) *memBackend {
	return &memBackend{
		targetBase:  targetBase,
		objects:     map[string]memRemoteObj{},
		putAttempts: map[string]int{},
	}
}

func (b *memBackend) Name() string { return "MockS3" }
func (b *memBackend) TargetID(prefix string) string {
	return b.targetBase + "|" + prefix
}
func (b *memBackend) Test() error { return nil }

func (b *memBackend) ListSpaces() ([]string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	seen := map[string]bool{}
	var out []string
	for k := range b.objects {
		k = strings.TrimPrefix(k, "/")
		i := strings.IndexByte(k, '/')
		if i <= 0 {
			continue
		}
		top := k[:i]
		if strings.HasPrefix(top, ".") || top == "node_modules" {
			continue
		}
		if !seen[top] {
			seen[top] = true
			out = append(out, top)
		}
	}
	return out, nil
}

func (b *memBackend) List(prefix string) ([]RemoteObject, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	p := strings.Trim(prefix, "/")
	if p != "" {
		p += "/"
	}
	var out []RemoteObject
	for k, obj := range b.objects {
		if !strings.HasPrefix(k, p) {
			continue
		}
		rel := strings.TrimPrefix(k, p)
		if rel == "" {
			continue
		}
		out = append(out, RemoteObject{
			Path:        rel,
			Size:        int64(len(obj.data)),
			ETag:        obj.etag,
			ModTimeUnix: obj.modUnix,
		})
	}
	return out, nil
}

func (b *memBackend) Get(prefix, rel string) ([]byte, RemoteObject, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	k := heldAs(b.folds, b.objects, joinSlash(prefix, rel))
	obj, ok := b.objects[k]
	if !ok {
		return nil, RemoteObject{}, fmt.Errorf("%w: %s", errRemoteNotFound, k)
	}
	return append([]byte(nil), obj.data...), RemoteObject{
		Path:        rel,
		Size:        int64(len(obj.data)),
		ETag:        obj.etag,
		ModTimeUnix: obj.modUnix,
	}, nil
}

func (b *memBackend) Put(prefix, rel string, data []byte) (RemoteObject, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.putLocked(prefix, rel, data)
}

func (b *memBackend) PutSpacesIndex(data []byte, previous *indexRevision) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if current, ok := b.objects[remoteSpacesIndexPath]; ok != (previous != nil) || ok && current.etag != previous.etag {
		return errIndexChanged
	}
	_, err := b.putLocked("", remoteSpacesIndexPath, data)
	return err
}

func (b *memBackend) putLocked(prefix, rel string, data []byte) (RemoteObject, error) {
	b.putAttempts[rel]++
	if b.failPutRel == rel && b.failPutErr != nil {
		return RemoteObject{}, b.failPutErr
	}
	sum := md5.Sum(data)
	etag := hex.EncodeToString(sum[:])
	mod := time.Now().Unix()
	k := heldAs(b.folds, b.objects, joinSlash(prefix, rel))
	b.objects[k] = memRemoteObj{
		data:    append([]byte(nil), data...),
		etag:    etag,
		modUnix: mod,
	}
	return RemoteObject{
		Path:        rel,
		Size:        int64(len(data)),
		ETag:        etag,
		ModTimeUnix: mod,
	}, nil
}

func (b *memBackend) Delete(prefix, rel string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.objects, heldAs(b.folds, b.objects, joinSlash(prefix, rel)))
	return nil
}

func TestSyncAllDocumentAndAttachmentTypesSurviveSecondSync(t *testing.T) {
	env := newMockHostEnv()
	env.attach(t)
	sp := spaceInfo{ID: "sp1", Name: "Work", AttachmentsDir: "my-files", AssetsDirName: "media"}
	env.spaces = []spaceInfo{sp}

	files := map[string][]byte{
		"Report.pdf":             []byte("%PDF-1.4"),
		"Book.epub":              []byte("EPUB"),
		"Page.html":              []byte("<html>hi</html>"),
		"Archive.mdz":            []byte("PKmdz"),
		"Sheet.db.md":            []byte("---\nview: table\n---\n"),
		"Plan.assets/data.csv":   []byte("a,b\n1,2\n"),
		"my-files/spec.zip":      []byte("PKzip"),
		"notes/media/audio.flac": []byte("fLaC"),
	}
	for rel, data := range files {
		env.setFile(sp.ID, rel, data, 1000, false)
	}

	backend := newMemBackend("s3|https://s3.example.com|bkt|ArcMD")
	// First sync: uploads everything.
	st1, err := syncOneSpace(backend, sp, "Work")
	if err != nil {
		t.Fatalf("first sync error: %v", err)
	}
	if st1.Uploaded != len(files) {
		t.Fatalf("first sync uploaded = %d, want %d", st1.Uploaded, len(files))
	}

	// Second sync: must NOT delete any local file.
	st2, err := syncOneSpace(backend, sp, "Work")
	if err != nil {
		t.Fatalf("second sync error: %v", err)
	}
	if st2.DeletedLocal != 0 || st2.DeletedRemote != 0 || len(env.trashed) != 0 {
		t.Fatalf("second sync unexpectedly deleted files: stats=%+v trashed=%v", st2, env.trashed)
	}
	for rel := range files {
		if !env.hasFile(sp.ID, rel) {
			t.Fatalf("local file %q vanished after second sync", rel)
		}
	}

	// A second device with an empty local space must download every file.
	env2 := newMockHostEnv()
	env2.attach(t)
	env2.spaces = []spaceInfo{sp}
	st3, err := syncOneSpace(backend, sp, "Work")
	if err != nil {
		t.Fatalf("second device sync error: %v", err)
	}
	if st3.Downloaded != len(files) {
		t.Fatalf("second device downloaded = %d, want %d", st3.Downloaded, len(files))
	}
	for rel, want := range files {
		got, ok := env2.getFile(sp.ID, rel)
		if !ok || string(got) != string(want) {
			t.Fatalf("second device missing/mismatched %q: ok=%v", rel, ok)
		}
	}
}

func TestDiscoveredRemoteFolderBindingsPreserveTheirKeys(t *testing.T) {
	backend := newMemBackend("mem://folders")
	folders := []string{"Work:2026", "Work-2026", " Archive. "}
	for _, folder := range folders {
		if _, err := backend.Put(folder, "Which.md", []byte(folder)); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := listRemoteSpaces(backend)
	if err != nil || len(entries) != len(folders) {
		t.Fatalf("discovery = %+v, %v", entries, err)
	}
	env := newMockHostEnv()
	env.attach(t)
	for _, entry := range entries {
		sp := spaceInfo{ID: "id-" + entry.Folder, Name: "Local"}
		// Exercise both the previous string setting and the persisted object format.
		for _, saved := range []any{entry.Folder, map[string]any{"remoteFolder": entry.Folder}} {
			cfg := map[string]any{"spaceBindings": map[string]any{sp.ID: saved}}
			folder := spacePrefixesWithBindings([]spaceInfo{sp}, spaceBindingsCfg(cfg))[sp.ID]
			if folder != entry.Folder {
				t.Fatalf("folder for %q = %q", entry.Folder, folder)
			}
			if _, err := syncOneSpace(backend, sp, folder); err != nil {
				t.Fatal(err)
			}
			if got, ok := env.getFile(sp.ID, "Which.md"); !ok || string(got) != entry.Folder {
				t.Fatalf("syncing %q returned %q", entry.Folder, got)
			}
		}
	}
}

func TestSyncTargetChangeResetsBaselineWithoutDeletingLocalFiles(t *testing.T) {
	env := newMockHostEnv()
	env.attach(t)
	sp := spaceInfo{ID: "sp1", Name: "Work"}
	env.spaces = []spaceInfo{sp}
	env.setFile(sp.ID, "Notes.md", []byte("# Important\n"), 1000, false)

	b1 := newMemBackend("s3|https://s3.example.com|bucket-a|ArcMD")
	st1, err := syncOneSpace(b1, sp, "Work")
	if err != nil || st1.Uploaded != 1 {
		t.Fatalf("initial sync failed: %+v, %v", st1, err)
	}

	// Simulate space rename OR prefix/bucket/provider change -> empty remote under new target!
	b2 := newMemBackend("s3|https://s3.example.com|bucket-b|NewPrefix")
	spRenamed := spaceInfo{ID: "sp1", Name: "WorkRenamed"}
	st2, err := syncOneSpace(b2, spRenamed, "WorkRenamed")
	if err != nil {
		t.Fatalf("sync after target change failed: %v", err)
	}
	if st2.DeletedLocal != 0 || len(env.trashed) != 0 {
		t.Fatalf("local files deleted on target change: stats=%+v trashed=%v", st2, env.trashed)
	}
	if st2.Uploaded != 1 || !env.hasFile(sp.ID, "Notes.md") {
		t.Fatalf("expected Notes.md to upload cleanly to new target, stats=%+v", st2)
	}
	bl, err := readBaseline(sp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bl.Target != b2.TargetID("WorkRenamed") {
		t.Fatalf("baseline target = %q, want %q", bl.Target, b2.TargetID("WorkRenamed"))
	}
}

func TestSyncOversizedSkippedAndCheckpointsSaved(t *testing.T) {
	env := newMockHostEnv()
	env.attach(t)
	sp := spaceInfo{ID: "sp1", Name: "Work"}
	env.spaces = []spaceInfo{sp}

	// Inject an oversized file (> 60 MiB) directly into mock file listing via custom size.
	env.setFile(sp.ID, "huge.png", []byte("placeholder"), 1000, false)
	// Override ListFiles size in a small wrapper? Better: test via a huge remote object + local small files.
	// And test local > maxSyncFileBytes by using a real 61-byte slice? No, allocate 60<<20 + 1 bytes is only 60MB, fast in test,
	// or test remote oversized entry without allocating 60MB!
	backend := newMemBackend("s3|https://s3.example.com|bkt|ArcMD")
	backend.mu.Lock()
	backend.objects["Work/assets/huge.mp4"] = memRemoteObj{
		data:    []byte("tiny"),
		etag:    "etag-huge",
		modUnix: 1000,
	}
	backend.mu.Unlock()
	// Wrap backend so List reports remote Size > maxSyncFileBytes.
	oversizeBackend := &oversizedListBackend{RemoteBackend: backend, oversizePath: "assets/huge.mp4"}

	// Also add 25 normal files so checkpointEveryOps (20) triggers at least once mid-loop.
	for i := 0; i < 25; i++ {
		env.setFile(sp.ID, fmt.Sprintf("doc-%02d.md", i), []byte("hi"), 1000, false)
	}

	st, err := syncOneSpace(oversizeBackend, sp, "Work")
	if err != nil {
		t.Fatalf("syncOneSpace failed: %v", err)
	}
	if st.Oversized != 1 {
		t.Fatalf("Oversized = %d, want 1", st.Oversized)
	}
	if env.hasFile(sp.ID, "assets/huge.mp4") {
		t.Fatal("oversized remote file should not be downloaded")
	}
	if st.Uploaded != 26 { // 25 docs + huge.png
		t.Fatalf("Uploaded = %d, want 26", st.Uploaded)
	}

	// Verify checkpointBaseline preserves untouched remaining base entries.
	base := syncBaseline{
		Version: 1,
		Target:  "t1",
		Files: map[string]baselineEntry{
			"a.md": {LocalSHA256: "sha-a"},
			"b.md": {LocalSHA256: "sha-b"},
		},
	}
	next := syncBaseline{
		Version: 1,
		Target:  "t1",
		Files: map[string]baselineEntry{
			"a.md": {LocalSHA256: "sha-a2"},
		},
	}
	if err := checkpointBaseline(sp.ID, "t1", next, base, []string{"b.md"}); err != nil {
		t.Fatal(err)
	}
	loaded, err := readBaseline(sp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Files["a.md"].LocalSHA256 != "sha-a2" || loaded.Files["b.md"].LocalSHA256 != "sha-b" {
		t.Fatalf("checkpointBaseline lost entries: %+v", loaded.Files)
	}
}

type oversizedListBackend struct {
	RemoteBackend
	oversizePath string
}

func (o *oversizedListBackend) List(prefix string) ([]RemoteObject, error) {
	items, err := o.RemoteBackend.List(prefix)
	if err != nil {
		return nil, err
	}
	for i := range items {
		if items[i].Path == o.oversizePath {
			items[i].Size = maxSyncFileBytes + 1
		}
	}
	return items, nil
}

func TestSyncAutoMergePutFailureRetriesCleanlyWithoutFakeConflict(t *testing.T) {
	env := newMockHostEnv()
	env.attach(t)
	sp := spaceInfo{ID: "sp1", Name: "Work"}
	env.spaces = []spaceInfo{sp}

	baseDoc := "title\nline 1\nline 2\nline 3\nfooter\n"
	env.setFile(sp.ID, "Note.md", []byte(baseDoc), 1000, false)

	backend := newMemBackend("s3|https://s3.example.com|bkt|ArcMD")
	if _, err := syncOneSpace(backend, sp, "Work"); err != nil {
		t.Fatal(err)
	}

	// Diverge non-overlapping edits on both sides.
	localDoc := "title local\nline 1\nline 2\nline 3\nfooter\n"
	remoteDoc := "title\nline 1\nline 2\nline 3\nfooter remote\n"
	env.setFile(sp.ID, "Note.md", []byte(localDoc), 2000, false)
	_, err := backend.Put("Work", "Note.md", []byte(remoteDoc))
	if err != nil {
		t.Fatal(err)
	}

	// Simulate Put failure right after local auto-merge write succeeds.
	backend.failPutRel = "Note.md"
	backend.failPutErr = errors.New("network timeout")
	st1, err1 := syncOneSpace(backend, sp, "Work")
	if err1 == nil {
		t.Fatal("expected error when auto-merged Put fails")
	}
	if items, err := readConflictItems(); err != nil || st1.Conflicts != 0 || len(items) != 0 {
		t.Fatalf("unexpected conflicts after Put failure: stats=%+v conflicts=%+v err=%v", st1, items, err)
	}
	gotLocal, _ := env.getFile(sp.ID, "Note.md")
	wantMerged := "title local\nline 1\nline 2\nline 3\nfooter remote\n"
	if string(gotLocal) != wantMerged {
		t.Fatalf("local merged content = %q, want %q", gotLocal, wantMerged)
	}

	// Next sync after network recovers must upload the merged local file cleanly!
	backend.failPutRel = ""
	backend.failPutErr = nil
	st2, err2 := syncOneSpace(backend, sp, "Work")
	if err2 != nil {
		t.Fatalf("retry sync failed: %v", err2)
	}
	if st2.Uploaded != 1 || st2.Conflicts != 0 {
		t.Fatalf("expected clean upload on retry, got %+v", st2)
	}
	remBytes, _, err := backend.Get("Work", "Note.md")
	if err != nil || string(remBytes) != wantMerged {
		t.Fatalf("remote after retry = %q, want %q (err=%v)", remBytes, wantMerged, err)
	}
}

func TestSyncStructuredFilesAndDirtyBinaryConflicts(t *testing.T) {
	if isTextSyncFile("Legacy.arcmd") || isTextSyncFile("Tasks.db.md") {
		t.Fatal("structured .arcmd and .db.md files must not undergo line-level auto-merge")
	}

	env := newMockHostEnv()
	env.attach(t)
	sp := spaceInfo{ID: "sp1", Name: "Work"}
	env.spaces = []spaceInfo{sp}

	// Dirty binary conflict must NOT create repeated conflict copies.
	env.setFile(sp.ID, "assets/pic.png", []byte("local-dirty-png"), 1000, true)
	backend := newMemBackend("s3|https://s3.example.com|bkt|ArcMD")
	if _, err := backend.Put("Work", "assets/pic.png", []byte("remote-png")); err != nil {
		t.Fatal(err)
	}
	st, err := syncOneSpace(backend, sp, "Work")
	if err != nil {
		t.Fatalf("dirty binary sync failed: %v", err)
	}
	if st.Skipped != 1 || st.Conflicts != 0 {
		t.Fatalf("expected dirty binary conflict to skip cleanly, got %+v", st)
	}
	if len(env.files[sp.ID]) != 1 {
		t.Fatalf("expected zero conflict copies for dirty binary, got %d files", len(env.files[sp.ID]))
	}

	// Non-dirty binary conflict where conflict copy uploads OK, but main Put fails:
	// baseline must still record the conflict copy so next sync doesn't misclassify it.
	env.setFile(sp.ID, "assets/pic.png", []byte("local-clean-png"), 2000, false)
	backend.failPutRel = "assets/pic.png"
	backend.failPutErr = errors.New("put main failed")
	_, err = syncOneSpace(backend, sp, "Work")
	if err == nil {
		t.Fatal("expected error when main Put fails")
	}
	bl, err := readBaseline(sp.ID)
	if err != nil {
		t.Fatal(err)
	}
	foundCopy := false
	for k := range bl.Files {
		if strings.Contains(k, "冲突副本") {
			foundCopy = true
		}
	}
	if !foundCopy {
		t.Fatalf("conflict copy was not recorded in baseline after partial binary conflict: %+v", bl.Files)
	}
}

func TestS3ProtocolTestPrefixNoRedirectHeadModTimeAndNormalization(t *testing.T) {
	t.Run("Test uses trailing slash prefix", func(t *testing.T) {
		var gotURL string
		setNativeHostBridge(func(reqFrame []byte) ([]byte, error) {
			var req hostRequest
			if _, err := decodeTestFrame(reqFrame, &req); err != nil {
				return nil, err
			}
			gotURL = req.URL
			if !req.NoRedirect {
				return nil, errors.New("expected NoRedirect=true on S3 requests")
			}
			return encodeTestFrame(hostReply{OK: true, Status: 200}, []byte(`<ListBucketResult></ListBucketResult>`))
		})
		defer setNativeHostBridge(nil)

		c, err := newS3Client("https://S3.US-EAST-1.AMAZONAWS.COM:443/custom path/", "us-east-1", "my-notes", "AKIA", "SECRET", "ArcMD", false, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Test(); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(gotURL, "prefix=ArcMD%2F") {
			t.Fatalf("Test() prefix missing trailing slash: %s", gotURL)
		}
		if !strings.HasPrefix(gotURL, "https://s3.us-east-1.amazonaws.com/custom%20path/my-notes?") {
			t.Fatalf("host/path not normalized or encoded: %s", gotURL)
		}

		// Also verify virtual-hosted host normalization without custom path.
		cVirt, err := newS3Client("https://S3.US-EAST-1.AMAZONAWS.COM:443", "us-east-1", "my-notes", "AKIA", "SECRET", "ArcMD", false, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := cVirt.Test(); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(gotURL, "https://my-notes.s3.us-east-1.amazonaws.com/?") {
			t.Fatalf("virtual-hosted URL not normalized: %s", gotURL)
		}
	})

	t.Run("307 Redirect surfaces Endpoint hint without stripping auth", func(t *testing.T) {
		setNativeHostBridge(func(reqFrame []byte) ([]byte, error) {
			var req hostRequest
			if _, err := decodeTestFrame(reqFrame, &req); err != nil {
				return nil, err
			}
			if !req.NoRedirect {
				return nil, errors.New("expected NoRedirect=true")
			}
			body := `<Error><Code>TemporaryRedirect</Code><Message>Please re-send</Message><Endpoint>my-notes.s3.us-west-2.amazonaws.com</Endpoint></Error>`
			return encodeTestFrame(hostReply{
				OK:      true,
				Status:  http.StatusTemporaryRedirect,
				Headers: map[string]string{"Location": "https://my-notes.s3.us-west-2.amazonaws.com/"},
			}, []byte(body))
		})
		defer setNativeHostBridge(nil)

		c, err := newS3Client("https://s3.us-east-1.amazonaws.com", "us-east-1", "my-notes", "AKIA", "SECRET", "ArcMD", false, false)
		if err != nil {
			t.Fatal(err)
		}
		err = c.Test()
		if err == nil || !strings.Contains(err.Error(), "my-notes.s3.us-west-2.amazonaws.com") {
			t.Fatalf("expected endpoint hint in 307 error, got %v", err)
		}
	})

	t.Run("Put HEAD fallback reads Last-Modified", func(t *testing.T) {
		wantTime := time.Date(2026, 12, 1, 10, 20, 30, 0, time.UTC)
		setNativeHostBridge(func(reqFrame []byte) ([]byte, error) {
			var req hostRequest
			if _, err := decodeTestFrame(reqFrame, &req); err != nil {
				return nil, err
			}
			if req.Method == http.MethodPut {
				return encodeTestFrame(hostReply{OK: true, Status: 200, Headers: map[string]string{}}, nil)
			}
			if req.Method == http.MethodHead {
				return encodeTestFrame(hostReply{
					OK:     true,
					Status: 200,
					Headers: map[string]string{
						"ETag":          `"abc123"`,
						"Last-Modified": wantTime.Format(http.TimeFormat),
					},
				}, nil)
			}
			return encodeTestFrame(hostReply{OK: true, Status: 405}, nil)
		})
		defer setNativeHostBridge(nil)

		c, err := newS3Client("https://s3.us-east-1.amazonaws.com", "us-east-1", "my-notes", "AKIA", "SECRET", "ArcMD", false, false)
		if err != nil {
			t.Fatal(err)
		}
		c.now = func() time.Time { return wantTime.Add(2 * time.Hour) }

		obj, err := c.Put("Work", "Note.md", []byte("hello"))
		if err != nil {
			t.Fatal(err)
		}
		if obj.ETag != "abc123" || obj.ModTimeUnix != wantTime.Unix() {
			t.Fatalf("Put HEAD fallback got %+v, want etag=abc123 modUnix=%d", obj, wantTime.Unix())
		}
	})

	t.Run("List trims leading slash from non-standard S3 key", func(t *testing.T) {
		setNativeHostBridge(func(reqFrame []byte) ([]byte, error) {
			var req hostRequest
			if _, err := decodeTestFrame(reqFrame, &req); err != nil {
				return nil, err
			}
			if req.Method == http.MethodHead {
				if !strings.HasSuffix(req.URL, "/my-notes/ArcMD/Work/Notes.md") {
					t.Fatalf("unexpected object probe: %s", req.URL)
				}
				return encodeTestFrame(hostReply{OK: true, Status: 200, Headers: map[string]string{"ETag": `"e1"`, "Content-Length": "5"}}, nil)
			}
			xmlBody := `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>/ArcMD/Work/Notes.md</Key><Size>5</Size><ETag>"e1"</ETag><LastModified>2026-12-01T10:20:30Z</LastModified></Contents></ListBucketResult>`
			return encodeTestFrame(hostReply{OK: true, Status: 200}, []byte(xmlBody))
		})
		defer setNativeHostBridge(nil)

		c, err := newS3Client("https://127.0.0.1:9000", "us-east-1", "my-notes", "AKIA", "SECRET", "ArcMD", true, true)
		if err != nil {
			t.Fatal(err)
		}
		items, err := c.List("Work")
		if err != nil {
			t.Fatal(err)
		}
		if len(items) != 1 || items[0].Path != "Notes.md" {
			t.Fatalf("unexpected listed items: %+v", items)
		}
	})

	var _ = json.Marshal
}

func TestS3AndWebDAVListSpaces(t *testing.T) {
	t.Run("S3 ListSpaces uses delimiter and skips hidden prefixes", func(t *testing.T) {
		var gotDelimiter, gotPrefix string
		setNativeHostBridge(func(reqFrame []byte) ([]byte, error) {
			var req hostRequest
			if _, err := decodeTestFrame(reqFrame, &req); err != nil {
				return nil, err
			}
			gotDelimiter = req.URL
			gotPrefix = req.URL
			xmlBody := `<ListBucketResult>
				<IsTruncated>false</IsTruncated>
				<CommonPrefixes><Prefix>ArcMD/.arcmd-sync/</Prefix></CommonPrefixes>
				<CommonPrefixes><Prefix>ArcMD/Work/</Prefix></CommonPrefixes>
				<CommonPrefixes><Prefix>ArcMD/学习/</Prefix></CommonPrefixes>
			</ListBucketResult>`
			return encodeTestFrame(hostReply{OK: true, Status: 200}, []byte(xmlBody))
		})
		defer setNativeHostBridge(nil)

		c, err := newS3Client("https://127.0.0.1:9000", "us-east-1", "my-notes", "AKIA", "SECRET", "ArcMD", true, true)
		if err != nil {
			t.Fatal(err)
		}
		got, err := c.ListSpaces()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(gotDelimiter, "delimiter=%2F") || !strings.Contains(gotPrefix, "prefix=ArcMD%2F") {
			t.Fatalf("unexpected query URL: %s", gotURLOrEmpty(gotDelimiter))
		}
		if len(got) != 2 || got[0] != "Work" || got[1] != "学习" {
			t.Fatalf("unexpected S3 spaces: %+v", got)
		}
	})

	t.Run("WebDAV ListSpaces parses Depth 1 collections and ignores 404 root", func(t *testing.T) {
		setNativeHostBridge(func(reqFrame []byte) ([]byte, error) {
			xmlBody := `<?xml version="1.0" encoding="utf-8"?>
			<D:multistatus xmlns:D="DAV:">
				<D:response><D:href>/dav/ArcMD/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
				<D:response><D:href>/dav/ArcMD/.arcmd-sync/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
				<D:response><D:href>/dav/ArcMD/Work/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
				<D:response><D:href>/dav/ArcMD/stray.txt</D:href><D:propstat><D:prop><D:resourcetype/></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
				<D:response><D:href>/dav/ArcMD/Personal/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
			</D:multistatus>`
			return encodeTestFrame(hostReply{OK: true, Status: 207}, []byte(xmlBody))
		})
		defer setNativeHostBridge(nil)

		c, err := newWebDAVClient("https://dav.jianguoyun.com/dav/", "u", "p", "ArcMD", false)
		if err != nil {
			t.Fatal(err)
		}
		got, err := c.ListSpaces()
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got[0] != "Personal" || got[1] != "Work" {
			t.Fatalf("unexpected WebDAV spaces: %+v", got)
		}
	})
}

func gotURLOrEmpty(s string) string { return s }

func TestRemoteSpaceIndexBindingsAndFilteredSync(t *testing.T) {
	backend := newMemBackend("mem://bucket/ArcMD")
	// Legacy space without metadata + rich space published by Device A.
	_, _ = backend.Put("Legacy", "Old.md", []byte("# Legacy\n"))

	envA := newMockHostEnv()
	envA.spaces = []spaceInfo{
		{
			ID:            "devA-work",
			Name:          "工作",
			Icon:          "💼",
			Color:         "#4F86F7",
			Theme:         &spaceThemeInfo{Colors: []string{"#4F86F7"}, Intensity: 0.8, Appearance: "dark"},
			AssetsDirName: "media",
		},
		{ID: "devA-other", Name: "日常"},
	}
	envA.setFile("devA-work", "Roadmap.md", []byte("# Roadmap\n"), 0, false)
	envA.setFile("devA-other", "Daily.md", []byte("# Daily\n"), 0, false)
	envA.attach(t)

	prefixesA := map[string]string{"devA-work": "工作", "devA-other": "日常"}
	if _, err := syncOneSpace(backend, envA.spaces[0], prefixesA["devA-work"]); err != nil {
		t.Fatal(err)
	}
	if _, err := syncOneSpace(backend, envA.spaces[1], prefixesA["devA-other"]); err != nil {
		t.Fatal(err)
	}
	if err := publishRemoteSpacesIndex(backend, envA.spaces, prefixesA, nil); err != nil {
		t.Fatal(err)
	}

	// Device B discovers all 3 remote spaces (including legacy folder without metadata).
	listed, err := listRemoteSpaces(backend)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 3 {
		t.Fatalf("expected 3 remote spaces, got %+v", listed)
	}
	var workEntry, legacyEntry remoteSpaceEntry
	for _, it := range listed {
		switch it.Folder {
		case "工作":
			workEntry = it
		case "Legacy":
			legacyEntry = it
		}
	}
	if !workEntry.HasMeta || workEntry.Icon != "💼" || workEntry.Theme == nil || workEntry.Theme.Appearance != "dark" || workEntry.AssetsDirName != "media" {
		t.Fatalf("missing rich metadata on Work entry: %+v", workEntry)
	}
	if legacyEntry.HasMeta || legacyEntry.Name != "Legacy" {
		t.Fatalf("unexpected legacy entry: %+v", legacyEntry)
	}

	// Device B binds local space named "My Work" to remote folder "工作" and syncs only that space.
	envB := newMockHostEnv()
	envB.spaces = []spaceInfo{
		{ID: "devB-work", Name: "My Work", Icon: "💼", AssetsDirName: "media"},
		{ID: "devB-personal", Name: "Personal"},
	}
	envB.setFile("devB-personal", "LocalOnly.md", []byte("# Local\n"), 0, false)
	envB.attach(t)

	prefixesB := spacePrefixesWithBindings(envB.spaces, map[string]spaceBinding{
		"devB-work": {RemoteFolder: "工作", RemoteID: workEntry.RemoteID},
	})
	if prefixesB["devB-work"] != "工作" {
		t.Fatalf("explicit binding not respected: %+v", prefixesB)
	}
	st, err := syncOneSpace(backend, envB.spaces[0], prefixesB["devB-work"])
	if err != nil {
		t.Fatal(err)
	}
	if st.Downloaded != 1 {
		t.Fatalf("expected 1 downloaded file, got %+v", st)
	}
	if data, ok := envB.getFile("devB-work", "Roadmap.md"); !ok || string(data) != "# Roadmap\n" {
		t.Fatalf("downloaded file mismatch: ok=%v data=%q", ok, data)
	}
	// Device B's Personal space was not synced -> LocalOnly.md should not be on remote.
	if _, _, err := backend.Get("Personal", "LocalOnly.md"); !errors.Is(err, errRemoteNotFound) {
		t.Fatalf("unexpected Personal upload: err=%v", err)
	}
}

type batchCountingBackend struct {
	*memBackend
	getBatchCalls int
	putBatchCalls int
}

func (b *batchCountingBackend) GetBatch(prefix string, rels []string) ([]RemoteGetResult, error) {
	b.getBatchCalls++
	out := make([]RemoteGetResult, len(rels))
	for i, rel := range rels {
		data, meta, err := b.Get(prefix, rel)
		out[i] = RemoteGetResult{Data: data, Meta: meta, Err: err}
	}
	return out, nil
}

func (b *batchCountingBackend) PutBatch(prefix string, items []RemotePutItem) ([]RemotePutResult, error) {
	b.putBatchCalls++
	out := make([]RemotePutResult, len(items))
	for i, it := range items {
		meta, err := b.Put(prefix, it.Rel, it.Data)
		out[i] = RemotePutResult{Meta: meta, Err: err}
	}
	return out, nil
}

func TestBatchSyncDownloadsUploadsAndStateFlush(t *testing.T) {
	mem := newMemBackend("mem://bucket/ArcMD")
	backend := &batchCountingBackend{memBackend: mem}

	envA := newMockHostEnv()
	envA.spaces = []spaceInfo{{ID: "spA", Name: "Notes"}}
	for i := 0; i < 6; i++ {
		envA.setFile("spA", fmt.Sprintf("Doc-%02d.md", i), []byte(fmt.Sprintf("# Doc %d\n", i)), 0, false)
	}
	envA.attach(t)

	stUp, err := syncOneSpace(backend, envA.spaces[0], "Notes")
	if err != nil {
		t.Fatal(err)
	}
	if stUp.Uploaded != 6 || backend.putBatchCalls == 0 {
		t.Fatalf("expected batched upload of 6 files, stats=%+v putBatchCalls=%d", stUp, backend.putBatchCalls)
	}

	// Verify base snapshots were persisted into state.
	for i := 0; i < 6; i++ {
		rel := fmt.Sprintf("Doc-%02d.md", i)
		if got, err := sdkGetState(baseTextKey("spA", rel)); err != nil || string(got) != fmt.Sprintf("# Doc %d\n", i) {
			t.Fatalf("missing flushed base snapshot for %s: %q", rel, got)
		}
	}

	// Device B downloads all 6 files via GetBatch.
	envB := newMockHostEnv()
	envB.spaces = []spaceInfo{{ID: "spB", Name: "Notes"}}
	envB.attach(t)

	stDown, err := syncOneSpace(backend, envB.spaces[0], "Notes")
	if err != nil {
		t.Fatal(err)
	}
	if stDown.Downloaded != 6 || backend.getBatchCalls == 0 {
		t.Fatalf("expected batched download of 6 files, stats=%+v getBatchCalls=%d", stDown, backend.getBatchCalls)
	}
	for i := 0; i < 6; i++ {
		rel := fmt.Sprintf("Doc-%02d.md", i)
		if data, ok := envB.getFile("spB", rel); !ok || string(data) != fmt.Sprintf("# Doc %d\n", i) {
			t.Fatalf("downloaded %s mismatch: ok=%v data=%q", rel, ok, data)
		}
	}
}

func TestSDKBatchFallbackOnOlderHost(t *testing.T) {
	env := newMockHostEnv()
	// Simulate older ArcMD host that returns unknown host operation for http.batch / state.set_batch.
	setNativeHostBridge(func(frame []byte) ([]byte, error) {
		var req hostRequest
		body, err := decodeTestFrame(frame, &req)
		if err != nil {
			return nil, err
		}
		if req.Op == "http.batch" || req.Op == "state.set_batch" {
			return encodeTestFrame(hostReply{
				OK:    false,
				Code:  "invalid_argument",
				Error: "unknown host operation",
			}, nil)
		}
		if req.Op == "http.request" {
			return encodeTestFrame(hostReply{OK: true, Status: 200}, []byte("ok:"+req.URL))
		}
		rep, rbody := env.dispatch(req, body)
		return encodeTestFrame(rep, rbody)
	})
	defer setNativeHostBridge(nil)

	if err := sdkSetStateBatch(map[string][]byte{"a.txt": []byte("1"), "b.txt": []byte("2")}); err != nil {
		t.Fatalf("sdkSetStateBatch fallback failed: %v", err)
	}
	if string(env.state["a.txt"]) != "1" || string(env.state["b.txt"]) != "2" {
		t.Fatalf("state fallback values mismatch: %+v", env.state)
	}
	resps, err := sdkDoHTTPBatch([]httpBatchRequest{
		{Method: "GET", URL: "https://example.com/1"},
		{Method: "GET", URL: "https://example.com/2"},
	})
	if err != nil || len(resps) != 2 || string(resps[0].Resp.Body) != "ok:https://example.com/1" || string(resps[1].Resp.Body) != "ok:https://example.com/2" {
		t.Fatalf("sdkDoHTTPBatch fallback failed: resps=%+v err=%v", resps, err)
	}
}

func TestErrorFormattingAndJianguoyun409Fallback(t *testing.T) {
	t.Run("WebDAV 409 on remote spaces index falls back to empty index", func(t *testing.T) {
		setNativeHostBridge(func(reqFrame []byte) ([]byte, error) {
			return encodeTestFrame(hostReply{OK: true, Status: http.StatusConflict}, []byte("parent folder does not exist"))
		})
		defer setNativeHostBridge(nil)

		c, err := newWebDAVClient("https://dav.jianguoyun.com/dav/", "u", "p", "ArcMD", false)
		if err != nil {
			t.Fatal(err)
		}
		idx, rev, err := loadRemoteSpacesIndex(c)
		if err != nil || rev != nil || len(idx.Spaces) != 0 {
			t.Fatalf("expected empty index on 409, got idx=%+v rev=%+v err=%v", idx, rev, err)
		}

		_, _, err = c.Get("Work", "Note.md")
		if err == nil || errors.Is(err, errRemoteNotFound) || !strings.Contains(err.Error(), "parent folder does not exist") {
			t.Fatalf("expected non-not-found error with body summary, got %v", err)
		}
	})

	t.Run("S3 non-XML error includes body summary and request ID", func(t *testing.T) {
		err := parseS3Error(http.StatusBadRequest, []byte("invalid\n  payload   token"), map[string]string{
			"X-Oss-Request-Id": "req-12345",
		})
		msg := err.Error()
		if !strings.Contains(msg, "400") || !strings.Contains(msg, "invalid payload token") || !strings.Contains(msg, "req-12345") {
			t.Fatalf("unexpected S3 error message: %s", msg)
		}
	})
}
