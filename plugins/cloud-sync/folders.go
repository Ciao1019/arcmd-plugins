package main

import (
	"encoding/json"
	"errors"
	"fmt"
)

// A space's display name seeds its first folder. Later renames must keep the
// same file baseline, even after switching back from another storage target.
func autoFolderKey(backend RemoteBackend, id string) string {
	target := backend.TargetID("")
	// A WebDAV URL can expose a different home directory to each account.
	if dav, ok := backend.(*webdavClient); ok {
		target += "\x00" + dav.username
	}
	return "auto_folder_" + sha256HexBytes([]byte(id+"\x00"+target)) + ".txt"
}

func spaceMetaKey(backend RemoteBackend, id, folder string) string {
	return "space_meta_" + sha256HexBytes([]byte(id+"\x00"+backend.TargetID(folder))) + ".json"
}

type folderPlan struct {
	prefixes map[string]string
	problems map[string]error
	remember map[string]bool
}

// Older releases already recorded the last published metadata locally. Only
// recover an automatic mapping with local evidence for this exact destination.
// An index returned by a server must never redirect a local space on its own.
func previousAutoFolder(backend RemoteBackend, id, indexed string) (string, bool, error) {
	raw, err := sdkGetState(autoFolderKey(backend, id))
	if err != nil {
		return "", false, err
	}
	if len(raw) > 0 {
		if cleanRemoteFolder(string(raw)) == "" {
			return "", false, errors.New("本地同步目录记录无效，请手动关联远端空间")
		}
		return string(raw), true, nil
	}
	if indexed == "" {
		return "", false, nil
	}
	raw, err = sdkGetState(spaceMetaKey(backend, id, indexed))
	if err != nil || len(raw) == 0 {
		return "", false, err
	}
	var prev remoteSpaceEntry
	if err := json.Unmarshal(raw, &prev); err != nil {
		return "", false, err
	}
	name := sanitizeSpaceFolder(prev.Name)
	if prev.RemoteID != id || prev.Folder != indexed || (indexed != name && indexed != name+"-"+id[:min(6, len(id))]) {
		return "", false, nil
	}
	return indexed, false, nil
}

// An empty value marks a space with more than one historical copy. Keep
// the ambiguity independent of map iteration or listing order.
type indexedFolders map[string]string

func (byID indexedFolders) add(id, folder string) {
	if id == "" || cleanRemoteFolder(folder) == "" {
		return
	}
	if previous, ok := byID[id]; ok && previous != folder {
		byID[id] = ""
		return
	}
	byID[id] = folder
}

func planSpaceFolders(backend RemoteBackend, spaces []spaceInfo, bindings map[string]spaceBinding, idx remoteSpacesIndex) folderPlan {
	plan := folderPlan{problems: map[string]error{}, remember: map[string]bool{}}
	indexed := indexedFolders{}
	for folder, entry := range idx.Spaces {
		indexed.add(entry.RemoteID, folder)
	}
	reserved := map[string]spaceBinding{}
	for _, sp := range spaces {
		if b := bindings[sp.ID]; b.RemoteFolder != "" {
			reserved[sp.ID] = b
			continue
		}
		if folder, known := indexed[sp.ID]; known && folder == "" {
			plan.problems[sp.ID] = errors.New("云端有多个同一空间的目录，请在同步设置中手动关联要使用的目录")
			continue
		}
		folder, saved, err := previousAutoFolder(backend, sp.ID, indexed[sp.ID])
		if err != nil {
			plan.problems[sp.ID] = err
			continue
		}
		if folder != "" {
			reserved[sp.ID] = spaceBinding{RemoteFolder: folder}
		}
		plan.remember[sp.ID] = !saved
	}
	plan.prefixes = spacePrefixesWithBindings(spaces, reserved)
	owners := map[string]string{}
	for _, sp := range spaces {
		folder := plan.prefixes[sp.ID]
		if plan.problems[sp.ID] != nil {
			continue
		}
		if cleanRemoteFolder(folder) == "" {
			plan.problems[sp.ID] = errors.New("此空间名无法用于云端目录，请重命名或手动关联远端空间")
			continue
		}
		if existing := indexed[sp.ID]; bindings[sp.ID].RemoteFolder == "" && existing != "" && folder != existing {
			plan.problems[sp.ID] = errors.New("本机与云端的空间目录不一致，请手动关联远端空间")
			continue
		}
		if other := owners[folder]; other != "" {
			err := fmt.Errorf("多个本机空间指向云端目录「%s」，请检查同步设置", folder)
			plan.problems[sp.ID], plan.problems[other] = err, err
		}
		owners[folder] = sp.ID
	}
	return plan
}

// Tell the desktop which automatically mapped folders are already in use.
// Keep this local information separate from the shared space index.
func discoveryData(backend RemoteBackend, cfg map[string]any, items []remoteSpaceEntry) map[string]any {
	folders := map[string]string{}
	indexed := indexedFolders{}
	for _, item := range items {
		indexed.add(item.RemoteID, item.Folder)
	}
	for _, id := range strSliceCfg(cfg, "spaces") {
		if folder, known := indexed[id]; known && folder == "" {
			continue
		}
		folder, _, err := previousAutoFolder(backend, id, indexed[id])
		if err == nil && folder != "" {
			folders[id] = folder
		}
	}
	return map[string]any{"remoteSpaces": items, "exactRemoteFolderNames": true, "automaticSpaceFolders": folders}
}
