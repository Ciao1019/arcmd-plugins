package main

import (
	"errors"
	"testing"
	"time"
)

func syncFolderTest(t *testing.T, env *mockHostEnv, backend RemoteBackend, bindings map[string]spaceBinding, only ...string) error {
	t.Helper()
	env.attach(t)
	var ids []string
	for _, sp := range env.spaces {
		ids = append(ids, sp.ID)
	}
	_, err := syncSelectedSpaces(backend, ids, only, bindings, syncRecord{}, time.Now())
	return err
}

func TestAutomaticFolderSurvivesRenameAndSecondDevice(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name := "current"
		if legacy {
			name = "upgrade"
		}
		t.Run(name, func(t *testing.T) {
			env := newMockHostEnv()
			b := newMemBackend("s3|bucket|root")
			env.spaces = []spaceInfo{{ID: "one", Name: "AA"}}
			env.setFile("one", "Note.md", []byte("old"), 1000, false)
			if err := syncFolderTest(t, env, b, nil); err != nil {
				t.Fatal(err)
			}
			if legacy {
				delete(env.state, autoFolderKey(b, "one"))
			}
			env.spaces[0].Name = "BB"
			items, err := listRemoteSpaces(b)
			if err != nil {
				t.Fatal(err)
			}
			before := discoveryData(b, map[string]any{"spaces": []string{"one"}}, items)
			if before["automaticSpaceFolders"].(map[string]string)["one"] != "AA" {
				t.Fatalf("discovery before resync: %v", before)
			}
			env.setFile("one", "Note.md", []byte("new text"), 2000, false)
			if err := syncFolderTest(t, env, b, nil); err != nil {
				t.Fatal(err)
			}
			idx, _, err := loadRemoteSpacesIndex(b)
			if err != nil || len(idx.Spaces) != 1 || idx.Spaces["AA"].Name != "BB" || idx.Spaces["AA"].RemoteID != "one" {
				t.Fatalf("index=%v, err=%v", idx, err)
			}
			if _, _, err := b.Get("BB", "Note.md"); !errors.Is(err, errRemoteNotFound) {
				t.Fatalf("second folder was created: %v", err)
			}
			data := discoveryData(b, map[string]any{"spaces": []string{"one"}}, nil)
			if data["automaticSpaceFolders"].(map[string]string)["one"] != "AA" {
				t.Fatal(data)
			}
			second := newMockHostEnv()
			second.spaces = []spaceInfo{{ID: "two", Name: "alias"}}
			if err := syncFolderTest(t, second, b, map[string]spaceBinding{"two": {RemoteFolder: "AA", RemoteID: "one"}}); err != nil {
				t.Fatal(err)
			}
			if got, _ := second.getFile("two", "Note.md"); string(got) != "new text" {
				t.Fatalf("other device got %q", got)
			}
		})
	}
}

