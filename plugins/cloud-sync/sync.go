package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
)

const (
	historyStateKey             = "history.json"
	conflictsStateKey           = "conflicts.json"
	remoteSpacesIndexPath       = ".arcmd-sync/spaces.json"
	maxBaseSnapshotBytes        = 2 << 20
	maxSyncFileBytes      int64 = 60 << 20
	checkpointEveryOps          = 20
	syncBatchMaxCount           = 8
	syncBatchMaxBytes     int64 = 16 << 20
	stateBatchFlushBytes        = 8 << 20
	stateBatchFlushCount        = 64
)

type spaceBinding struct {
	RemoteFolder string `json:"remoteFolder"`
	RemoteID     string `json:"remoteId,omitempty"`
}

type remoteSpaceEntry struct {
	Folder          string          `json:"folder"`
	RemoteID        string          `json:"remoteId,omitempty"`
	Name            string          `json:"name"`
	Icon            string          `json:"icon,omitempty"`
	Symbol          string          `json:"symbol,omitempty"`
	Color           string          `json:"color,omitempty"`
	Theme           *spaceThemeInfo `json:"theme,omitempty"`
	AttachmentsDir  string          `json:"attachmentsDir,omitempty"`
	PerDocAssets    bool            `json:"perDocAssets,omitempty"`
	DocSubdirAssets bool            `json:"docSubdirAssets,omitempty"`
	AssetsDirName   string          `json:"assetsDirName,omitempty"`
	HasMeta         bool            `json:"hasMeta,omitempty"`
	UpdatedAt       string          `json:"updatedAt,omitempty"`
}

type remoteSpacesIndex struct {
	Version int                         `json:"version"`
	Spaces  map[string]remoteSpaceEntry `json:"spaces"`
}

type syncConflictItem struct {
	SpaceID          string `json:"spaceId"`
	SpaceName        string `json:"spaceName"`
	Path             string `json:"path"`
	ConflictCopyPath string `json:"conflictCopyPath,omitempty"`
	BaseText         string `json:"baseText"`
	LocalText        string `json:"localText"`
	RemoteText       string `json:"remoteText"`
	RemoteSize       int64  `json:"remoteSize,omitempty"`
	RemoteETag       string `json:"remoteEtag,omitempty"`
	RemoteModUnix    int64  `json:"remoteModUnix,omitempty"`
	CreatedUnix      int64  `json:"createdUnix"`
}

type syncBaseline struct {
	Version int                      `json:"version"`
	Target  string                   `json:"target,omitempty"`
	Files   map[string]baselineEntry `json:"files"`
}

type baselineEntry struct {
	LocalSize     int64  `json:"localSize"`
	LocalModNano  int64  `json:"localModNano"`
	LocalSHA256   string `json:"localSha256"`
	RemoteSize    int64  `json:"remoteSize"`
	RemoteETag    string `json:"remoteEtag,omitempty"`
	RemoteModUnix int64  `json:"remoteModUnix,omitempty"`
}

type syncStats struct {
	Uploaded      int `json:"uploaded"`
	Downloaded    int `json:"downloaded"`
	Merged        int `json:"merged"`
	DeletedLocal  int `json:"deletedLocal"`
	DeletedRemote int `json:"deletedRemote"`
	Conflicts     int `json:"conflicts"`
	Skipped       int `json:"skipped"`
	Oversized     int `json:"oversized"`
	Unchanged     int `json:"unchanged"`
	Remaining     int `json:"remaining"` // 时间预算用完时还没处理的文件数
}

type syncRecord struct {
	SyncedSpaceIDs []string `json:"-"`
	Time           string   `json:"time"`
	Provider       string   `json:"provider"`
	Trigger        string   `json:"trigger"`
	Spaces         []string `json:"spaces,omitempty"`
	Uploaded       int      `json:"uploaded"`
	Downloaded     int      `json:"downloaded"`
	Merged         int      `json:"merged"`
	DeletedLocal   int      `json:"deletedLocal"`
	DeletedRemote  int      `json:"deletedRemote"`
	Conflicts      int      `json:"conflicts"`
	Skipped        int      `json:"skipped"`
	Oversized      int      `json:"oversized,omitempty"`
	Remaining      int      `json:"remaining,omitempty"`
	PendingSpaces  int      `json:"pendingSpaces,omitempty"`
	DurationMS     int64    `json:"durationMs"`
	Error          string   `json:"error,omitempty"`
}

func backendFromConfig(cfg map[string]any) (RemoteBackend, error) {
	provider := strCfg(cfg, "provider")
	if provider == "" {
		provider = "s3"
	}
	allowInsecure := boolCfg(cfg, "allowInsecureHTTP")
	switch provider {
	case "s3":
		secret, err := sdkGetSecret("s3SecretKey")
		if err != nil {
			return nil, fmt.Errorf("读取 S3 Secret Key 失败: %w", err)
		}
		return newS3Client(
			strCfg(cfg, "s3Endpoint"),
			strCfg(cfg, "s3Region"),
			strCfg(cfg, "s3Bucket"),
			strCfg(cfg, "s3AccessKey"),
			secret,
			strCfg(cfg, "s3Prefix"),
			boolCfg(cfg, "s3PathStyle"),
			allowInsecure,
		)
	case "webdav":
		pass, err := sdkGetSecret("webdavPassword")
		if err != nil {
			return nil, fmt.Errorf("读取 WebDAV 密码失败: %w", err)
		}
		return newWebDAVClient(
			strCfg(cfg, "webdavURL"),
			strCfg(cfg, "webdavUsername"),
			pass,
			strCfg(cfg, "webdavRoot"),
			allowInsecure,
		)
	default:
		return nil, fmt.Errorf("不支持的同步方式: %s", provider)
	}
}

func runSync(cfg map[string]any, trigger string) (syncRecord, error) {
	return runSyncSpaces(cfg, trigger, nil)
}

func runSyncSpaces(cfg map[string]any, trigger string, onlySpaceIDs []string) (syncRecord, error) {
	start := time.Now()
	rec := syncRecord{
		SyncedSpaceIDs: []string{},
		Time:           start.Format(time.RFC3339),
		Provider:       strCfg(cfg, "provider"),
		Trigger:        trigger,
	}
	if rec.Provider == "" {
		rec.Provider = "s3"
	}

	syncDeadline = start.Add(syncTimeBudget)
	selectedIDs := strSliceCfg(cfg, "spaces")
	bindings := spaceBindingsCfg(cfg)
	if len(selectedIDs) == 0 && len(onlySpaceIDs) == 0 {
		err := errors.New("尚未勾选要同步的空间")
		rec.Error = err.Error()
		return rec, err
	}

	backend, err := backendFromConfig(cfg)
	if err != nil {
		rec.Error = err.Error()
		return rec, err
	}

	return syncSelectedSpaces(backend, selectedIDs, onlySpaceIDs, bindings, rec, start)
}

