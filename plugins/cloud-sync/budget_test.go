package main

import (
	"fmt"
	"strings"
	"testing"
)

var budgetSpace = spaceInfo{ID: "sp1", Name: "Work"}

func budgetDevice(files map[string][]byte) *mockHostEnv {
	env := newMockHostEnv()
	env.spaces = []spaceInfo{budgetSpace}
	for rel, data := range files {
		env.setFile(budgetSpace.ID, rel, data, 1000, false)
	}
	return env
}

func budgetContent(env *mockHostEnv, rel string) string {
	env.mu.Lock()
	defer env.mu.Unlock()
	if f := env.files[budgetSpace.ID][rel]; f != nil {
		return string(f.data)
	}
	return "<missing>"
}

// 每次同步只让它做一项就“超时”，反复跑到做完为止，返回轮数。
func syncInTinySteps(t *testing.T, env *mockHostEnv, remote *memBackend) (rounds int) {
	t.Helper()
	prev := outOfTime
	outOfTime = func() bool { return true }
	t.Cleanup(func() { outOfTime = prev })
	env.attach(t)
	last := 1 << 30
	for rounds = 1; rounds <= 50; rounds++ {
		st, err := syncOneSpace(remote, budgetSpace, "Work")
		if err != nil {
			t.Fatalf("round %d: %v", rounds, err)
		}
		if st.Conflicts != 0 {
			t.Fatalf("round %d: unexpected conflict %+v", rounds, st)
		}
		if st.Remaining == 0 {
			outOfTime = prev
			return rounds
		}
		if st.Remaining >= last {
			t.Fatalf("round %d: no progress, remaining %d", rounds, st.Remaining)
		}
		last = st.Remaining
	}
	t.Fatal("never finished")
	return 0
}

func manyFiles(n int) map[string][]byte {
	files := map[string][]byte{}
	for i := range n {
		files[fmt.Sprintf("笔记%02d.md", i)] = []byte(fmt.Sprintf("内容 %d\n", i))
	}
	return files
}

func TestBudgetFirstPushAndPullFinishOverSeveralRounds(t *testing.T) {
	remote := newMemBackend("webdav|budget")
	a, b := budgetDevice(manyFiles(6)), budgetDevice(nil)
	if rounds := syncInTinySteps(t, a, remote); rounds != 6 {
		t.Fatalf("push rounds = %d", rounds)
	}
	syncInTinySteps(t, b, remote)
	for rel, data := range manyFiles(6) {
		if got := budgetContent(b, rel); got != string(data) {
			t.Fatalf("%s: got %q", rel, got)
		}
	}
}

func TestBudgetKeepsPendingDeletionsAndEdits(t *testing.T) {
	remote := newMemBackend("webdav|budget")
	a, b := budgetDevice(manyFiles(6)), budgetDevice(nil)
	mustPlain := func(env *mockHostEnv) {
		t.Helper()
		env.attach(t)
		if _, err := syncOneSpace(remote, budgetSpace, "Work"); err != nil {
			t.Fatal(err)
		}
	}
	mustPlain(a)
	mustPlain(b)
	delete(a.files[budgetSpace.ID], "笔记03.md")
	delete(a.files[budgetSpace.ID], "笔记05.md")
	a.setFile(budgetSpace.ID, "笔记04.md", []byte("改过\n"), 2000, false)
	a.setFile(budgetSpace.ID, "笔记00.md", []byte("也改过\n"), 2000, false)
	mustPlain(a)

	syncInTinySteps(t, b, remote)
	for _, rel := range []string{"笔记03.md", "笔记05.md"} {
		if got := budgetContent(b, rel); got != "<missing>" {
			t.Fatalf("%s should be deleted, got %q", rel, got)
		}
		if _, ok := remote.objects["Work/"+rel]; ok {
			t.Fatalf("%s came back on the remote", rel)
		}
	}
	if budgetContent(b, "笔记04.md") != "改过\n" || budgetContent(b, "笔记00.md") != "也改过\n" {
		t.Fatalf("edits did not arrive")
	}
}

func TestBudgetIsSilentWhenNothingIsLeft(t *testing.T) {
	remote := newMemBackend("webdav|budget")
	a := budgetDevice(manyFiles(3))
	a.attach(t)
	if _, err := syncOneSpace(remote, budgetSpace, "Work"); err != nil {
		t.Fatal(err)
	}
	if rounds := syncInTinySteps(t, a, remote); rounds != 1 {
		t.Fatalf("rounds = %d", rounds)
	}
}

func TestBudgetSummaryTellsWhatIsLeft(t *testing.T) {
	got := formatSyncSummary(syncRecord{Downloaded: 900, Remaining: 1514})
	if !strings.Contains(got, "还剩 1514 个文件") || !strings.Contains(got, "立即同步") {
		t.Fatalf("summary = %q", got)
	}
}
