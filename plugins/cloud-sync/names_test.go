package main

import (
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// caseDevice is a device with one space that is synced to cloud.
type caseDevice struct {
	*mockHostEnv
	t     *testing.T
	cloud RemoteBackend
	clock int64
}

var caseSpace = spaceInfo{ID: "s", Name: "Notes"}

func newCaseDevice(t *testing.T, cloud RemoteBackend, folds bool) *caseDevice {
	d := &caseDevice{mockHostEnv: newMockHostEnv(), t: t, cloud: cloud, clock: 1_000_000_000}
	d.folds = folds
	d.files["s"] = map[string]*mockHostFile{}
	return d
}

func (d *caseDevice) write(rel, text string) {
	d.clock += 1_000_000_000
	d.setFile("s", rel, []byte(text), d.clock, false)
}

func (d *caseDevice) rename(from, to string) {
	d.t.Helper()
	f := d.files["s"][from]
	if f == nil {
		d.t.Fatalf("setup: %q is not in %q", from, d.has())
	}
	delete(d.files["s"], from)
	d.files["s"][to] = f
}

func (d *caseDevice) try() (syncStats, error) {
	setNativeHostBridge(d.handleFrame)
	defer setNativeHostBridge(nil)
	return syncOneSpace(d.cloud, caseSpace, "Notes")
}

func (d *caseDevice) sync() syncStats {
	d.t.Helper()
	stats, err := d.try()
	if err != nil {
		d.t.Fatal(err)
	}
	return stats
}

// has are the files with their texts.
func (d *caseDevice) has() []string {
	var out []string
	for rel, f := range d.files["s"] {
		out = append(out, rel+": "+string(f.data))
	}
	slices.Sort(out)
	return out
}

func (d *caseDevice) want(files ...string) {
	d.t.Helper()
	if got := d.has(); !slices.Equal(got, files) {
		d.t.Errorf("the device has %q, want %q", got, files)
	}
	if len(d.trashed) > 0 {
		d.t.Errorf("in the trash: %q", d.trashed)
	}
}

func (b *memBackend) want(t *testing.T, files ...string) {
	t.Helper()
	var got []string
	for key, obj := range b.objects {
		if rel, ok := strings.CutPrefix(key, "Notes/"); ok {
			got = append(got, rel+": "+string(obj.data))
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, files) {
		t.Errorf("the cloud has %q, want %q", got, files)
	}
}

func TestCaseOnlyRenameWhereTheCloudIgnoresCase(t *testing.T) {
	for _, c := range []struct{ name, from, to string }{
		{"lower to upper", "api.md", "API.md"},
		{"upper to lower", "API.md", "api.md"},
		{"folder", "Work/plan.md", "work/plan.md"},
	} {
		for _, folds := range []bool{true, false} {
			t.Run(c.name, func(t *testing.T) {
				cloud := newMemBackend("dav")
				cloud.folds = true
				d := newCaseDevice(t, cloud, folds)
				d.write(c.from, "one")
				d.sync()
				d.rename(c.from, c.to)
				d.write("0 new.md", "new") // is uploaded together with what follows
				for range 3 {
					d.sync()
					d.want("0 new.md: new", c.to+": one")
					cloud.want(t, "0 new.md: new", c.from+": one")
				}

				// What is written afterwards goes both ways, and so does a deletion.
				d.write(c.to, "two")
				d.sync()
				cloud.want(t, "0 new.md: new", c.from+": two")
				if _, err := cloud.Put("Notes", c.from, []byte("three")); err != nil {
					t.Fatal(err)
				}
				d.sync()
				d.want("0 new.md: new", c.to+": three")
				delete(d.files["s"], c.to)
				d.sync()
				cloud.want(t, "0 new.md: new")
			})
		}
	}
}

func TestCaseOnlyRenameReachesTheCloudAndOtherDevices(t *testing.T) {
	for _, folds := range []bool{true, false} {
		cloud := newMemBackend("s3")
		first, second := newCaseDevice(t, cloud, folds), newCaseDevice(t, cloud, folds)
		first.write("api.md", "one")
		first.sync()
		second.sync()
		second.want("api.md: one")

		first.rename("api.md", "API.md")
		first.sync()
		first.want("API.md: one")
		cloud.want(t, "API.md: one")
		for range 2 {
			second.sync()
			if folds { // the disk has no second name for it, and the file is as it was
				second.want("api.md: one")
			} else if got := second.has(); !slices.Equal(got, []string{"API.md: one"}) {
				t.Errorf("the second device has %q", got)
			}
			cloud.want(t, "API.md: one")
		}
		if !folds {
			continue
		}

		// Both go on writing, each under its own name.
		second.write("api.md", "two")
		second.sync()
		cloud.want(t, "API.md: two")
		first.sync()
		first.want("API.md: two")
		first.write("API.md", "three")
		first.sync()
		second.sync()
		second.want("api.md: three")

		// The second one takes the new name as well.
		second.rename("api.md", "API.md")
		second.write("API.md", "four")
		if stats := second.sync(); stats.Conflicts > 0 {
			t.Errorf("a conflict: %+v", stats)
		}
		second.want("API.md: four")
		cloud.want(t, "API.md: four")
		first.sync()
		first.want("API.md: four")
	}
}

func TestCaseOnlyRenameWhileAnotherDeviceWrites(t *testing.T) {
	for _, folds := range []bool{true, false} {
		cloud := newMemBackend("cloud")
		cloud.folds = folds
		first, second := newCaseDevice(t, cloud, true), newCaseDevice(t, cloud, true)
		first.write("api.md", "head\n\nmiddle\n\nend\n")
		first.sync()
		second.sync()
		second.write("api.md", "head\n\nmiddle\n\nend of the second\n")
		second.sync()

		first.rename("api.md", "API.md")
		first.write("API.md", "head of the first\n\nmiddle\n\nend\n")
		if stats := first.sync(); stats.Merged != 1 {
			t.Errorf("not merged: %+v", stats)
		}
		both := "head of the first\n\nmiddle\n\nend of the second\n"
		first.want("API.md: " + both)
		for range 2 {
			second.sync()
			second.want("api.md: " + both)
			first.sync()
			first.want("API.md: " + both)
		}
	}
}

func TestFilesThatDifferOnlyInCase(t *testing.T) {
	cloud := newMemBackend("s3")
	first, second := newCaseDevice(t, cloud, false), newCaseDevice(t, cloud, false)
	first.write("Readme.md", "one")
	second.write("README.md", "two")
	first.sync()
	second.sync()
	first.sync()
	second.sync()
	first.want("README.md: two", "Readme.md: one")
	second.want("README.md: two", "Readme.md: one")
	cloud.want(t, "README.md: two", "Readme.md: one")
}

// A cloud that does not answer is asked again the next time.
func TestCaseOnlyRenameWithoutAnAnswer(t *testing.T) {
	cloud := newMemBackend("dav")
	cloud.folds = true
	d := newCaseDevice(t, cloud, true)
	d.write("api.md", "one")
	d.sync()
	d.rename("api.md", "API.md")
	d.cloud = &silentBackend{memBackend: cloud}
	before := maps.Clone(d.state)
	if _, err := d.try(); err == nil {
		t.Error("the sync went on")
	}
	d.want("API.md: one")
	cloud.want(t, "api.md: one")
	if !maps.EqualFunc(before, d.state, slices.Equal) {
		t.Error("the state changed")
	}
	d.cloud = cloud
	d.sync()
	d.sync()
	d.want("API.md: one")
	cloud.want(t, "api.md: one")
}

type silentBackend struct{ *memBackend }

func (b *silentBackend) Get(prefix, rel string) ([]byte, RemoteObject, error) {
	return nil, RemoteObject{}, errors.New("HTTP 503")
}

// strictDAV answers 409 for a file in a folder that is not there, as some
// WebDAV servers do.
type strictDAV struct{ *memBackend }

func (b strictDAV) Get(prefix, rel string) ([]byte, RemoteObject, error) {
	folder := joinSlash(prefix, rel[:strings.LastIndex(rel, "/")+1])
	for key := range b.objects {
		if strings.HasPrefix(key, folder) {
			return b.memBackend.Get(prefix, rel)
		}
	}
	return nil, RemoteObject{}, davStatusError("GET", httpResponse{Status: http.StatusConflict})
}

func TestCaseOnlyRenameOfAFolderOnAStrictServer(t *testing.T) {
	cloud := strictDAV{newMemBackend("dav")}
	d := newCaseDevice(t, cloud, true)
	d.write("Work/plan.md", "one")
	d.sync()
	d.rename("Work/plan.md", "work/plan.md")
	d.write("other.md", "new")
	for range 3 {
		d.sync()
		d.want("other.md: new", "work/plan.md: one")
		cloud.want(t, "other.md: new", "work/plan.md: one")
	}
}

// beforeDelete does something else first when the cloud is told to delete a
// file, once. When that is an error, the file stays.
type beforeDelete struct {
	*memBackend
	then func() error
}

func (b *beforeDelete) Delete(prefix, rel string) error {
	if then := b.then; then != nil {
		b.then = nil
		if err := then(); err != nil {
			return err
		}
	}
	return b.memBackend.Delete(prefix, rel)
}

// A picture is there under both names until the old one is deleted. A device
// that takes them for one file must not delete it.
func TestCaseOnlyRenameOfAPictureInTwoSteps(t *testing.T) {
	for _, name := range []string{"the first device is cut off", "the second device syncs in between"} {
		t.Run(name, func(t *testing.T) {
			cloud := &beforeDelete{memBackend: newMemBackend("s3")}
			first, second := newCaseDevice(t, cloud, true), newCaseDevice(t, cloud, true)
			first.write("assets/logo.png", "picture")
			first.sync()
			second.sync()
			first.rename("assets/logo.png", "assets/Logo.png")
			cloud.then = func() error { return errors.New("HTTP 503") }
			if name == "the second device syncs in between" {
				cloud.then = func() error {
					second.sync()
					setNativeHostBridge(first.handleFrame)
					return nil
				}
			}
			_, _ = first.try()
			for range 3 {
				second.sync()
				first.sync()
			}
			first.want("assets/Logo.png: picture")
			if got := second.has(); len(got) != 1 || !strings.EqualFold(got[0], "assets/Logo.png: picture") || len(second.trashed) > 0 {
				t.Errorf("the second device has %q, in the trash %q", got, second.trashed)
			}
			cloud.want(t, "assets/Logo.png: picture")
		})
	}
}
