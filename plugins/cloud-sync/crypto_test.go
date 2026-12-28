package main

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

const e2ePass = "correct horse battery staple"

var e2eSpace = spaceInfo{ID: "sp1", Name: "Work"}

func e2eFiles() map[string][]byte {
	return map[string][]byte{
		"笔记.md":        []byte("第一段机密内容\n\n第二段\n\n第三段机密内容\n"),
		"子目录/另一篇.md":   []byte("另一篇的机密内容\n"),
		"空文件.md":       {},
		"assets/图.png": bytes.Repeat([]byte{0x89, 'P', 'N', 'G', 7}, 500),
	}
}

func openE2E(t *testing.T, inner RemoteBackend) RemoteBackend {
	t.Helper()
	b, err := withEncryption(inner, true, e2ePass, true)
	if err != nil {
		t.Fatalf("open encrypted backend: %v", err)
	}
	return b
}

func e2eDevice(files map[string][]byte) *mockHostEnv {
	env := newMockHostEnv()
	env.spaces = []spaceInfo{e2eSpace}
	for rel, data := range files {
		env.setFile(e2eSpace.ID, rel, data, 1000, false)
	}
	return env
}

func syncAs(t *testing.T, env *mockHostEnv, inner RemoteBackend) (syncStats, error) {
	t.Helper()
	env.attach(t)
	return syncOneSpace(openE2E(t, inner), e2eSpace, "Work")
}

func mustSync(t *testing.T, env *mockHostEnv, inner RemoteBackend) syncStats {
	t.Helper()
	st, err := syncAs(t, env, inner)
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	return st
}

func (e *mockHostEnv) content(rel string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if f := e.files[e2eSpace.ID][rel]; f != nil {
		return string(f.data)
	}
	return "<missing>"
}

func assertSameFiles(t *testing.T, env *mockHostEnv, want map[string][]byte) {
	t.Helper()
	for rel, data := range want {
		if got := env.content(rel); got != string(data) {
			t.Fatalf("%s: got %q, want %q", rel, got, data)
		}
	}
}

func TestE2ETwoDevicesRoundTripWithCiphertextOnlyRemote(t *testing.T) {
	remote := newMemBackend("webdav|test")
	a, b := e2eDevice(e2eFiles()), e2eDevice(nil)

	if st := mustSync(t, a, remote); st.Uploaded != len(e2eFiles()) {
		t.Fatalf("uploaded = %d", st.Uploaded)
	}
	for key, obj := range remote.objects {
		if strings.HasPrefix(key, "Work/") && !bytes.HasPrefix(obj.data, []byte(e2eMagic)) {
			t.Fatalf("%s is not encrypted", key)
		}
		if bytes.Contains(obj.data, []byte("机密内容")) || bytes.Contains(obj.data, []byte("PNG")) {
			t.Fatalf("plaintext leaked into %s", key)
		}
	}
	if st := mustSync(t, b, remote); st.Downloaded != len(e2eFiles()) {
		t.Fatalf("downloaded = %d", st.Downloaded)
	}
	assertSameFiles(t, b, e2eFiles())

	for _, env := range []*mockHostEnv{a, b} {
		st := mustSync(t, env, remote)
		if st.Uploaded+st.Downloaded+st.DeletedLocal+st.DeletedRemote+st.Conflicts != 0 {
			t.Fatalf("expected a no-op sync, got %+v", st)
		}
	}
}

func TestE2EConcurrentEditsAreStillMerged(t *testing.T) {
	remote := newMemBackend("webdav|test")
	a, b := e2eDevice(e2eFiles()), e2eDevice(nil)
	mustSync(t, a, remote)
	mustSync(t, b, remote)

	a.setFile(e2eSpace.ID, "笔记.md", []byte("A 改过的第一段\n\n第二段\n\n第三段机密内容\n"), 2000, false)
	b.setFile(e2eSpace.ID, "笔记.md", []byte("第一段机密内容\n\n第二段\n\nB 改过的第三段\n"), 3000, false)
	mustSync(t, a, remote)
	if st := mustSync(t, b, remote); st.Merged != 1 {
		t.Fatalf("merged = %d, stats %+v", st.Merged, st)
	}
	mustSync(t, a, remote)
	for _, env := range []*mockHostEnv{a, b} {
		got := env.content("笔记.md")
		if !strings.Contains(got, "A 改过的第一段") || !strings.Contains(got, "B 改过的第三段") {
			t.Fatalf("an edit was lost: %q", got)
		}
	}
}

