package main

import (
	"errors"
	"net/http"
	"strings"
)

// Windows and macOS take API.md for the file api.md, and so does a WebDAV
// server that keeps its files there. Read as two files, a rename of that kind
// ends with the only one being deleted.

// sameFiles are the names in base, local and remote that differ only in case.
type sameFiles struct {
	local, remote, base []string
}

// followCase has a file go by its local name in all three, as far as one of
// both sides takes the names for the same file. The backend it returns finds
// the file under the name it has there.
func followCase(backend RemoteBackend, sp spaceInfo, prefix string, local map[string]spaceFileEntry, remote map[string]RemoteObject, buf *syncStateBuffer) (RemoteBackend, error) {
	files := map[string]*sameFiles{}
	of := func(rel string) *sameFiles {
		key := strings.ToLower(rel)
		if files[key] == nil {
			files[key] = &sameFiles{}
		}
		return files[key]
	}
	for rel := range local {
		of(rel).local = append(of(rel).local, rel)
	}
	for rel := range remote {
		of(rel).remote = append(of(rel).remote, rel)
	}
	base := buf.baseline.Files
	for rel := range base {
		of(rel).base = append(of(rel).base, rel)
	}

	var probe *sameFiles // the smallest one
	for key, f := range files {
		switch {
		case len(f.local) == 0 && len(f.remote) == 1 && len(f.base) == 1:
			// Deleted here, where it may have had another name than there.
		case len(f.local) != 1 || len(f.remote) != 1:
			delete(files, key)
			if len(f.local) == 1 {
				leaveHalfRenamed(backend, sp, prefix, f, remote, base)
			}
		case f.local[0] != f.remote[0] && (probe == nil || remote[f.remote[0]].Size < remote[probe.remote[0]].Size):
			probe = f
		}
	}
	oneHere, oneThere := false, false
	if probe != nil {
		_, _, err := sdkReadFile(sp.ID, probe.remote[0])
		var he *hostError
		oneHere = !errors.As(err, &he) || he.Code != "not_found"
	}
	asked := false
	there := func() (bool, error) {
		if !asked {
			_, _, err := backend.Get(prefix, probe.local[0])
			// Some servers answer so when the folder is not there.
			var de *davError
			gone := errors.Is(err, errRemoteNotFound) || errors.As(err, &de) && de.status == http.StatusConflict
			if err != nil && !gone {
				return false, err
			}
			asked, oneThere = true, err == nil
		}
		return oneThere, nil
	}

	names := map[string]string{}
	call := func(here, away string) {
		if here != away {
			names[here] = away
			remote[here] = remote[away]
			delete(remote, away)
		}
	}
	for _, f := range files {
		if len(f.local) == 0 {
			call(f.base[0], f.remote[0])
			continue
		}
		here, away := f.local[0], f.remote[0]
		if here != away {
			prev, known := base[away]
			if renamed := known && !remoteChanged(remote[away], prev); renamed || !oneHere {
				// The cloud can take the new name, or this device keep both.
				if one, err := there(); err != nil {
					return nil, err
				} else if !one {
					continue
				}
			}
			call(here, away)
		}
		if _, known := base[here]; known || len(f.base) != 1 {
			continue
		}
		was := f.base[0]
		text, err := buf.loadBase(sp.ID, was)
		if err != nil {
			return nil, err
		}
		if text != "" {
			if err := sdkSetState(baseTextKey(sp.ID, here), []byte(text)); err != nil {
				return nil, err
			}
		}
		base[here] = base[was]
		delete(base, was)
		buf.deleteBase(sp.ID, was)
		buf.removeConflict(sp.ID, was)
	}
	if len(names) == 0 {
		return backend, nil
	}
	return namedBackend{backend, names}, nil
}

// leaveHalfRenamed leaves alone what another device has uploaded under a new
// name when it has not deleted the old one yet, or was interrupted. This device
// takes both for the same file, and follows once the old name is gone.
func leaveHalfRenamed(backend RemoteBackend, sp spaceInfo, prefix string, f *sameFiles, remote map[string]RemoteObject, base map[string]baselineEntry) {
	here := f.local[0]
	was, known := base[here]
	if _, there := remote[here]; !known || !there {
		return
	}
	for _, rel := range f.remote {
		if _, known := base[rel]; known || rel == here || remote[rel].Size != was.RemoteSize {
			continue
		}
		if _, _, err := sdkReadFile(sp.ID, rel); err != nil {
			continue // two files here, too
		}
		if data, _, err := backend.Get(prefix, rel); err == nil && sha256HexBytes(data) == was.LocalSHA256 {
			delete(remote, rel)
		}
	}
}

// namedBackend is a backend with files that go by another name there.
type namedBackend struct {
	RemoteBackend
	names map[string]string
}

func (b namedBackend) at(rel string) string {
	if name, ok := b.names[rel]; ok {
		return name
	}
	return rel
}

func (b namedBackend) Get(prefix, rel string) ([]byte, RemoteObject, error) {
	return b.RemoteBackend.Get(prefix, b.at(rel))
}

func (b namedBackend) Put(prefix, rel string, data []byte) (RemoteObject, error) {
	return b.RemoteBackend.Put(prefix, b.at(rel), data)
}

func (b namedBackend) Delete(prefix, rel string) error {
	return b.RemoteBackend.Delete(prefix, b.at(rel))
}

func (b namedBackend) GetBatch(prefix string, rels []string) ([]RemoteGetResult, error) {
	named := make([]string, len(rels))
	for i, rel := range rels {
		named[i] = b.at(rel)
	}
	return batchGet(b.RemoteBackend, prefix, named)
}

func (b namedBackend) PutBatch(prefix string, items []RemotePutItem) ([]RemotePutResult, error) {
	named := make([]RemotePutItem, len(items))
	for i, it := range items {
		named[i] = RemotePutItem{Rel: b.at(it.Rel), Data: it.Data}
	}
	return batchPut(b.RemoteBackend, prefix, named)
}
