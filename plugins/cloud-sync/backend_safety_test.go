package main

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
)

func testDAV(t *testing.T, rawURL, root string) *webdavClient {
	t.Helper()
	c, err := newWebDAVClient(rawURL, "u", "p", root, false)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func testS3(t *testing.T) *s3Client {
	t.Helper()
	c, err := newS3Client("https://s3.example", "test", "bucket", "user", "key", "root", true, false)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestS3IncompleteListingsNeverDriveDeletion(t *testing.T) {
	const (
		truncated = "<IsTruncated>true</IsTruncated>"
		final     = "<IsTruncated>false</IsTruncated>"
		next      = "<NextContinuationToken>same</NextContinuationToken>"
		group     = "<CommonPrefixes><Prefix>root/Work/</Prefix></CommonPrefixes>"
		object    = "<Contents><Key>root/Work/first.md</Key></Contents>"
	)
	for _, tc := range []struct {
		name              string
		page              string
		wantCalls         int
		validForSpaceList bool
	}{
		{"missing token", truncated + object, 1, false},
		{"repeated token", truncated + next + object, 2, false},
		{"missing truncation flag with token", next + object, 1, false},
		{"final page with token", final + next + object, 1, false},
		{"grouped without delimiter", group, 1, true},
		{"mixed groups and objects without delimiter", final + group + object, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newMockHostEnv()
			env.attach(t)
			c := testS3(t)
			sp := spaceInfo{ID: "local", Name: "Work"}
			env.setFile(sp.ID, "last.md", []byte("keep"), 123, false)
			base := syncBaseline{Version: 1, Target: c.TargetID("Work"), Files: map[string]baselineEntry{
				"last.md": {LocalSize: 4, LocalModNano: 123, LocalSHA256: sha256HexBytes([]byte("keep"))},
			}}
			if err := saveBaseline(sp.ID, base); err != nil {
				t.Fatal(err)
			}
			original := bytes.Clone(env.state[baselineKey(sp.ID)])
			calls := 0
			env.httpFn = func(req hostRequest, body []byte) (hostReply, []byte, error) {
				calls++
				if calls > tc.wantCalls {
					t.Fatalf("listing did not terminate: %d requests", calls)
				}
				b := "<ListBucketResult>" + tc.page + "</ListBucketResult>"
				return hostReply{OK: true, Status: 200}, []byte(b), nil
			}
			if _, err := syncOneSpace(c, sp, "Work"); err == nil || calls != tc.wantCalls || len(env.trashed) != 0 || !bytes.Equal(original, env.state[baselineKey(sp.ID)]) {
				t.Fatalf("incomplete listing changed state or succeeded: calls=%d, trashed=%v, err=%v", calls, env.trashed, err)
			}
			calls = 0
			spaces, err := c.ListSpaces()
			if tc.validForSpaceList {
				if err != nil || !slices.Equal(spaces, []string{"Work"}) || calls != tc.wantCalls {
					t.Fatalf("grouped space list: %v, calls=%d, err=%v", spaces, calls, err)
				}
			} else if err == nil || spaces != nil || calls != tc.wantCalls {
				t.Fatalf("incomplete space list: %v, calls=%d, err=%v", spaces, calls, err)
			}
		})
	}
}

func TestS3ListChecksPrefixAndReadsFinalPage(t *testing.T) {
	env := newMockHostEnv()
	env.attach(t)
	c := testS3(t)
	for _, key := range []string{"root/Work/last.md", "root/Work2/other.md", "/root/Work/aliased.md"} {
		calls := 0
		env.httpFn = func(req hostRequest, body []byte) (hostReply, []byte, error) {
			if req.Method == "HEAD" {
				return hostReply{OK: true, Status: 404}, nil, nil
			}
			calls++
			u, err := url.Parse(req.URL)
			if err != nil {
				t.Fatal(err)
			}
			var b string
			switch u.Query().Get("continuation-token") {
			case "":
				b = "<IsTruncated>true</IsTruncated><NextContinuationToken>a+b</NextContinuationToken><Contents><Key>root/Work/first.md</Key></Contents>"
			case "a+b":
				b = "<IsTruncated>false</IsTruncated><Contents><Key>" + key + "</Key></Contents>"
			default:
				t.Fatalf("wrong token: %q", req.URL)
			}
			return hostReply{OK: true, Status: 200}, []byte("<ListBucketResult>" + b + "</ListBucketResult>"), nil
		}
		list, err := c.List("Work")
		if calls != 2 {
			t.Fatalf("calls=%d", calls)
		}
		if key == "root/Work/last.md" {
			if err != nil || len(list) != 2 || list[1].Path != "last.md" {
				t.Fatalf("list=%v, err=%v", list, err)
			}
		} else if err == nil || list != nil {
			t.Fatalf("out-of-prefix listing accepted: %v, err=%v", list, err)
		}
	}
}

const davOpen = `<D:multistatus xmlns:D="DAV:">`
const davClose = `</D:multistatus>`

func davEntry(href, props string) string {
	return "<D:response><D:href>" + href + "</D:href><D:propstat><D:prop>" + props + "</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>"
}

const collectionProp = `<D:resourcetype><D:collection/></D:resourcetype>`

func TestDAVListsCanonicalPathsAndRejectsUnboundedTrees(t *testing.T) {
	c := testDAV(t, "https://dav.example/base//dav/", "notes//ArcMD")
	env := newMockHostEnv()
	env.attach(t)
	const root = "/base/dav/notes/ArcMD/"
	env.httpFn = func(req hostRequest, _ []byte) (hostReply, []byte, error) {
		var child string
		switch req.URL {
		case "https://dav.example" + root:
			child = davEntry(root+"Work/", collectionProp)
		case "https://dav.example" + root + "Work/":
			child = davEntry(root+"Work/note.md", "<D:getcontentlength>8</D:getcontentlength>")
		default:
			t.Fatalf("non-canonical URL %q", req.URL)
		}
		return hostReply{OK: true, Status: 207}, []byte(davOpen + child + davClose), nil
	}
	if spaces, err := c.ListSpaces(); err != nil || !slices.Equal(spaces, []string{"Work"}) {
		t.Fatalf("spaces=%v, err=%v", spaces, err)
	}
	if list, err := c.List("Work"); err != nil || len(list) != 1 || list[0].Path != "note.md" {
		t.Fatalf("list=%v, err=%v", list, err)
	}
	for _, wide := range []bool{false, true} {
		calls := 0
		env.httpFn = func(req hostRequest, _ []byte) (hostReply, []byte, error) {
			calls++
			if calls > maxDAVDepth+1 {
				t.Fatalf("depth was not limited")
			}
			var b strings.Builder
			b.WriteString(davOpen)
			b.WriteString(davEntry(root+"Work/root.md", ""))
			if wide {
				for i := range maxDAVDirs {
					b.WriteString(davEntry(fmt.Sprintf("%sWork/dir%d/", root, i), collectionProp))
				}
			} else {
				b.WriteString(davEntry(strings.TrimPrefix(req.URL, "https://dav.example")+"child/", collectionProp))
			}
			b.WriteString(davClose)
			return hostReply{OK: true, Status: 207}, []byte(b.String()), nil
		}
		if list, err := c.List("Work"); err == nil || list != nil {
			t.Fatalf("partial tree returned: %v, %v", list, err)
		}
	}
}

func TestDAVRequestsRefuseRedirects(t *testing.T) {
	c := testDAV(t, "https://dav.example", "")
	env := newMockHostEnv()
	env.attach(t)
	env.httpFn = func(req hostRequest, _ []byte) (hostReply, []byte, error) {
		if !req.NoRedirect || (req.Method == "GET" && req.Headers["Accept-Encoding"] != "identity") {
			t.Fatalf("unexpected request policy for %s", req.Method)
		}
		return hostReply{OK: true, Status: 302}, []byte("redirect response"), nil
	}
	if c.Test() == nil {
		t.Fatal("accepted redirected connection")
	}
	if _, err := c.List(""); err == nil {
		t.Fatal("accepted redirected list")
	}
	if _, err := c.ListSpaces(); err == nil {
		t.Fatal("accepted redirected spaces")
	}
	if _, _, err := c.Get("", "1.md"); err == nil {
		t.Fatal("accepted redirected GET")
	}
	if _, err := c.Put("", "1.md", nil); err == nil {
		t.Fatal("accepted redirected PUT")
	}
	if c.Delete("", "1.md") == nil {
		t.Fatal("accepted redirected DELETE")
	}
	if rows, err := c.GetBatch("", []string{"1.md", "2.md"}); err != nil || rows[0].Err == nil || rows[1].Err == nil {
		t.Fatalf("batch get: %+v, %v", rows, err)
	}
	items := []RemotePutItem{{Rel: "1.md"}, {Rel: "2.md"}}
	if rows, err := c.PutBatch("", items); err != nil || rows[0].Err == nil || rows[1].Err == nil {
		t.Fatalf("batch put: %+v, %v", rows, err)
	}
	c.knownDirs[".arcmd-sync"] = true
	if err := c.PutSpacesIndex(nil, nil); err == nil {
		t.Fatal("accepted redirected index write")
	}
	if _, ok := c.statFile(c.urlFor("1.md")); ok {
		t.Fatal("accepted redirected stat")
	}
	env.httpFn = func(req hostRequest, _ []byte) (hostReply, []byte, error) {
		if !req.NoRedirect {
			t.Fatalf("redirects allowed for %s", req.Method)
		}
		if req.Method == "PROPFIND" {
			return hostReply{OK: true, Status: 404}, nil, nil
		}
		return hostReply{OK: true, Status: 302}, nil, nil
	}
	if err := c.ensureDir("", "new"); err == nil || c.knownDirs["new"] {
		t.Fatal("redirected MKCOL created directory")
	}
}

func TestDAVDownloadRejectsPartialOrEncodedBodies(t *testing.T) {
	for _, resp := range []httpResponse{
		{Status: 206, Body: []byte("partial")},
		{Status: 200, Headers: map[string]string{"Content-Encoding": "gzip"}, Body: []byte("encoded")},
	} {
		if data, _, err := parseDAVGetResponse("note.md", resp); err == nil || data != nil {
			t.Fatalf("incomplete representation accepted: data=%q err=%v", data, err)
		}
	}
}

func TestS3DownloadIdentityHeaderAndRejectsPartialOrEncodedBodies(t *testing.T) {
	c := testS3(t)
	env := newMockHostEnv()
	env.attach(t)
	env.httpFn = func(req hostRequest, _ []byte) (hostReply, []byte, error) {
		if req.Method == "GET" && req.Headers["Accept-Encoding"] != "identity" {
			return hostReply{}, nil, fmt.Errorf("S3 GET missing Accept-Encoding: identity: %+v", req.Headers)
		}
		if req.Method == "GET" && !strings.Contains(req.Headers["Authorization"], "accept-encoding") {
			return hostReply{}, nil, fmt.Errorf("Accept-Encoding not signed in SigV4: %q", req.Headers["Authorization"])
		}
		return hostReply{OK: true, Status: 200, Headers: map[string]string{"ETag": `"ok"`}}, []byte("hello"), nil
	}
	if data, meta, err := c.Get("Work", "note.md"); err != nil || string(data) != "hello" || meta.ETag != "ok" {
		t.Fatalf("Get: data=%q meta=%+v err=%v", data, meta, err)
	}
	if rows, err := c.GetBatch("Work", []string{"note.md"}); err != nil || len(rows) != 1 || rows[0].Err != nil || string(rows[0].Data) != "hello" {
		t.Fatalf("GetBatch: %+v, err=%v", rows, err)
	}
	for _, resp := range []httpResponse{
		{Status: 206, Body: []byte("partial")},
		{Status: 200, Headers: map[string]string{"Content-Encoding": "gzip"}, Body: []byte("encoded")},
	} {
		if data, _, err := parseS3GetResponse("note.md", resp); err == nil || data != nil {
			t.Fatalf("incomplete S3 representation accepted: data=%q err=%v", data, err)
		}
	}
}

func TestDAVListedMetadataSurvivesDownloadsAndConflicts(t *testing.T) {
	env := newMockHostEnv()
	env.attach(t)
	sp := spaceInfo{ID: "local", Name: "Work"}
	c := testDAV(t, "https://dav.example", "")
	rev := "v1"
	deleted := false
	gets := 0
	env.httpFn = func(req hostRequest, _ []byte) (hostReply, []byte, error) {
		switch req.Method {
		case "PROPFIND":
			props := `<D:getcontentlength>3</D:getcontentlength><D:getetag>"` + rev + `"</D:getetag><D:getlastmodified>Wed, 02 Dec 2026 10:00:00 GMT</D:getlastmodified>`
			xml := davOpen + davEntry("/Work/a.md", props)
			if !deleted {
				xml += davEntry("/Work/b.md", props)
			}
			return hostReply{OK: true, Status: 207}, []byte(xml + davClose), nil
		case "GET":
			gets++
			if req.Headers["Accept-Encoding"] != "identity" {
				t.Fatal("download requested compression")
			}
			if rev == "v1" {
				return hostReply{OK: true, Status: 200}, []byte("v1\n"), nil
			}
			return hostReply{OK: true, Status: 200, Headers: map[string]string{"ETag": `W/"variant"`}}, []byte("v2\n"), nil
		case "DELETE":
			if !strings.HasSuffix(req.URL, "/b.md") {
				t.Fatal("deleted wrong file")
			}
			deleted = true
			return hostReply{OK: true, Status: 204}, nil, nil
		default:
			t.Fatalf("unexpected %s", req.Method)
			return hostReply{}, nil, nil
		}
	}
	if st, err := syncOneSpace(c, sp, "Work"); err != nil || st.Downloaded != 2 {
		t.Fatalf("download: %+v, %v", st, err)
	}
	if st, err := syncOneSpace(c, sp, "Work"); err != nil || st.Unchanged != 2 || gets != 2 {
		t.Fatalf("unchanged: %+v, gets=%d, %v", st, gets, err)
	}
	base, err := readBaseline(sp.ID)
	if err != nil || base.Files["a.md"].RemoteETag != "v1" || base.Files["a.md"].RemoteModUnix == 0 {
		t.Fatalf("baseline=%v: %v", base, err)
	}
	delete(env.files[sp.ID], "b.md")
	if st, err := syncOneSpace(c, sp, "Work"); err != nil || st.DeletedRemote != 1 || !deleted {
		t.Fatalf("delete: %+v, %v", st, err)
	}
	env.setFile(sp.ID, "a.md", []byte("local\n"), 123, false)
	rev = "v2"
	if st, err := syncOneSpace(c, sp, "Work"); err != nil || st.Conflicts != 1 {
		t.Fatalf("conflict: %+v, %v", st, err)
	}
	conflicts, err := readConflictItems()
	if err != nil || len(conflicts) != 1 || conflicts[0].RemoteETag != "v2" || conflicts[0].RemoteModUnix == 0 {
		t.Fatalf("conflicts=%v, err=%v", conflicts, err)
	}
}

func TestSyncCommandReturnsCompletedSpaceIDsOnPartialFailure(t *testing.T) {
	env := newMockHostEnv()
	env.attach(t)
	env.config = map[string]any{"provider": "webdav", "webdavURL": "https://dav.example", "spaces": []string{"good", "bad"}}
	env.spaces = []spaceInfo{{ID: "good", Name: "Good"}, {ID: "bad", Name: "Bad"}}
	env.httpFn = func(req hostRequest, _ []byte) (hostReply, []byte, error) {
		switch {
		case strings.Contains(req.URL, "/Bad"):
			return hostReply{OK: true, Status: 503}, nil, nil
		case req.Method == "PROPFIND":
			return hostReply{OK: true, Status: 207}, []byte(davOpen + davClose), nil
		case req.Method == "GET":
			return hostReply{OK: true, Status: 404}, nil, nil
		case req.Method == "PUT":
			return hostReply{OK: true, Status: 201}, nil, nil
		default:
			return hostReply{}, nil, errors.New("unexpected " + req.Method)
		}
	}
	resp, err := handleRequest(pluginRequest{Command: "sync-now"})
	if err != nil || !strings.Contains(resp.Status, "失败") || !slices.Equal(resp.Data["syncedSpaceIds"].([]string), []string{"good"}) {
		t.Fatalf("response=%+v, err=%v", resp, err)
	}
	env.config["spaces"] = []string{}
	resp, err = handleRequest(pluginRequest{Command: "sync-now"})
	if err != nil || resp.Data["syncedSpaceIds"].([]string) == nil || len(resp.Data["syncedSpaceIds"].([]string)) != 0 {
		t.Fatalf("empty result=%+v, err=%v", resp, err)
	}
}

func TestDAVDiscoveryVerifiesMissingRoot(t *testing.T) {
	env := newMockHostEnv()
	env.attach(t)
	env.config = map[string]any{"provider": "webdav", "webdavURL": "https://dav.example/dav", "webdavRoot": "ArcMD"}
	for _, exists := range []bool{false, true} {
		env.httpFn = func(req hostRequest, _ []byte) (hostReply, []byte, error) {
			if req.URL == "https://dav.example/dav/" && exists {
				return hostReply{OK: true, Status: 207}, []byte(davOpen + davClose), nil
			}
			return hostReply{OK: true, Status: 404}, nil, nil
		}
		resp, err := handleRequest(pluginRequest{Command: "list-remote-spaces"})
		if exists {
			if err != nil || len(resp.Data["remoteSpaces"].([]remoteSpaceEntry)) != 0 {
				t.Fatalf("empty root: %+v, %v", resp, err)
			}
		} else if err == nil || !strings.Contains(err.Error(), "404") {
			t.Fatalf("invalid endpoint shown as empty: %+v, %v", resp, err)
		}
	}
}