func TestE2EMismatchedSettingsAbortBeforeTouchingAnything(t *testing.T) {
	remote := newMemBackend("webdav|test")
	mustSync(t, e2eDevice(e2eFiles()), remote)
	before := len(remote.objects)

	for name, tc := range map[string]struct {
		enabled    bool
		passphrase string
		want       string
	}{
		"wrong passphrase":    {true, "typo", "口令不正确"},
		"empty passphrase":    {true, "", "请填写加密口令"},
		"encryption disabled": {false, "", "远端目录是加密的"},
	} {
		_, err := withEncryption(remote, tc.enabled, tc.passphrase, true)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: err = %v", name, err)
		}
	}
	if len(remote.objects) != before {
		t.Fatalf("remote changed: %d -> %d", before, len(remote.objects))
	}
}

func TestE2ERefusesExistingPlaintextRemote(t *testing.T) {
	remote := newMemBackend("webdav|test")
	if _, err := remote.Put("Work", "a.md", []byte("plain")); err != nil {
		t.Fatal(err)
	}
	if _, err := withEncryption(remote, true, e2ePass, true); err == nil {
		t.Fatal("expected refusal")
	}
	if _, _, err := remote.Get("", e2eKeyFilePath); err == nil {
		t.Fatal("key file must not be written into a plaintext remote")
	}
	if b, err := withEncryption(remote, false, "", true); err != nil || b != RemoteBackend(remote) {
		t.Fatalf("plaintext mode must be untouched: %v %v", b, err)
	}
}

func TestE2ERemovedKeyFileWithDataLeftAborts(t *testing.T) {
	remote := newMemBackend("webdav|test")
	mustSync(t, e2eDevice(e2eFiles()), remote)
	delete(remote.objects, e2eKeyFilePath)
	if _, err := withEncryption(remote, true, e2ePass, true); err == nil {
		t.Fatal("expected abort")
	}
}

func TestE2EWipedRemoteReuploadsInsteadOfDeletingLocalFiles(t *testing.T) {
	remote := newMemBackend("webdav|test")
	a := e2eDevice(e2eFiles())
	mustSync(t, a, remote)
	remote.objects = map[string]memRemoteObj{}

	st := mustSync(t, a, remote)
	if st.DeletedLocal != 0 || len(a.trashed) != 0 || st.Uploaded != len(e2eFiles()) {
		t.Fatalf("stats %+v trashed %v", st, a.trashed)
	}
	assertSameFiles(t, a, e2eFiles())
}

func TestE2ECorruptObjectIsReportedNotDeletedOrWritten(t *testing.T) {
	remote := newMemBackend("webdav|test")
	a, b := e2eDevice(e2eFiles()), e2eDevice(nil)
	mustSync(t, a, remote)
	if _, err := remote.Put("Work", "笔记.md", []byte(e2eMagic+"garbage-garbage-garbage-garbage")); err != nil {
		t.Fatal(err)
	}

	st, err := syncAs(t, b, remote)
	if err == nil || !strings.Contains(err.Error(), "解密失败") {
		t.Fatalf("err = %v", err)
	}
	if got := b.content("笔记.md"); got != "<missing>" {
		t.Fatalf("corrupt data was written: %q", got)
	}
	if st.Downloaded != len(e2eFiles())-1 || st.DeletedRemote != 0 {
		t.Fatalf("stats %+v", st)
	}
	// A 的本地副本完好，也不能被覆盖或删除
	if _, err := syncAs(t, a, remote); err == nil {
		t.Fatal("expected an error on A")
	}
	assertSameFiles(t, a, e2eFiles())
	if _, ok := remote.objects["Work/笔记.md"]; !ok || len(a.trashed) != 0 {
		t.Fatalf("corrupt object removed or local trashed: %v", a.trashed)
	}
}

func TestE2ETestConnectionNeverWrites(t *testing.T) {
	remote := newMemBackend("webdav|test")
	if _, err := withEncryption(remote, true, e2ePass, false); err != nil {
		t.Fatal(err)
	}
	if len(remote.objects) != 0 {
		t.Fatalf("wrote %d objects", len(remote.objects))
	}
}