func TestAutomaticFolderRespectsTargetAndExplicitBindings(t *testing.T) {
	env := newMockHostEnv()
	b := newMemBackend("s3|bucket|root")
	other := newMemBackend("webdav|other")
	env.spaces = []spaceInfo{{ID: "one", Name: "Work"}}
	env.setFile("one", "Note.md", []byte("hello"), 1000, false)
	if err := syncFolderTest(t, env, b, nil); err != nil {
		t.Fatal(err)
	}
	env.spaces[0].Name = "New"
	if err := syncFolderTest(t, env, other, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := other.Get("New", "Note.md"); err != nil {
		t.Fatal(err)
	}
	env.spaces = append(env.spaces, spaceInfo{ID: "second", Name: "Work"})
	env.setFile("second", "More.md", []byte("two"), 1000, false)
	if err := syncFolderTest(t, env, b, nil, "second"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.Get("Work-second", "More.md"); err != nil {
		t.Fatal(err)
	}
	if err := syncFolderTest(t, env, b, map[string]spaceBinding{"one": {RemoteFolder: "Pinned", RemoteID: "remote-id"}}, "one"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.Get("Pinned", "Note.md"); err != nil {
		t.Fatal(err)
	}
	if err := syncFolderTest(t, env, b, nil, "one"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.Get("New", "Note.md"); !errors.Is(err, errRemoteNotFound) {
		t.Fatal("lost original automatic folder")
	}
}

func TestDuplicateRemoteIDsRequireAnExplicitChoice(t *testing.T) {
	env := newMockHostEnv()
	b := newMemBackend("remote")
	env.spaces = []spaceInfo{{ID: "one", Name: "New"}}
	env.setFile("one", "Local.md", []byte("keep locally"), 1000, false)
	for _, dir := range []string{"Old", "New"} {
		if _, err := b.Put(dir, "Copy.md", []byte(dir)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.Put("", remoteSpacesIndexPath, []byte(`{"version":1,"spaces":{"Old":{"remoteId":"one"},"New":{"remoteId":"one"}}}`)); err != nil {
		t.Fatal(err)
	}
	if err := syncFolderTest(t, env, b, nil); err == nil {
		t.Fatal("ambiguous sync proceeded")
	}
	if env.hasFile("one", "Copy.md") || !env.hasFile("one", "Local.md") {
		t.Fatal("changed local files")
	}
	for _, dir := range []string{"Old", "New"} {
		if _, _, err := b.Get(dir, "Local.md"); !errors.Is(err, errRemoteNotFound) {
			t.Fatal("wrote to ambiguous folder")
		}
	}
	if err := syncFolderTest(t, env, b, map[string]spaceBinding{"one": {RemoteFolder: "Old", RemoteID: "one"}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := env.getFile("one", "Copy.md"); string(got) != "Old" {
		t.Fatalf("downloaded %q", got)
	}
	if got, _, _ := b.Get("New", "Copy.md"); string(got) != "New" {
		t.Fatal("changed other copy")
	}
}

func TestIndexAloneCannotRedirectAutomaticSync(t *testing.T) {
	env := newMockHostEnv()
	env.attach(t)
	b := newMemBackend("remote")
	spaces := []spaceInfo{{ID: "one", Name: "Local"}}
	idx := remoteSpacesIndex{Spaces: map[string]remoteSpaceEntry{"Other": {RemoteID: "one"}}}
	plan := planSpaceFolders(b, spaces, nil, idx)
	if plan.prefixes["one"] == "Other" || plan.problems["one"] == nil {
		t.Fatal("untrusted metadata changed the target")
	}
}

func TestAutomaticFoldersIsolatedByDAVAccount(t *testing.T) {
	key := func(account, password string) string {
		t.Helper()
		dav, err := newWebDAVClient("https://dav.example.invalid", account, password, "Notes", false)
		if err != nil {
			t.Fatal(err)
		}
		return autoFolderKey(dav, "same-id")
	}
	if key("one", "before") == key("two", "before") || key("one", "before") != key("one", "after") {
		t.Fatal("account separation or password rotation changed the wrong mapping")
	}
}

func TestFailedUploadKeepsItsFolderOnRetry(t *testing.T) {
	env := newMockHostEnv()
	b := newMemBackend("remote")
	b.failPutRel = "Note.md"
	b.failPutErr = errors.New("offline")
	env.spaces = []spaceInfo{{ID: "one", Name: "AA"}}
	env.setFile("one", "Note.md", []byte("old"), 1000, false)
	if err := syncFolderTest(t, env, b, nil); err == nil {
		t.Fatal("expected failure")
	}
	env.spaces[0].Name = "BB"
	b.failPutRel = ""
	if err := syncFolderTest(t, env, b, nil); err != nil {
		t.Fatal(err)
	}
	if got, _, err := b.Get("AA", "Note.md"); err != nil || string(got) != "old" {
		t.Fatal("retry changed its original destination")
	}
}

func TestMissingFolderDuringRenamePreservesLocalFiles(t *testing.T) {
	for _, leftover := range []string{"", ".DS_Store", "Unrelated.md"} {
		t.Run("leftover="+leftover, func(t *testing.T) {
			env := newMockHostEnv()
			b := newMemBackend("remote")
			env.spaces = []spaceInfo{{ID: "one", Name: "AA"}}
			env.setFile("one", "Keep.md", []byte("keep"), 1000, false)
			if err := syncFolderTest(t, env, b, nil); err != nil {
				t.Fatal(err)
			}
			if err := b.Delete("AA", "Keep.md"); err != nil {
				t.Fatal(err)
			}
			if leftover != "" {
				if _, err := b.Put("AA", leftover, []byte("unrelated")); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := b.Put("BB", "Keep.md", []byte("moved")); err != nil {
				t.Fatal(err)
			}
			env.spaces[0].Name = "BB"
			if err := syncFolderTest(t, env, b, nil); err == nil {
				t.Fatalf("missing folder accepted as a mass deletion, trashed = %v", env.trashed)
			}
			if !env.hasFile("one", "Keep.md") || len(env.trashed) != 0 {
				t.Fatal("local file deleted after rename")
			}
			if got, _, err := b.Get("BB", "Keep.md"); err != nil || string(got) != "moved" {
				t.Fatal("changed the moved directory")
			}
			base, err := readBaseline("one")
			if err != nil || len(base.Files) != 1 || base.Target != b.TargetID("AA") {
				t.Fatal("lost baseline during rename")
			}
		})
	}
}

func TestRenamedSpaceSyncsOrdinaryDeletionsAndConfirmedFolder(t *testing.T) {
	env := newMockHostEnv()
	b := newMemBackend("remote")
	env.spaces = []spaceInfo{{ID: "one", Name: "AA"}}
	for _, file := range []string{"Keep.md", "Remove.md"} {
		env.setFile("one", file, []byte(file), 1000, false)
	}
	if err := syncFolderTest(t, env, b, nil); err != nil {
		t.Fatal(err)
	}
	env.spaces[0].Name = "BB"
	if err := b.Delete("AA", "Remove.md"); err != nil {
		t.Fatal(err)
	}
	if err := syncFolderTest(t, env, b, nil); err != nil {
		t.Fatal(err)
	}
	if env.hasFile("one", "Remove.md") || !env.hasFile("one", "Keep.md") {
		t.Fatal("ordinary remote deletion did not propagate")
	}
	if err := b.Delete("AA", "Keep.md"); err != nil {
		t.Fatal(err)
	}
	if err := syncFolderTest(t, env, b, nil); err == nil || !env.hasFile("one", "Keep.md") {
		t.Fatal("unconfirmed deletion proceeded")
	}
	if err := syncFolderTest(t, env, b, map[string]spaceBinding{"one": {RemoteFolder: "AA"}}); err != nil {
		t.Fatal(err)
	}
	if env.hasFile("one", "Keep.md") || len(env.trashed) != 2 {
		t.Fatalf("confirmed folder was not honored, trashed = %v", env.trashed)
	}
}

func TestDAVAccountSwitchDoesNotDeleteLocalFiles(t *testing.T) {
	env := newMockHostEnv()
	env.attach(t)
	sp := spaceInfo{ID: "one", Name: "AA"}
	client := func(user string) *webdavClient {
		c, err := newWebDAVClient("https://dav.example.invalid", user, "pw", "", false)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	env.httpFn = func(req hostRequest, body []byte) (hostReply, []byte, error) {
		switch req.Method {
		case "PROPFIND":
			return hostReply{OK: true, Status: 207}, []byte(davOpen + davClose), nil
		case "MKCOL", "PUT":
			return hostReply{OK: true, Status: 201}, nil, nil
		default:
			t.Fatalf("unexpected %s", req.Method)
			return hostReply{}, nil, nil
		}
	}
	env.setFile("one", "Note.md", []byte("keep"), 1000, false)
	for _, name := range []string{"first", "second"} {
		st, err := syncOneSpace(client(name), sp, "AA")
		if err != nil || st.Uploaded != 1 || len(env.trashed) != 0 || !env.hasFile("one", "Note.md") {
			t.Fatalf("DAV account %s sync stats = %+v, trashed = %v, err=%v", name, st, env.trashed, err)
		}
	}
}

func TestDAVLegacyRenameRetainsFolderAndMigratesBaseline(t *testing.T) {
	env := newMockHostEnv()
	env.attach(t)
	dav := testDAV(t, "https://dav.example.invalid", "")
	sp := spaceInfo{ID: "one", Name: "BB"}
	oldTarget := "webdav|https://dav.example.invalid|AA"
	env.state[spaceMetaKey(sp.ID, oldTarget)] = []byte(`{"remoteId":"one","folder":"AA","name":"AA"}`)
	env.setFile(sp.ID, "Note.md", []byte("keep"), 1000, false)
	base := syncBaseline{Target: oldTarget, Files: map[string]baselineEntry{"Note.md": {LocalSize: 4, LocalModNano: 1000, LocalSHA256: sha256HexBytes([]byte("keep")), RemoteSize: 4, RemoteETag: "v1"}}}
	if err := saveBaseline(sp.ID, base); err != nil {
		t.Fatal(err)
	}
	if folder, _, err := previousAutoFolder(dav, sp.ID, "AA"); err != nil || folder != "AA" {
		t.Fatalf("old mapping = %q, err = %v", folder, err)
	}
	var files string
	env.httpFn = func(req hostRequest, _ []byte) (hostReply, []byte, error) {
		if req.Method != "PROPFIND" || req.URL != "https://dav.example.invalid/AA/" {
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
		}
		return hostReply{OK: true, Status: 207}, []byte(davOpen + files + davClose), nil
	}
	if _, err := syncSpaceFiles(dav, sp, "AA", false); err == nil || len(env.trashed) > 0 {
		t.Fatal("empty account was trusted during upgrade")
	}
	files = davEntry("/AA/Note.md", `<D:getcontentlength>4</D:getcontentlength><D:getetag>"v1"</D:getetag>`)
	if st, err := syncSpaceFiles(dav, sp, "AA", false); err != nil || st.Unchanged != 1 {
		t.Fatalf("upgrade re-transferred the document, stats=%+v, err=%v", st, err)
	}
	after, err := readBaseline(sp.ID)
	if err != nil || after.Target == oldTarget || after.Target != dav.TargetID("AA") || len(after.Files) != 1 {
		t.Fatalf("baseline not migrated: %+v, err=%v", after, err)
	}
}
