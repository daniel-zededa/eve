// Copyright (c) 2026 Zededa, Inc.
// SPDX-License-Identifier: Apache-2.0

package relocate

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lf-edge/eve/pkg/pillar/types"
)

func useTempDir(t *testing.T) {
	t.Helper()
	saved := Dir
	Dir = filepath.Join(t.TempDir(), "relocate")
	t.Cleanup(func() { Dir = saved })
}

func TestReadEmptyJournal(t *testing.T) {
	useTempDir(t)
	j, err := Read()
	if err != nil {
		t.Fatal(err)
	}
	if j != (Journal{}) {
		t.Errorf("empty journal read as %+v", j)
	}
}

func TestCommitThenRead(t *testing.T) {
	useTempDir(t)
	target := &types.RelocateRequest{Counter: 1, Server: "b.example.com", FallbackMin: 7}
	if err := Commit(target, "a.example.com", "ROOT-A", time.Unix(100, 0)); err != nil {
		t.Fatal(err)
	}
	j, err := Read()
	if err != nil {
		t.Fatal(err)
	}
	want := Journal{
		Counter: 1, SourceKey: "a.example.com", State: StateCommitted,
		TargetServer: "b.example.com", PrevServer: "a.example.com",
		PrevRootPEM: "ROOT-A", FallbackMin: 7,
	}
	if j != want {
		t.Errorf("got %+v, want %+v", j, want)
	}
}

func TestCommitClearsStaleRevertAndRoot(t *testing.T) {
	useTempDir(t)
	first := &types.RelocateRequest{Counter: 1, Server: "b", RootPEM: "ROOT-B", FallbackMin: 5}
	if err := Commit(first, "a", "ROOT-A", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(Dir, "is_revert"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	second := &types.RelocateRequest{Counter: 2, Server: "c", FallbackMin: 5}
	if err := Commit(second, "b", "ROOT-B", time.Now()); err != nil {
		t.Fatal(err)
	}
	j, err := Read()
	if err != nil {
		t.Fatal(err)
	}
	if j.IsRevert || j.TargetRootPEM != "" || j.Counter != 2 || j.SourceKey != "b" {
		t.Errorf("stale fields survived a new commit: %+v", j)
	}
}

func TestSourceKey(t *testing.T) {
	for in, want := range map[string]string{
		"zedcloud.alpha.zededa.net":         "zedcloud.alpha.zededa.net",
		"https://zedcloud.alpha.zededa.net": "zedcloud.alpha.zededa.net",
		"adam.evetest:4443":                 "adam.evetest_4443",
		"../etc/x y":                        "___etc_x_y",
		"..":                                "__",
	} {
		if got := SourceKey(in); got != want {
			t.Errorf("SourceKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMarkDoneKeepsFailedOutcome(t *testing.T) {
	useTempDir(t)
	if err := MarkHandled("a", 3, StateFailed); err != nil {
		t.Fatal(err)
	}
	if err := MarkDone(Journal{Counter: 3, SourceKey: "a"}); err != nil {
		t.Fatal(err)
	}
	counter, outcome, ok, err := Handled("a")
	if err != nil || !ok || counter != 3 || outcome != StateFailed {
		t.Errorf("Handled(a) = %d, %q, %v, %v; want 3 failed", counter, outcome, ok, err)
	}
	j, _ := Read()
	if j.State != StateDone {
		t.Errorf("state = %q, want done", j.State)
	}
}

func TestMarkDoneRecordsOutcome(t *testing.T) {
	useTempDir(t)
	// An older failure from the same controller is replaced.
	if err := MarkHandled("a", 2, StateFailed); err != nil {
		t.Fatal(err)
	}
	if err := MarkDone(Journal{Counter: 9, SourceKey: "a"}); err != nil {
		t.Fatal(err)
	}
	if counter, outcome, ok, _ := Handled("a"); !ok || counter != 9 || outcome != StateDone {
		t.Errorf("Handled(a) = %d, %q, %v; want 9 done", counter, outcome, ok)
	}
}

func TestHandledPerController(t *testing.T) {
	useTempDir(t)
	if err := MarkHandled("a", 5, StateDone); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, err := Handled("b"); ok || err != nil {
		t.Errorf("Handled(b) = %v, %v; want nothing recorded", ok, err)
	}
	if counter, _, ok, _ := Handled("a"); !ok || counter != 5 {
		t.Errorf("Handled(a) counter = %d, %v; want 5", counter, ok)
	}
}
