package main

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

func failHostStateOp(t *testing.T, env *mockHostEnv, op, key string) {
	t.Helper()
	setNativeHostBridge(func(frame []byte) ([]byte, error) {
		var req hostRequest
		if _, err := decodeTestFrame(frame, &req); err != nil {
			return nil, err
		}
		if req.Op == op && req.Key == key {
			return encodeTestFrame(hostReply{Error: "state unavailable", Code: "internal"}, nil)
		}
		return env.handleFrame(frame)
	})
	t.Cleanup(func() { setNativeHostBridge(nil) })
}

func TestSyncStateCheckpointFailureAndRecovery(t *testing.T) {
	sp := spaceInfo{ID: "local", Name: "Docs"}
	for _, tc := range []struct {
		name, op, key string
	}{
		{"snapshots", "state.set_batch", ""},
		{"checkpoint", "state.set", baselineKey(sp.ID)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newMockHostEnv()
			backend := newMemBackend("remote")
			for i := 0; i <= checkpointEveryOps; i++ {
				env.setFile(sp.ID, fmt.Sprintf("doc-%02d.md", i), []byte("shared"), 1000, false)
			}
			failHostStateOp(t, env, tc.op, tc.key)
			if _, err := syncOneSpace(backend, sp, "Docs"); err == nil || !strings.Contains(err.Error(), "state unavailable") {
				t.Fatalf("sync failed to report persistence error: %v", err)
			}
			if _, advanced := env.state[baselineKey(sp.ID)]; advanced {
				t.Fatal("advanced baseline past a failed state write")
			}
			env.attach(t)
			if _, err := syncOneSpace(backend, sp, "Docs"); err != nil {
				t.Fatal(err)
			}
			base, err := readBaseline(sp.ID)
			if err != nil || len(base.Files) != checkpointEveryOps+1 {
				t.Fatalf("missing retried baseline entries: %d, err=%v", len(base.Files), err)
			}
			for path, entry := range base.Files {
				raw := env.state[baseTextKey(sp.ID, path)]
				if string(raw) != "shared" || sha256HexBytes(raw) != entry.LocalSHA256 {
					t.Fatalf("checkpoint and saved text disagree for %q", path)
				}
			}
		})
	}
}

func TestSyncStateDeletionRetries(t *testing.T) {
	env := newMockHostEnv()
	env.attach(t)
	sp := spaceInfo{ID: "local", Name: "Docs"}
	const rel = "archived.md"
	env.setFile(sp.ID, rel, []byte("old"), 1000, false)
	backend := newMemBackend("remote")
	if _, err := syncOneSpace(backend, sp, "Docs"); err != nil {
		t.Fatal(err)
	}
	previous := bytes.Clone(env.state[baselineKey(sp.ID)])
	delete(env.files[sp.ID], rel)
	failHostStateOp(t, env, "state.delete", baseTextKey(sp.ID, rel))
	if _, err := syncOneSpace(backend, sp, "Docs"); err == nil || !bytes.Equal(previous, env.state[baselineKey(sp.ID)]) {
		t.Fatalf("snapshot deletion failure advanced the baseline or went unreported: %v", err)
	}
	env.attach(t)
	if _, err := syncOneSpace(backend, sp, "Docs"); err != nil {
		t.Fatal(err)
	}
	base, err := readBaseline(sp.ID)
	if err != nil || len(base.Files) != 0 || env.state[baseTextKey(sp.ID, rel)] != nil {
		t.Fatalf("retry left deleted entries: %v, err=%v", base.Files, err)
	}
}

func TestSyncConflictStateRetriesWithMatchingAncestor(t *testing.T) {
	env := newMockHostEnv()
	env.attach(t)
	sp := spaceInfo{ID: "local", Name: "Docs"}
	const rel = "note.md"
	env.setFile(sp.ID, rel, []byte("A\nB\n"), 1000, false)
	backend := newMemBackend("remote")
	if _, err := syncOneSpace(backend, sp, "Docs"); err != nil {
		t.Fatal(err)
	}
	previous := bytes.Clone(env.state[baselineKey(sp.ID)])
	env.setFile(sp.ID, rel, []byte("edited\nB\n"), 2000, false)
	if _, err := backend.Put("Docs", rel, []byte("A\nother edit\n")); err != nil {
		t.Fatal(err)
	}
	// A text snapshot from a partial earlier write may no longer match the durable hash.
	env.state[baseTextKey(sp.ID, rel)] = []byte("other ancestor\nB\n")
	failHostStateOp(t, env, "state.set", conflictsStateKey)
	if _, err := syncOneSpace(backend, sp, "Docs"); err == nil || !bytes.Equal(previous, env.state[baselineKey(sp.ID)]) {
		t.Fatalf("conflict persistence failure advanced the baseline or went unreported: %v", err)
	}
	env.attach(t)
	stats, err := syncOneSpace(backend, sp, "Docs")
	if err != nil || stats.Conflicts != 1 || stats.Merged != 0 {
		t.Fatalf("retry consumed an unverified ancestor: %+v, err=%v", stats, err)
	}
	conflicts, err := readConflictItems()
	if err != nil || len(conflicts) != 1 || conflicts[0].BaseText != "" || conflicts[0].LocalText != "edited\nB\n" || conflicts[0].RemoteText != "A\nother edit\n" {
		t.Fatalf("retry staged incorrect three-way inputs: %+v, err=%v", conflicts, err)
	}
}