func syncSelectedSpaces(backend RemoteBackend, selectedIDs, onlySpaceIDs []string, bindings map[string]spaceBinding, rec syncRecord, start time.Time) (syncRecord, error) {
	allSpaces, err := sdkListSpaces()
	if err != nil {
		rec.Error = err.Error()
		return rec, err
	}
	selectedSet := make(map[string]bool, len(selectedIDs)+len(onlySpaceIDs))
	for _, id := range selectedIDs {
		selectedSet[id] = true
	}
	onlySet := make(map[string]bool, len(onlySpaceIDs))
	for _, id := range onlySpaceIDs {
		if id != "" {
			onlySet[id] = true
			if _, bound := bindings[id]; bound {
				selectedSet[id] = true
			}
		}
	}

	var allTargets []spaceInfo
	for _, sp := range allSpaces {
		if selectedSet[sp.ID] {
			allTargets = append(allTargets, sp)
		}
	}
	if len(allTargets) == 0 {
		err := errors.New("所选同步空间不存在或均为外部空间")
		rec.Error = err.Error()
		return rec, err
	}

	targets := allTargets
	if len(onlySet) > 0 {
		targets = nil
		for _, sp := range allTargets {
			if onlySet[sp.ID] {
				targets = append(targets, sp)
			}
		}
		if len(targets) == 0 {
			err := errors.New("指定的同步空间不存在或未启用")
			rec.Error = err.Error()
			return rec, err
		}
	}

	idx, _, err := loadRemoteSpacesIndex(backend)
	if err != nil {
		rec.Error = err.Error()
		return rec, err
	}
	plan := planSpaceFolders(backend, allTargets, bindings, idx)
	prefixes := plan.prefixes

	var firstErr error
	var syncedOK []spaceInfo
	for _, sp := range targets {
		if outOfTime() && rec.Uploaded+rec.Downloaded+rec.Merged+rec.DeletedLocal+rec.DeletedRemote > 0 {
			rec.PendingSpaces++
			continue
		}
		rec.Spaces = append(rec.Spaces, sp.Name)
		var st syncStats
		err := plan.problems[sp.ID]
		if err == nil && plan.remember[sp.ID] {
			// A failed transfer may already have uploaded some files. Reserve
			// the folder before the first write so a retry cannot fork them.
			err = sdkSetState(autoFolderKey(backend, sp.ID), []byte(prefixes[sp.ID]))
		}
		if err == nil {
			folder := prefixes[sp.ID]
			explicit := bindings[sp.ID].RemoteFolder != ""
			st, err = syncSpaceFiles(backend, sp, folder, explicit)
		}
		rec.Uploaded += st.Uploaded
		rec.Downloaded += st.Downloaded
		rec.Merged += st.Merged
		rec.DeletedLocal += st.DeletedLocal
		rec.DeletedRemote += st.DeletedRemote
		rec.Conflicts += st.Conflicts
		rec.Skipped += st.Skipped
		rec.Oversized += st.Oversized
		rec.Remaining += st.Remaining
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", sp.Name, err)
			}
		} else {
			syncedOK = append(syncedOK, sp)
			rec.SyncedSpaceIDs = append(rec.SyncedSpaceIDs, sp.ID)
		}
	}
	if len(syncedOK) > 0 {
		if err := publishRemoteSpacesIndex(backend, syncedOK, prefixes, bindings); err != nil {
			firstErr = errors.Join(firstErr, fmt.Errorf("发布远端空间索引失败: %w", err))
		}
	}
	rec.DurationMS = time.Since(start).Milliseconds()
	if firstErr != nil {
		rec.Error = firstErr.Error()
	}
	appendSyncHistory(rec)
	return rec, firstErr
}

func spacePrefixes(spaces []spaceInfo) map[string]string {
	return spacePrefixesWithBindings(spaces, nil)
}

func spacePrefixesWithBindings(spaces []spaceInfo, bindings map[string]spaceBinding) map[string]string {
	out := make(map[string]string, len(spaces))
	used := map[string]int{}
	unbound := make([]spaceInfo, 0, len(spaces))
	for _, sp := range spaces {
		if b, ok := bindings[sp.ID]; ok {
			if folder := cleanRemoteFolder(b.RemoteFolder); folder != "" {
				out[sp.ID] = folder
				used[folder]++
				continue
			}
		}
		unbound = append(unbound, sp)
	}

	counts := map[string]int{}
	clean := make(map[string]string, len(unbound))
	for _, sp := range unbound {
		name := sanitizeSpaceFolder(sp.Name)
		clean[sp.ID] = name
		counts[name]++
	}
	for _, sp := range unbound {
		name := clean[sp.ID]
		if counts[name] > 1 || used[name] > 0 {
			suffix := sp.ID
			if len(suffix) > 6 {
				suffix = suffix[:6]
			}
			name = name + "-" + suffix
		}
		out[sp.ID] = name
		used[name]++
	}
	return out
}

