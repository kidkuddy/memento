package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mustTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func commits(t *testing.T, store string) []string {
	t.Helper()
	out, err := exec.Command("git", "-C", store, "log", "--format=%B%x00").Output()
	if err != nil {
		t.Fatal(err)
	}
	var msgs []string
	for _, m := range strings.Split(string(out), "\x00") {
		if m = strings.TrimSpace(m); m != "" {
			msgs = append(msgs, m)
		}
	}
	return msgs
}

func newStore(t *testing.T) string {
	t.Helper()
	store := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", store).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	os.MkdirAll(filepath.Join(store, "ns"), 0o755)
	return store
}

func write(t *testing.T, store, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(store, "ns", "db.sql"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCommitEveryWrite(t *testing.T) {
	t.Setenv("MEMENTO_COMMIT_EVERY", "")
	store := newStore(t)
	for i, b := range []string{"a", "b", "c"} {
		write(t, store, b)
		dataCommit(store, "w"+b, "ns/db.sql")
		if n := len(commits(t, store)); n != i+1 {
			t.Fatalf("after write %d: %d commits, want %d", i+1, n, i+1)
		}
	}
}

func TestCommitWindow(t *testing.T) {
	t.Setenv("MEMENTO_COMMIT_EVERY", "1h")
	store := newStore(t)
	write(t, store, "a")
	dataCommitBatched(store, "w1", "ns/db.sql") // no commit yet in this store: commits now and opens the window
	write(t, store, "b")
	dataCommitBatched(store, "w2", "ns/db.sql")
	write(t, store, "c")
	dataCommitBatched(store, "w3", "ns/db.sql")
	if n := len(commits(t, store)); n != 1 {
		t.Fatalf("inside the window: %d commits, want 1", n)
	}
	if p, m := readPending(store); len(p) != 1 || len(m) != 2 {
		t.Fatalf("pending = %v %v, want 1 path and 2 messages", p, m)
	}
	if !flushPending(store) {
		t.Fatal("flush committed nothing")
	}
	msgs := commits(t, store)
	if len(msgs) != 2 || !strings.Contains(msgs[0], "2 writes") || !strings.Contains(msgs[0], "w2\nw3") {
		t.Fatalf("after flush: %q", msgs)
	}
	if b, _ := exec.Command("git", "-C", store, "show", "HEAD:ns/db.sql").Output(); string(b) != "c" {
		t.Fatalf("committed db.sql = %q, want the last write", b)
	}
	if p, _ := readPending(store); len(p) != 0 || flushPending(store) {
		t.Fatal("a flush leaves nothing pending")
	}
}

func TestCommitWindowEnds(t *testing.T) {
	t.Setenv("MEMENTO_COMMIT_EVERY", "1h")
	store := newStore(t)
	write(t, store, "a")
	dataCommitBatched(store, "w1", "ns/db.sql")
	write(t, store, "b")
	dataCommitBatched(store, "w2", "ns/db.sql") // deferred
	os.Chtimes(stampFile(store), oldTime, oldTime)
	write(t, store, "c")
	dataCommitBatched(store, "w3", "ns/db.sql") // window over: commits w2 and w3 together
	msgs := commits(t, store)
	if len(msgs) != 2 || !strings.Contains(msgs[0], "w2\nw3") {
		t.Fatalf("commits = %q", msgs)
	}
}

var oldTime = mustTime("2020-01-01T00:00:00Z")