func TestE2ESpacesIndexStaysPlaintext(t *testing.T) {
	remote := newMemBackend("webdav|test")
	enc := openE2E(t, remote)
	index := []byte(`{"version":1,"spaces":{}}`)
	if err := enc.PutSpacesIndex(index, nil); err != nil {
		t.Fatal(err)
	}
	got, _, err := enc.Get("", remoteSpacesIndexPath)
	if err != nil || !bytes.Equal(got, index) {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestE2EDerivedKeyIsCachedOnlyAfterItVerifies(t *testing.T) {
	remote := newMemBackend("webdav|test")
	env := e2eDevice(e2eFiles())
	mustSync(t, env, remote)

	cached := func() (n int) {
		for k := range env.state {
			if strings.HasPrefix(k, e2eKeyCachePrefix) {
				n++
			}
		}
		return n
	}
	if cached() != 1 {
		t.Fatalf("cache entries = %d", cached())
	}
	if _, err := withEncryption(remote, true, "typo", true); err == nil {
		t.Fatal("expected wrong passphrase error")
	}
	if cached() != 1 {
		t.Fatalf("a wrong passphrase was cached")
	}
}

// 只改大小写的改名会经过上游的名字映射层；加密后内容照样要能读回来。
func TestE2ECaseOnlyRenameKeepsContent(t *testing.T) {
	for _, serverFolds := range []bool{true, false} {
		for _, diskFolds := range []bool{true, false} {
			mem := newMemBackend("webdav|case")
			mem.folds = serverFolds
			enc := openE2E(t, mem)
			first, second := newCaseDevice(t, enc, diskFolds), newCaseDevice(t, enc, diskFolds)
			only := func(d *caseDevice, text string) {
				t.Helper()
				got := d.has()
				if len(got) != 1 || !strings.EqualFold(got[0], "api.md: "+text) {
					t.Fatalf("server folds=%v disk folds=%v: device has %q, want one api.md with %q", serverFolds, diskFolds, got, text)
				}
			}

			first.write("api.md", "one")
			first.sync()
			second.sync()
			only(second, "one")

			first.rename("api.md", "API.md")
			first.sync()
			second.sync()
			second.sync()
			only(first, "one")
			only(second, "one")

			name := second.has()[0][:len("api.md")]
			second.write(name, "two")
			second.sync()
			first.sync()
			only(first, "two")
			only(second, "two")

			for key, obj := range mem.objects {
				if strings.HasPrefix(key, "Notes/") && !bytes.HasPrefix(obj.data, []byte(e2eMagic)) {
					t.Fatalf("%s is not encrypted", key)
				}
			}
		}
	}
}

// percentRejecting 模拟拒绝 % 的服务器：路径里只要有 % 就回 301。
type percentRejecting struct{ *memBackend }

func rejectPercent(parts ...string) error {
	for _, p := range parts {
		if strings.Contains(p, "%") {
			return fmt.Errorf("HTTP 301 Moved Permanently: %s", p)
		}
	}
	return nil
}

func (b percentRejecting) Get(prefix, rel string) ([]byte, RemoteObject, error) {
	if err := rejectPercent(prefix, rel); err != nil {
		return nil, RemoteObject{}, err
	}
	return b.memBackend.Get(prefix, rel)
}

func (b percentRejecting) Put(prefix, rel string, data []byte) (RemoteObject, error) {
	if err := rejectPercent(prefix, rel); err != nil {
		return RemoteObject{}, err
	}
	return b.memBackend.Put(prefix, rel, data)
}

func (b percentRejecting) Delete(prefix, rel string) error {
	if err := rejectPercent(prefix, rel); err != nil {
		return err
	}
	return b.memBackend.Delete(prefix, rel)
}

func TestE2EPercentNamesSyncThroughAServerThatRejectsThem(t *testing.T) {
	remote := percentRejecting{newMemBackend("webdav|strict")}
	files := map[string][]byte{
		"100% done.md":      []byte("一"),
		"50% off/a%20b.md":  []byte("二"),
		"assets/chart%.png": []byte("三"),
		"普通.md":             []byte("四"),
	}
	a, b := e2eDevice(files), e2eDevice(nil)

	if st := mustSync(t, a, remote); st.Uploaded != len(files) {
		t.Fatalf("uploaded = %d", st.Uploaded)
	}
	mustSync(t, b, remote)
	assertSameFiles(t, b, files)
	for _, env := range []*mockHostEnv{a, b} {
		if st := mustSync(t, env, remote); st.Uploaded+st.Downloaded+st.DeletedLocal+st.DeletedRemote+st.Conflicts != 0 {
			t.Fatalf("expected a no-op sync, got %+v", st)
		}
	}

	a.setFile(e2eSpace.ID, "100% done.md", []byte("改过"), 2000, false)
	delete(a.files[e2eSpace.ID], "assets/chart%.png")
	mustSync(t, a, remote)
	mustSync(t, b, remote)
	if got := b.content("100% done.md"); got != "改过" {
		t.Fatalf("edit did not arrive: %q", got)
	}
	if got := b.content("assets/chart%.png"); got != "<missing>" {
		t.Fatalf("deletion did not arrive: %q", got)
	}
}
