package main

import "time"

// 宿主给一次同步 10 分钟，超时会直接掐掉模块，连结果都报不出来（首次拉取大库时常见）。
// 所以提前收尾：保存进度，告诉用户还剩多少，下一次同步接着做。
const syncTimeBudget = 8 * time.Minute

var syncDeadline time.Time

var outOfTime = func() bool { return !syncDeadline.IsZero() && time.Now().After(syncDeadline) }

// needsWork 判断一个路径本轮是否还有事要做（传输、比对或删除），用来决定何时收尾和统计剩余数量。
func needsWork(rel string, local map[string]spaceFileEntry, remote map[string]RemoteObject, base map[string]baselineEntry) bool {
	loc, hasLoc := local[rel]
	rem, hasRem := remote[rel]
	prev, hasBase := base[rel]
	if (hasLoc && loc.Size > maxSyncFileBytes) || (hasRem && rem.Size > maxSyncFileBytes) {
		return false
	}
	if !hasBase || hasLoc != hasRem {
		return hasLoc || hasRem
	}
	if !hasLoc {
		return false
	}
	return loc.Dirty || loc.Size != prev.LocalSize || loc.ModTimeUnixNano != prev.LocalModNano || remoteChanged(rem, prev)
}

func countNeedingWork(paths []string, local map[string]spaceFileEntry, remote map[string]RemoteObject, base map[string]baselineEntry) int {
	n := 0
	for _, rel := range paths {
		if needsWork(rel, local, remote, base) {
			n++
		}
	}
	return n
}