func cleanRemoteFolder(raw string) string {
	// A discovered folder is an existing remote key. Rewriting it could select a
	// different space, so only check that it is a single usable path segment.
	if raw == "" || strings.HasPrefix(raw, ".") || raw == "node_modules" ||
		strings.ContainsAny(raw, `/\`) || strings.IndexFunc(raw, unicode.IsControl) >= 0 {
		return ""
	}
	return raw
}

func spaceBindingsCfg(cfg map[string]any) map[string]spaceBinding {
	out := map[string]spaceBinding{}
	raw, ok := cfg["spaceBindings"]
	if !ok || raw == nil {
		return out
	}
	switch m := raw.(type) {
	case map[string]spaceBinding:
		for k, v := range m {
			if folder := cleanRemoteFolder(v.RemoteFolder); folder != "" {
				v.RemoteFolder = folder
				out[k] = v
			}
		}
	case map[string]any:
		for k, val := range m {
			switch item := val.(type) {
			case string:
				if folder := cleanRemoteFolder(item); folder != "" {
					out[k] = spaceBinding{RemoteFolder: folder}
				}
			case map[string]any:
				rf, _ := item["remoteFolder"].(string)
				rid, _ := item["remoteId"].(string)
				if folder := cleanRemoteFolder(rf); folder != "" {
					out[k] = spaceBinding{RemoteFolder: folder, RemoteID: strings.TrimSpace(rid)}
				}
			}
		}
	}
	return out
}

func loadRemoteSpacesIndex(backend RemoteBackend) (remoteSpacesIndex, *indexRevision, error) {
	data, meta, err := backend.Get("", remoteSpacesIndexPath)
	if errors.Is(err, errRemoteNotFound) {
		return remoteSpacesIndex{Version: 1, Spaces: map[string]remoteSpaceEntry{}}, nil, nil
	}
	if err != nil {
		return remoteSpacesIndex{}, nil, err
	}
	var idx remoteSpacesIndex
	if err := json.Unmarshal(data, &idx); err != nil {
		return remoteSpacesIndex{}, nil, fmt.Errorf("无法读取远端空间索引: %w", err)
	}
	if idx.Spaces == nil || idx.Version > 1 || idx.Version < 0 {
		return remoteSpacesIndex{}, nil, errors.New("不支持的远端空间索引格式")
	}
	idx.Version = 1
	return idx, &indexRevision{etag: meta.ETag, rawETag: meta.RawETag, contentHash: sha256HexBytes(data)}, nil
}

func listRemoteSpaces(backend RemoteBackend) ([]remoteSpaceEntry, error) {
	folders, err := backend.ListSpaces()
	if err != nil {
		return nil, err
	}
	idx, _, err := loadRemoteSpacesIndex(backend)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := make([]remoteSpaceEntry, 0, len(folders))
	for _, folder := range folders {
		if cleanRemoteFolder(folder) == "" || seen[folder] {
			continue
		}
		seen[folder] = true
		if entry, ok := idx.Spaces[folder]; ok {
			entry.Folder = folder
			if strings.TrimSpace(entry.Name) == "" {
				entry.Name = folder
			}
			entry.HasMeta = true
			out = append(out, entry)
			continue
		}
		out = append(out, remoteSpaceEntry{
			Folder:  folder,
			Name:    folder,
			HasMeta: false,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		li := strings.ToLower(out[i].Name)
		lj := strings.ToLower(out[j].Name)
		if li != lj {
			return li < lj
		}
		return out[i].Folder < out[j].Folder
	})
	return out, nil
}

type spaceIndexChange struct {
	key     string
	migrate bool
	base    *remoteSpaceEntry
	local   remoteSpaceEntry
}

func publishRemoteSpacesIndex(backend RemoteBackend, synced []spaceInfo, prefixes map[string]string, bindings map[string]spaceBinding) error {
	var changes []spaceIndexChange
	for _, sp := range synced {
		folder := prefixes[sp.ID]
		if folder == "" {
			continue
		}
		remoteID := bindings[sp.ID].RemoteID
		if remoteID == "" {
			remoteID = sp.ID
		}
		change := spaceIndexChange{
			key: spaceMetaKey(sp.ID, backend.TargetID(folder)),
			local: remoteSpaceEntry{
				Folder: folder, RemoteID: remoteID,
				Name: sp.Name, Icon: sp.Icon, Symbol: sp.Symbol, Color: sp.Color, Theme: sp.Theme,
				AttachmentsDir: sp.AttachmentsDir, PerDocAssets: sp.PerDocAssets,
				DocSubdirAssets: sp.DocSubdirAssets, AssetsDirName: sp.AssetsDirName,
			},
		}
		raw, legacy, err := readSpaceMeta(backend, sp.ID, folder)
		change.migrate = legacy
		if err != nil {
			return err
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &change.base); err != nil {
				return err
			}
		}
		changes = append(changes, change)
	}
	var lastErr error
	for range 4 {
		err := updateRemoteSpacesIndex(backend, changes)
		if errors.Is(err, errIndexChanged) {
			lastErr = err
			continue
		}
		if err != nil {
			return err
		}
		for _, ch := range changes {
			if !ch.migrate && ch.base != nil && reflect.DeepEqual(*ch.base, ch.local) {
				continue
			}
			raw, err := json.Marshal(ch.local)
			if err != nil {
				return err
			}
			if err := sdkSetState(ch.key, raw); err != nil {
				return err
			}
		}
		return nil
	}
	if lastErr != nil {
		return lastErr
	}
	return errIndexChanged
}

// A bound device may have a local alias or an older theme. Only publish
// fields changed on this device since its last successful sync to this target.
func (ch spaceIndexChange) merge(remote remoteSpaceEntry) remoteSpaceEntry {
	base, local := ch.base, ch.local
	if base != nil {
		if local.Name != base.Name {
			remote.Name = local.Name
		}
		if local.Icon != base.Icon || local.Symbol != base.Symbol {
			remote.Icon, remote.Symbol = local.Icon, local.Symbol
		}
		if local.Color != base.Color || !reflect.DeepEqual(local.Theme, base.Theme) {
			remote.Color, remote.Theme = local.Color, local.Theme
		}
		if local.AttachmentsDir != base.AttachmentsDir || local.PerDocAssets != base.PerDocAssets || local.DocSubdirAssets != base.DocSubdirAssets || local.AssetsDirName != base.AssetsDirName {
			remote.AttachmentsDir, remote.PerDocAssets = local.AttachmentsDir, local.PerDocAssets
			remote.DocSubdirAssets, remote.AssetsDirName = local.DocSubdirAssets, local.AssetsDirName
		}
	}
	if remote.RemoteID == "" {
		remote.RemoteID = local.RemoteID
	}
	remote.Folder = local.Folder
	return remote
}

func updateRemoteSpacesIndex(backend RemoteBackend, changes []spaceIndexChange) error {
	idx, previous, err := loadRemoteSpacesIndex(backend)
	if err != nil {
		return err
	}
	dirty := false
	nowStr := time.Now().UTC().Format(time.RFC3339)
	for _, change := range changes {
		folder := change.local.Folder
		next := change.local
		if prev, ok := idx.Spaces[folder]; ok {
			next = change.merge(prev)
			if reflect.DeepEqual(prev, next) {
				continue
			}
		}
		next.UpdatedAt = nowStr
		idx.Spaces[folder] = next
		dirty = true
	}
	if !dirty {
		return nil
	}
	raw, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return err
	}
	return backend.PutSpacesIndex(append(raw, '\n'), previous)
}

func sanitizeSpaceFolder(name string) string {
	name = strings.Map(func(r rune) rune {
		if r < 32 || strings.ContainsRune(`/\:*?"<>|`, r) {
			return '-'
		}
		return r
	}, strings.TrimSpace(name))
	name = strings.Trim(name, ". ")
	if name == "" {
		return "Space"
	}
	return name
}

func baselineKey(spaceID string) string {
	safe := strings.Map(func(r rune) rune {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, spaceID)
	return "baseline_" + safe + ".json"
}

func baseTextKey(spaceID, rel string) string {
	return "base_" + sha256HexBytes([]byte(spaceID + "\x00" + rel))[:32] + ".txt"
}

func isTextSyncFile(rel string) bool {
	low := strings.ToLower(rel)
	if strings.HasSuffix(low, ".db.md") {
		return false
	}
	switch strings.ToLower(path.Ext(low)) {
	case ".md", ".markdown", ".mdx", ".txt":
		return true
	}
	return false
}

type syncStateBuffer struct {
	baseline        syncBaseline
	pendingBases    map[string][]byte
	pendingDeletes  map[string]bool
	pendingBytes    int
	conflicts       []syncConflictItem
	conflictsLoaded bool
	conflictsDirty  bool
	err             error
}

func newSyncStateBuffer(base syncBaseline) *syncStateBuffer {
	return &syncStateBuffer{baseline: base, pendingBases: map[string][]byte{}, pendingDeletes: map[string]bool{}}
}

func (b *syncStateBuffer) saveBase(spaceID, rel string, data []byte) {
	if !isTextSyncFile(rel) || len(data) > maxBaseSnapshotBytes {
		return
	}
	key := baseTextKey(spaceID, rel)
	delete(b.pendingDeletes, key)
	b.pendingBytes -= len(b.pendingBases[key])
	b.pendingBases[key] = append([]byte(nil), data...)
	b.pendingBytes += len(data)
}

func (b *syncStateBuffer) loadBase(spaceID, rel string) (string, error) {
	entry, ok := b.baseline.Files[rel]
	if !ok || entry.LocalSHA256 == "" {
		return "", nil
	}
	data, err := sdkGetState(baseTextKey(spaceID, rel))
	if err != nil {
		return "", err
	}
	// An interrupted write can leave this snapshot newer than the durable
	// baseline. Only that baseline's exact content is a shared ancestor.
	if sha256HexBytes(data) != entry.LocalSHA256 {
		return "", nil
	}
	return string(data), nil
}

func (b *syncStateBuffer) deleteBase(spaceID, rel string) {
	if !isTextSyncFile(rel) {
		return
	}
	key := baseTextKey(spaceID, rel)
	b.pendingBytes -= len(b.pendingBases[key])
	delete(b.pendingBases, key)
	b.pendingDeletes[key] = true
}

func (b *syncStateBuffer) flushBases() error {
	if err := sdkSetStateBatch(b.pendingBases); err != nil {
		return err
	}
	clear(b.pendingBases)
	b.pendingBytes = 0
	for key := range b.pendingDeletes {
		if err := sdkDeleteState(key); err != nil {
			return err
		}
		delete(b.pendingDeletes, key)
	}
	return nil
}

func (b *syncStateBuffer) ensureConflicts() {
	if b.conflictsLoaded {
		return
	}
	b.conflictsLoaded = true
	b.conflicts, b.err = readConflictItems()
}

func (b *syncStateBuffer) removeConflict(spaceID, rel string) {
	b.ensureConflicts()
	if b.err != nil || len(b.conflicts) == 0 {
		return
	}
	kept := make([]syncConflictItem, 0, len(b.conflicts))
	for _, existing := range b.conflicts {
		if existing.SpaceID == spaceID && existing.Path == rel {
			continue
		}
		kept = append(kept, existing)
	}
	if len(kept) != len(b.conflicts) {
		b.conflicts = kept
		b.conflictsDirty = true
	}
}

func (b *syncStateBuffer) recordConflict(item syncConflictItem) {
	b.ensureConflicts()
	if b.err != nil {
		return
	}
	filtered := make([]syncConflictItem, 0, len(b.conflicts)+1)
	filtered = append(filtered, item)
	for _, existing := range b.conflicts {
		if existing.SpaceID == item.SpaceID && existing.Path == item.Path {
			continue
		}
		filtered = append(filtered, existing)
	}
	if len(filtered) > 50 {
		filtered = filtered[:50]
	}
	b.conflicts = filtered
	b.conflictsDirty = true
}

func (b *syncStateBuffer) flushAll() error {
	if b.err != nil {
		return b.err
	}
	if err := b.flushBases(); err != nil {
		return err
	}
	if !b.conflictsDirty {
		return nil
	}
	if len(b.conflicts) == 0 {
		if err := sdkDeleteState(conflictsStateKey); err != nil {
			return err
		}
	} else {
		data, err := json.Marshal(b.conflicts)
		if err != nil {
			return err
		}
		if err := sdkSetState(conflictsStateKey, data); err != nil {
			return err
		}
	}
	b.conflictsDirty = false
	return nil
}

func readConflictItems() ([]syncConflictItem, error) {
	raw, err := sdkGetState(conflictsStateKey)
	if err != nil || len(raw) == 0 {
		return nil, err
	}
	var items []syncConflictItem
	err = json.Unmarshal(raw, &items)
	return items, err
}

func readBaseline(spaceID string) (syncBaseline, error) {
	raw, err := sdkGetState(baselineKey(spaceID))
	if err != nil {
		return syncBaseline{}, err
	}
	if len(raw) == 0 {
		return syncBaseline{Version: 1, Files: map[string]baselineEntry{}}, nil
	}
	var b syncBaseline
	if err := json.Unmarshal(raw, &b); err != nil {
		return syncBaseline{}, err
	}
	if b.Files == nil {
		return syncBaseline{}, errors.New("invalid sync baseline: missing files")
	}
	return b, nil
}

func saveBaseline(spaceID string, b syncBaseline) error {
	b.Version = 1
	if b.Files == nil {
		b.Files = map[string]baselineEntry{}
	}
	data, err := json.Marshal(b)
	if err != nil {
		return err
	}
	return sdkSetState(baselineKey(spaceID), data)
}

func syncSpaceFiles(backend RemoteBackend, sp spaceInfo, prefix string, explicit bool) (syncStats, error) {
	var stats syncStats
	localList, err := sdkListFiles(sp.ID)
	if err != nil {
		return stats, err
	}
	remoteList, err := backend.List(prefix)
	if err != nil {
		return stats, err
	}
	targetID := backend.TargetID(prefix)
	base, err := readBaseline(sp.ID)
	if err != nil {
		return stats, err
	}
	// Preserve the previous baseline on upgrade. Once written with the
	// account-specific target, another account starts with a fresh baseline.
	dav, isDAV := backend.(*webdavClient)
	legacyDAV := isDAV && base.Target == dav.legacyTargetID(prefix)
	if !legacyDAV && base.Target != "" && targetID != "" && base.Target != targetID {
		// The selected remote target changed (explicit binding, prefix, bucket or provider).
		// reset baseline so untouched local files are not treated as remotely deleted.
		base = syncBaseline{Version: 1, Target: targetID, Files: map[string]baselineEntry{}}
	}
	next := syncBaseline{
		Version: 1,
		Target:  targetID,
		Files:   make(map[string]baselineEntry, len(localList)+len(remoteList)),
	}

	localMap := make(map[string]spaceFileEntry, len(localList))
	for _, f := range localList {
		localMap[f.Path] = f
	}
	remoteMap := make(map[string]RemoteObject, len(remoteList))
	for _, r := range remoteList {
		if !isSafeSyncPathIn(r.Path, sp.AttachmentsDir, sp.AssetsDirName) {
			if _, ok := localMap[r.Path]; ok && isBasicSafePath(r.Path) {
				remoteMap[r.Path] = r
				continue
			}
			if _, ok := base.Files[r.Path]; ok && isBasicSafePath(r.Path) {
				remoteMap[r.Path] = r
			}
			continue
		}
		remoteMap[r.Path] = r
	}

	stateBuf := newSyncStateBuffer(base)
	if backend, err = followCase(backend, sp, prefix, localMap, remoteMap, stateBuf); err != nil {
		return stats, err
	}

	// A renamed remote folder can leave hidden files or unrelated objects
	// behind. Check for previously synced paths before applying deletions.
	if !explicit && (legacyDAV || prefix != sanitizeSpaceFolder(sp.Name)) && missingRetainedFiles(base.Files, localMap, remoteMap) {
		return stats, fmt.Errorf("原云端目录「%s」中找不到上次同步的文件，请检查后手动关联远端空间", prefix)
	}

	pathSet := make(map[string]bool, len(localMap)+len(remoteMap)+len(base.Files))
	for p := range localMap {
		pathSet[p] = true
	}
	for p := range remoteMap {
		pathSet[p] = true
	}
	for p := range base.Files {
		pathSet[p] = true
	}
	paths := make([]string, 0, len(pathSet))
	for p := range pathSet {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	type preparedPut struct {
		data []byte
		meta spaceFileMeta
		res  RemotePutResult
	}
	prefetchedGet := map[string]RemoteGetResult{}
	prefetchedPut := map[string]preparedPut{}

	prefetchGets := func(startIdx int) {
		var rels []string
		var totalBytes int64
		for j := startIdx; j < len(paths) && len(rels) < syncBatchMaxCount; j++ {
			rRel := paths[j]
			if _, ok := prefetchedGet[rRel]; ok {
				continue
			}
			rLoc, rHasLoc := localMap[rRel]
			rRem, rHasRem := remoteMap[rRel]
			rPrev, rHasBase := base.Files[rRel]
			if !rHasRem || rRem.Size > maxSyncFileBytes {
				continue
			}
			eligible := (!rHasBase && !rHasLoc) ||
				(rHasBase && rHasLoc && !rLoc.Dirty && rLoc.Size == rPrev.LocalSize && rLoc.ModTimeUnixNano == rPrev.LocalModNano && remoteChanged(rRem, rPrev))
			if !eligible {
				continue
			}
			if len(rels) > 0 && totalBytes+rRem.Size > syncBatchMaxBytes {
				break
			}
			rels = append(rels, rRel)
			totalBytes += rRem.Size
			if totalBytes >= syncBatchMaxBytes {
				break
			}
		}
		if len(rels) <= 1 {
			return
		}
		res, berr := batchGet(backend, prefix, rels)
		if berr != nil {
			return
		}
		for i, rRel := range rels {
			if i < len(res) {
				prefetchedGet[rRel] = res[i]
			}
		}
	}

	// GET and PROPFIND may provide different sets of validators. Keep the
	// listing's validators when the downloaded representation lacks them.
	getRemote := func(rel string) ([]byte, RemoteObject, error) {
		pg, ok := prefetchedGet[rel]
		if ok {
			delete(prefetchedGet, rel)
		} else {
			pg.Data, pg.Meta, pg.Err = backend.Get(prefix, rel)
		}
		listed := remoteMap[rel]
		if pg.Meta.ETag == "" || isWeakETag(pg.Meta.ETag) && listed.ETag != "" {
			pg.Meta.ETag = listed.ETag
		}
		if pg.Meta.ModTimeUnix == 0 {
			pg.Meta.ModTimeUnix = listed.ModTimeUnix
		}
		return pg.Data, pg.Meta, pg.Err
	}

	prefetchPuts := func(startIdx int) {
		var items []RemotePutItem
		metas := make([]spaceFileMeta, 0, syncBatchMaxCount)
		var totalBytes int64
		for j := startIdx; j < len(paths) && len(items) < syncBatchMaxCount; j++ {
			pRel := paths[j]
			if _, ok := prefetchedPut[pRel]; ok {
				continue
			}
			pLoc, pHasLoc := localMap[pRel]
			_, pHasRem := remoteMap[pRel]
			_, pHasBase := base.Files[pRel]
			if pHasBase || !pHasLoc || pHasRem || pLoc.Dirty || pLoc.Size > maxSyncFileBytes {
				continue
			}
			if len(items) > 0 && totalBytes+pLoc.Size > syncBatchMaxBytes {
				break
			}
			data, meta, rerr := sdkReadFile(sp.ID, pRel)
			if rerr != nil || meta.Dirty {
				continue
			}
			items = append(items, RemotePutItem{Rel: pRel, Data: data})
			metas = append(metas, meta)
			totalBytes += int64(len(data))
			if totalBytes >= syncBatchMaxBytes {
				break
			}
		}
		if len(items) <= 1 {
			return
		}
		res, berr := batchPut(backend, prefix, items)
		if berr != nil {
			return
		}
		for i, it := range items {
			if i < len(res) {
				prefetchedPut[it.Rel] = preparedPut{data: it.Data, meta: metas[i], res: res[i]}
			}
		}
	}

	var firstErr error
	keepErr := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	opsSinceCheckpoint := 0
	var pending []string // 时间用完时还没轮到的路径
	worked := 0
	for idx, rel := range paths {
		if needsWork(rel, localMap, remoteMap, base.Files) {
			// 至少做完一项才收尾，否则列目录太慢时会永远没有进展
			if worked > 0 && outOfTime() {
				pending = paths[idx:]
				stats.Remaining = countNeedingWork(pending, localMap, remoteMap, base.Files)
				break
			}
			worked++
		}
		if stateBuf.err != nil {
			return stats, stateBuf.err
		}
		if len(stateBuf.pendingBases)+len(stateBuf.pendingDeletes) >= stateBatchFlushCount || stateBuf.pendingBytes >= stateBatchFlushBytes {
			if err := stateBuf.flushBases(); err != nil {
				return stats, err
			}
		}
		loc, hasLoc := localMap[rel]
		rem, hasRem := remoteMap[rel]
		prev, hasBase := base.Files[rel]

		keepOldBase := func() {
			if hasBase {
				next.Files[rel] = prev
			}
		}

		if (hasLoc && loc.Size > maxSyncFileBytes) || (hasRem && rem.Size > maxSyncFileBytes) {
			keepOldBase()
			stats.Oversized++
			continue
		}

		beforeOps := stats.Uploaded + stats.Downloaded + stats.Merged + stats.DeletedLocal + stats.DeletedRemote + stats.Conflicts
		applyConflictResult := func(cf conflictResult, localMeta spaceFileMeta) bool {
			if cf.AutoMerged {
				next.Files[rel] = cf.MergedEntry
				stats.Merged++
				return true
			}
			if cf.MergedPendingUpload {
				next.Files[rel] = cf.PendingEntry
				return true
			}
			if cf.SkippedDirty {
				keepOldBase()
				stats.Skipped++
				return true
			}
			if cf.BinaryCopyPath != "" {
				next.Files[cf.BinaryCopyPath] = cf.BinaryCopyEntry
			}
			if cf.BinaryMainUploaded {
				next.Files[rel] = makeBaseline(localMeta, cf.BinaryMainRemote)
			} else {
				keepOldBase()
			}
			stats.Conflicts++
			return true
		}

		switch {
		case !hasBase && hasLoc && !hasRem:
			// Case A: new local file -> upload.
			if loc.Dirty {
				stats.Skipped++
				continue
			}
			if pp, ok := prefetchedPut[rel]; ok {
				delete(prefetchedPut, rel)
				if pp.res.Err != nil {
					keepErr(pp.res.Err)
					continue
				}
				next.Files[rel] = makeBaseline(pp.meta, pp.res.Meta)
				stateBuf.saveBase(sp.ID, rel, pp.data)
				stats.Uploaded++
				goto maybeCheckpoint
			}
			prefetchPuts(idx)
			if pp, ok := prefetchedPut[rel]; ok {
				delete(prefetchedPut, rel)
				if pp.res.Err != nil {
					keepErr(pp.res.Err)
					continue
				}
				next.Files[rel] = makeBaseline(pp.meta, pp.res.Meta)
				stateBuf.saveBase(sp.ID, rel, pp.data)
				stats.Uploaded++
				goto maybeCheckpoint
			}
			data, meta, err := sdkReadFile(sp.ID, rel)
			if err != nil {
				keepErr(err)
				continue
			}
			rMeta, err := backend.Put(prefix, rel, data)
			if err != nil {
				keepErr(err)
				continue
			}
			next.Files[rel] = makeBaseline(meta, rMeta)
			stateBuf.saveBase(sp.ID, rel, data)
			stats.Uploaded++

		case !hasBase && !hasLoc && hasRem:
			// Case B: new remote file -> download.
			if _, ok := prefetchedGet[rel]; !ok {
				prefetchGets(idx)
			}
			data, rMeta, err := getRemote(rel)
			if err != nil {
				keepErr(err)
				continue
			}
			modNano := time.Unix(rMeta.ModTimeUnix, 0).UnixNano()
			if rMeta.ModTimeUnix <= 0 {
				modNano = 0
			}
			lMeta, err := sdkWriteFile(sp.ID, rel, data, "", modNano)
			if err != nil {
				var he *hostError
				if errors.As(err, &he) && (he.Code == "conflict" || he.Code == "dirty") {
					curData, curMeta, rerr := sdkReadFile(sp.ID, rel)
					if rerr != nil {
						keepErr(rerr)
						continue
					}
					isDirty := he.Code == "dirty" || curMeta.Dirty
					cf, cerr := mergeOrStageConflict(stateBuf, backend, sp, prefix, rel, rMeta, data, curData, curMeta.SHA256, isDirty)
					if cf.BinaryCopyPath != "" && cerr != nil {
						next.Files[cf.BinaryCopyPath] = cf.BinaryCopyEntry
					}
					if cerr != nil {
						if cf.MergedPendingUpload {
							next.Files[rel] = cf.PendingEntry
						}
						keepErr(cerr)
					} else {
						applyConflictResult(cf, curMeta)
					}
					goto maybeCheckpoint
				}
				keepErr(err)
				continue
			}
			stateBuf.removeConflict(sp.ID, rel)
			next.Files[rel] = makeBaseline(lMeta, rMeta)
			stateBuf.saveBase(sp.ID, rel, data)
			stats.Downloaded++

		case !hasBase && hasLoc && hasRem:
			// Case C: both exist without baseline.
			rData, rMeta, err := getRemote(rel)
			if err != nil {
				keepErr(err)
				continue
			}
			lData, lMeta, rerr := sdkReadFile(sp.ID, rel)
			if rerr != nil {
				keepErr(rerr)
				continue
			}
			if !loc.Dirty && lMeta.SHA256 == sha256HexBytes(rData) {
				stateBuf.removeConflict(sp.ID, rel)
				next.Files[rel] = makeBaseline(lMeta, rMeta)
				stateBuf.saveBase(sp.ID, rel, lData)
				stats.Unchanged++
				continue
			}
			cf, err := mergeOrStageConflict(stateBuf, backend, sp, prefix, rel, rMeta, rData, lData, lMeta.SHA256, loc.Dirty)
			if cf.BinaryCopyPath != "" && err != nil {
				next.Files[cf.BinaryCopyPath] = cf.BinaryCopyEntry
			}
			if err != nil {
				if cf.MergedPendingUpload {
					next.Files[rel] = cf.PendingEntry
				}
				keepErr(err)
				goto maybeCheckpoint
			}
			applyConflictResult(cf, lMeta)

		case hasBase && hasLoc && hasRem:
			// Case D: tracked on both sides.
			remChanged := remoteChanged(rem, prev)
			locChanged := loc.Dirty || loc.Size != prev.LocalSize || loc.ModTimeUnixNano != prev.LocalModNano
			var lData []byte
			var lMeta spaceFileMeta
			if locChanged && !loc.Dirty {
				var rerr error
				lData, lMeta, rerr = sdkReadFile(sp.ID, rel)
				if rerr != nil {
					keepOldBase()
					keepErr(rerr)
					continue
				}
				if lMeta.SHA256 == prev.LocalSHA256 {
					locChanged = false
					// Refresh local stat cache in baseline if mtime moved without content change.
					prev.LocalSize = lMeta.Size
					prev.LocalModNano = lMeta.ModTimeUnixNano
				}
			}

			switch {
			case !locChanged && !remChanged:
				next.Files[rel] = prev
				stats.Unchanged++

			case locChanged && !remChanged:
				if loc.Dirty {
					keepOldBase()
					stats.Skipped++
					continue
				}
				rMeta, err := backend.Put(prefix, rel, lData)
				if err != nil {
					keepOldBase()
					keepErr(err)
					continue
				}
				stateBuf.removeConflict(sp.ID, rel)
				next.Files[rel] = makeBaseline(lMeta, rMeta)
				stateBuf.saveBase(sp.ID, rel, lData)
				stats.Uploaded++

			case !locChanged && remChanged:
				if _, ok := prefetchedGet[rel]; !ok {
					prefetchGets(idx)
				}
				rData, rMeta, err := getRemote(rel)
				if err != nil {
					keepOldBase()
					keepErr(err)
					continue
				}
				if sha256HexBytes(rData) == prev.LocalSHA256 {
					stateBuf.removeConflict(sp.ID, rel)
					next.Files[rel] = makeBaseline(spaceFileMeta{
						Path:            rel,
						Size:            prev.LocalSize,
						ModTimeUnixNano: prev.LocalModNano,
						SHA256:          prev.LocalSHA256,
					}, rMeta)
					stateBuf.saveBase(sp.ID, rel, rData)
					stats.Unchanged++
					continue
				}
				modNano := time.Unix(rMeta.ModTimeUnix, 0).UnixNano()
				if rMeta.ModTimeUnix <= 0 {
					modNano = 0
				}
				written, err := sdkWriteFile(sp.ID, rel, rData, prev.LocalSHA256, modNano)
				if err != nil {
					var he *hostError
					if errors.As(err, &he) && (he.Code == "conflict" || he.Code == "dirty") {
						curData, curMeta, rerr := sdkReadFile(sp.ID, rel)
						if rerr != nil {
							keepOldBase()
							keepErr(rerr)
							continue
						}
						isDirty := he.Code == "dirty" || curMeta.Dirty
						cf, cerr := mergeOrStageConflict(stateBuf, backend, sp, prefix, rel, rMeta, rData, curData, curMeta.SHA256, isDirty)
						if cf.BinaryCopyPath != "" && cerr != nil {
							next.Files[cf.BinaryCopyPath] = cf.BinaryCopyEntry
						}
						if cerr != nil {
							if cf.MergedPendingUpload {
								next.Files[rel] = cf.PendingEntry
							} else {
								keepOldBase()
							}
							keepErr(cerr)
							goto maybeCheckpoint
						}
						applyConflictResult(cf, curMeta)
						goto maybeCheckpoint
					}
					keepOldBase()
					keepErr(err)
					continue
				}
				stateBuf.removeConflict(sp.ID, rel)
				next.Files[rel] = makeBaseline(written, rMeta)
				stateBuf.saveBase(sp.ID, rel, rData)
				stats.Downloaded++

			default: // locChanged && remChanged
				rData, rMeta, err := getRemote(rel)
				if err != nil {
					keepOldBase()
					keepErr(err)
					continue
				}
				if loc.Dirty && len(lData) == 0 {
					var rerr error
					lData, lMeta, rerr = sdkReadFile(sp.ID, rel)
					if rerr != nil {
						keepOldBase()
						keepErr(rerr)
						continue
					}
				}
				if !loc.Dirty && lMeta.SHA256 == sha256HexBytes(rData) {
					stateBuf.removeConflict(sp.ID, rel)
					next.Files[rel] = makeBaseline(lMeta, rMeta)
					stateBuf.saveBase(sp.ID, rel, lData)
					stats.Unchanged++
					continue
				}
				cf, err := mergeOrStageConflict(stateBuf, backend, sp, prefix, rel, rMeta, rData, lData, lMeta.SHA256, loc.Dirty)
				if cf.BinaryCopyPath != "" && err != nil {
					next.Files[cf.BinaryCopyPath] = cf.BinaryCopyEntry
				}
				if err != nil {
					if cf.MergedPendingUpload {
						next.Files[rel] = cf.PendingEntry
					} else {
						keepOldBase()
					}
					keepErr(err)
					goto maybeCheckpoint
				}
				applyConflictResult(cf, lMeta)
			}

		case hasBase && !hasLoc && hasRem:
			// Case E: deleted locally.
			if remoteChanged(rem, prev) {
				// Remote was updated after local deleted; preserve remote edits.
				rData, rMeta, err := getRemote(rel)
				if err != nil {
					keepOldBase()
					keepErr(err)
					continue
				}
				modNano := time.Unix(rMeta.ModTimeUnix, 0).UnixNano()
				if rMeta.ModTimeUnix <= 0 {
					modNano = 0
				}
				written, err := sdkWriteFile(sp.ID, rel, rData, "", modNano)
				if err != nil {
					keepOldBase()
					keepErr(err)
					continue
				}
				stateBuf.removeConflict(sp.ID, rel)
				next.Files[rel] = makeBaseline(written, rMeta)
				stateBuf.saveBase(sp.ID, rel, rData)
				stats.Downloaded++
				goto maybeCheckpoint
			}
			if err := backend.Delete(prefix, rel); err != nil {
				keepOldBase()
				keepErr(err)
				continue
			}
			stateBuf.removeConflict(sp.ID, rel)
			stateBuf.deleteBase(sp.ID, rel)
			stats.DeletedRemote++

		case hasBase && hasLoc && !hasRem:
			// Case F: deleted remotely.
			locChanged := loc.Dirty || loc.Size != prev.LocalSize || loc.ModTimeUnixNano != prev.LocalModNano
			var lData []byte
			var lMeta spaceFileMeta
			if locChanged && !loc.Dirty {
				var rerr error
				lData, lMeta, rerr = sdkReadFile(sp.ID, rel)
				if rerr != nil {
					keepOldBase()
					keepErr(rerr)
					continue
				}
				if lMeta.SHA256 == prev.LocalSHA256 {
					locChanged = false
				}
			}
			if locChanged {
				if loc.Dirty {
					keepOldBase()
					stats.Skipped++
					continue
				}
				// Local was edited after remote deleted; re-upload local edits.
				rMeta, err := backend.Put(prefix, rel, lData)
				if err != nil {
					keepOldBase()
					keepErr(err)
					continue
				}
				stateBuf.removeConflict(sp.ID, rel)
				next.Files[rel] = makeBaseline(lMeta, rMeta)
				stateBuf.saveBase(sp.ID, rel, lData)
				stats.Uploaded++
				goto maybeCheckpoint
			}
			if err := sdkDeleteFile(sp.ID, rel, prev.LocalSHA256); err != nil {
				var he *hostError
				if errors.As(err, &he) && he.Code == "not_found" {
					stateBuf.removeConflict(sp.ID, rel)
					stateBuf.deleteBase(sp.ID, rel)
					continue
				}
				keepOldBase()
				keepErr(err)
				continue
			}
			stateBuf.removeConflict(sp.ID, rel)
			stateBuf.deleteBase(sp.ID, rel)
			stats.DeletedLocal++

		case hasBase && !hasLoc && !hasRem:
			// Case G: deleted on both sides; drop from baseline.
			stateBuf.removeConflict(sp.ID, rel)
			stateBuf.deleteBase(sp.ID, rel)
		}

	maybeCheckpoint:
		afterOps := stats.Uploaded + stats.Downloaded + stats.Merged + stats.DeletedLocal + stats.DeletedRemote + stats.Conflicts
		if afterOps > beforeOps {
			opsSinceCheckpoint += afterOps - beforeOps
			if opsSinceCheckpoint >= checkpointEveryOps && idx+1 < len(paths) {
				opsSinceCheckpoint = 0
				if err := stateBuf.flushAll(); err != nil {
					return stats, err
				}
				if err := checkpointBaseline(sp.ID, targetID, next, base, paths[idx+1:]); err != nil {
					return stats, err
				}
			}
		}
	}

	if err := stateBuf.flushAll(); err != nil {
		return stats, err
	}
	if pending != nil {
		// 没轮到的文件保留旧基线，否则下一轮会把待删除的文件当成新文件传回去
		keepErr(checkpointBaseline(sp.ID, targetID, next, base, pending))
	} else {
		keepErr(saveBaseline(sp.ID, next))
	}
	return stats, firstErr
}

func checkpointBaseline(spaceID, targetID string, next, base syncBaseline, remaining []string) error {
	snap := syncBaseline{
		Version: 1,
		Target:  targetID,
		Files:   make(map[string]baselineEntry, len(next.Files)+len(remaining)),
	}
	for k, v := range next.Files {
		snap.Files[k] = v
	}
	for _, rel := range remaining {
		if prev, ok := base.Files[rel]; ok {
			if _, exists := snap.Files[rel]; !exists {
				snap.Files[rel] = prev
			}
		}
	}
	return saveBaseline(spaceID, snap)
}

type conflictResult struct {
	AutoMerged          bool
	MergedPendingUpload bool
	PendingEntry        baselineEntry
	SkippedDirty        bool
	MergedEntry         baselineEntry
	BinaryCopyPath      string
	BinaryCopyEntry     baselineEntry
	BinaryMainUploaded  bool
	BinaryMainRemote    RemoteObject
}

// mergeOrStageConflict handles diverged files in Git / JetBrains IDEA fashion:
//   - For text documents with a shared base and non-overlapping edits, it performs
//     a clean 3-way merge automatically and syncs the merged result to both sides.
//   - For text documents with overlapping edits (or unsaved editor changes), it
//     stages the Base / Local / Remote versions in conflicts.json WITHOUT creating
//     any "(冲突副本 ...)" clutter files, so ArcMD opens the 3-Way Merge dialog directly.
//   - Only non-text binary files fall back to a conflict copy.
func mergeOrStageConflict(buf *syncStateBuffer, backend RemoteBackend, sp spaceInfo, prefix, rel string, rMeta RemoteObject, remoteData, localData []byte, localSHA string, isDirty bool) (conflictResult, error) {
	if isTextSyncFile(rel) && len(remoteData) <= maxBaseSnapshotBytes && len(localData) <= maxBaseSnapshotBytes {
		baseText, err := buf.loadBase(sp.ID, rel)
		if err != nil {
			return conflictResult{}, err
		}
		if !isDirty && baseText != "" && localSHA != "" {
			if merged, ok := threeWayAutoMerge(baseText, string(localData), string(remoteData)); ok {
				mergedBytes := []byte(merged)
				written, werr := sdkWriteFile(sp.ID, rel, mergedBytes, localSHA, 0)
				if werr == nil {
					upMeta, uerr := backend.Put(prefix, rel, mergedBytes)
					if uerr == nil {
						buf.removeConflict(sp.ID, rel)
						buf.saveBase(sp.ID, rel, mergedBytes)
						return conflictResult{
							AutoMerged:  true,
							MergedEntry: makeBaseline(written, upMeta),
						}, nil
					}
					buf.removeConflict(sp.ID, rel)
					return conflictResult{
						MergedPendingUpload: true,
						PendingEntry: baselineEntry{
							LocalSize:     -1,
							LocalModNano:  0,
							LocalSHA256:   "merged-pending-upload",
							RemoteSize:    rMeta.Size,
							RemoteETag:    rMeta.ETag,
							RemoteModUnix: rMeta.ModTimeUnix,
						},
					}, uerr
				}
			}
		}

		// Stage for interactive IDEA 3-Way Merge — zero "(冲突副本 ...)" files!
		buf.recordConflict(syncConflictItem{
			SpaceID:       sp.ID,
			SpaceName:     sp.Name,
			Path:          rel,
			BaseText:      baseText,
			LocalText:     string(localData),
			RemoteText:    string(remoteData),
			RemoteSize:    rMeta.Size,
			RemoteETag:    rMeta.ETag,
			RemoteModUnix: rMeta.ModTimeUnix,
			CreatedUnix:   time.Now().Unix(),
		})
		return conflictResult{}, nil
	}

	// Non-text binary attachment or large document fallback: avoid creating duplicate
	// conflict copies on every background sync while the local document is dirty/unsaved.
	if isDirty {
		return conflictResult{SkippedDirty: true}, nil
	}
	cfMeta, err := sdkWriteConflict(sp.ID, rel, remoteData)
	if err != nil {
		return conflictResult{}, err
	}
	cfRemote, err := backend.Put(prefix, cfMeta.Path, remoteData)
	if err != nil {
		return conflictResult{}, err
	}
	res := conflictResult{
		BinaryCopyPath:  cfMeta.Path,
		BinaryCopyEntry: makeBaseline(cfMeta, cfRemote),
	}
	if localData != nil {
		mainRemote, err := backend.Put(prefix, rel, localData)
		if err != nil {
			return res, err
		}
		res.BinaryMainUploaded = true
		res.BinaryMainRemote = mainRemote
	}
	return res, nil
}

func makeBaseline(local spaceFileMeta, remote RemoteObject) baselineEntry {
	return baselineEntry{
		LocalSize:     local.Size,
		LocalModNano:  local.ModTimeUnixNano,
		LocalSHA256:   local.SHA256,
		RemoteSize:    remote.Size,
		RemoteETag:    remote.ETag,
		RemoteModUnix: remote.ModTimeUnix,
	}
}

func remoteChanged(cur RemoteObject, prev baselineEntry) bool {
	if prev.RemoteETag != "" && cur.ETag != "" {
		return etagValue(cur.ETag) != etagValue(prev.RemoteETag) || cur.Size != prev.RemoteSize
	}
	return cur.Size != prev.RemoteSize || cur.ModTimeUnix != prev.RemoteModUnix
}

func loadSyncHistory() []syncRecord {
	raw, err := sdkGetState(historyStateKey)
	if err != nil || len(raw) == 0 {
		return nil
	}
	var out []syncRecord
	_ = json.Unmarshal(raw, &out)
	return out
}

func appendSyncHistory(rec syncRecord) {
	hist := append([]syncRecord{rec}, loadSyncHistory()...)
	if len(hist) > 20 {
		hist = hist[:20]
	}
	if b, err := json.Marshal(hist); err == nil {
		_ = sdkSetState(historyStateKey, b)
	}
}

func isBasicSafePath(rel string) bool {
	if rel == "" || strings.Contains(rel, `\`) || strings.HasPrefix(rel, "/") {
		return false
	}
	if path.Clean(rel) != rel {
		return false
	}
	parts := strings.Split(rel, "/")
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." || seg == "node_modules" {
			return false
		}
	}
	if strings.HasPrefix(parts[len(parts)-1], ".") {
		return false
	}
	if parts[0] == ".arcmd" {
		if len(parts) < 3 || parts[1] != "templates" {
			return false
		}
		for _, seg := range parts[2:] {
			if strings.HasPrefix(seg, ".") {
				return false
			}
		}
		return true
	}
	for _, seg := range parts {
		if strings.HasPrefix(seg, ".") {
			return false
		}
	}
	return true
}

func isAssetsDirName(name string) bool {
	if name == "assets" {
		return true
	}
	const suffix = ".assets"
	return len(name) > len(suffix) && !strings.HasPrefix(name, ".") &&
		strings.EqualFold(name[len(name)-len(suffix):], suffix)
}

func cleanAttachmentsParts(dir string) []string {
	dir = strings.TrimSpace(strings.ReplaceAll(dir, `\`, "/"))
	dir = strings.Trim(dir, "/")
	if dir == "" || dir == "." {
		return nil
	}
	clean := path.Clean(dir)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return nil
	}
	segs := strings.Split(clean, "/")
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." || seg == "node_modules" || strings.HasPrefix(seg, ".") {
			return nil
		}
	}
	return segs
}

func containsDirSeq(dirParts, attParts []string) bool {
	if len(attParts) == 0 || len(dirParts) < len(attParts) {
		return false
	}
	for i := 0; i <= len(dirParts)-len(attParts); i++ {
		if slices.Equal(dirParts[i:i+len(attParts)], attParts) {
			return true
		}
	}
	return false
}

func isSafeSyncPath(rel string) bool {
	return isSafeSyncPathIn(rel, "", "")
}

func isSafeSyncPathIn(rel, attachmentsDir, assetsDirName string) bool {
	if !isBasicSafePath(rel) {
		return false
	}
	parts := strings.Split(rel, "/")
	base := parts[len(parts)-1]
	attParts := cleanAttachmentsParts(attachmentsDir)
	dirParts := parts[:len(parts)-1]
	if parts[0] == ".arcmd" {
		dirParts = parts[2 : len(parts)-1]
	}
	if slices.Contains(dirParts, assetsDirName) || slices.ContainsFunc(dirParts, isAssetsDirName) || containsDirSeq(dirParts, attParts) {
		return true
	}
	low := strings.ToLower(base)
	if strings.HasSuffix(low, ".excalidraw.svg") || strings.HasSuffix(low, ".excalidraw") || strings.HasSuffix(low, ".db.md") {
		return true
	}
	switch strings.ToLower(path.Ext(low)) {
	case ".md", ".markdown", ".mdx", ".arcmd", ".pdf", ".html", ".htm", ".epub", ".mdz",
		".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp", ".svg":
		return true
	}
	return false
}

func strCfg(cfg map[string]any, key string) string {
	v, _ := cfg[key].(string)
	return strings.TrimSpace(v)
}

func boolCfg(cfg map[string]any, key string) bool {
	v, _ := cfg[key].(bool)
	return v
}

func strSliceCfg(cfg map[string]any, key string) []string {
	return strSliceFromAny(cfg[key])
}

func strSliceFromAny(raw any) []string {
	if raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}
