package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type gitResult struct {
	Stdout string
	Stderr string
	Code   int
}

// gitRun executes system git in dir. Sync semantics must match what a human
// gets when they open the repo with real git — hence os/exec, not go-git.
func gitRun(dir string, args ...string) gitResult {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	var out, errb strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			die("GIT_ERROR", "cannot run git: %v", err)
		}
	}
	return gitResult{Stdout: out.String(), Stderr: errb.String(), Code: code}
}

func git(dir string, args ...string) gitResult {
	r := gitRun(dir, args...)
	if r.Code != 0 {
		die("GIT_ERROR", "git %s failed: %s", strings.Join(args, " "), strings.TrimSpace(r.Stderr))
	}
	return r
}

// dataCommit stages exactly the given paths and commits as the memento author.
// Narrow staging keeps every commit surgically revertable (SPEC / TESTS.md F3).
// No-op when nothing is staged.
// No paths → commit whatever is already staged (e.g. after git rm/mv).
func dataCommit(store, msg string, paths ...string) bool {
	if pp, msgs := readPending(store); len(pp) > 0 {
		if len(paths) > 0 && paths[0] != "-A" {
			paths = append(pp, paths...)
		} else if len(paths) == 0 {
			git(store, append([]string{"add", "-A", "--"}, pp...)...)
		}
		msg = batchMessage(append(msgs, msg))
	}
	defer finishCommit(store)
	if len(paths) == 1 && paths[0] == "-A" {
		git(store, "add", "-A") // recovery case: sweep the whole (data-only) tree
	} else if len(paths) > 0 {
		args := append([]string{"add", "-A", "--"}, paths...) // -A: a pending path may since have been removed
		git(store, args...)
	}
	if gitRun(store, "diff", "--cached", "--quiet").Code == 0 {
		return false // nothing staged
	}
	git(store, "-c", "user.name=memento", "-c", "user.email=memento@localhost",
		"commit", "-q", "-m", msg)
	return true
}

func currentBranch(store string) string {
	return strings.TrimSpace(git(store, "rev-parse", "--abbrev-ref", "HEAD").Stdout)
}

func hasOrigin(store string) bool {
	for _, r := range strings.Fields(git(store, "remote").Stdout) {
		if r == "origin" {
			return true
		}
	}
	return false
}

// --- batched commits (MEMENTO_COMMIT_EVERY) --------------------------------------
//
// One commit per write is the default: every write stays surgically revertable. A caller that writes
// in bursts (Kami: about 2,000 writes a day to a multi-MB namespace) sets MEMENTO_COMMIT_EVERY=10s:
// db.sql is still written atomically on every call, so reads and crash safety are unchanged; only
// the git history is coarser (one commit per window, naming every write in it).

func commitWindow() time.Duration {
	d, err := time.ParseDuration(strings.TrimSpace(os.Getenv("MEMENTO_COMMIT_EVERY")))
	if err != nil || d < 0 {
		return 0
	}
	return d
}

func pendingFile(store string) string { return filepath.Join(store, ".git", "memento-pending") }
func stampFile(store string) string   { return filepath.Join(store, ".git", "memento-last-commit") }

// lastCommit is when memento last committed here (zero when unknown: commit now).
func lastCommit(store string) time.Time {
	st, err := os.Stat(stampFile(store))
	if err != nil {
		return time.Time{}
	}
	return st.ModTime()
}

// addPending records one deferred write: its paths, then its message. Callers hold the store lock.
func addPending(store, msg string, paths []string) {
	f, err := os.OpenFile(pendingFile(store), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		die("FS_ERROR", "cannot record a pending commit: %v", err)
	}
	defer f.Close()
	for _, p := range paths {
		fmt.Fprintf(f, "P\t%s\n", p)
	}
	fmt.Fprintf(f, "M\t%s\n", strings.ReplaceAll(msg, "\n", " "))
}

// readPending returns the deferred writes' distinct paths and their messages, oldest first.
func readPending(store string) (paths, msgs []string) {
	b, err := os.ReadFile(pendingFile(store))
	if err != nil {
		return nil, nil
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(string(b), "\n") {
		kind, v, ok := strings.Cut(line, "\t")
		switch {
		case !ok:
		case kind == "P" && !seen[v]:
			seen[v] = true
			paths = append(paths, v)
		case kind == "M":
			msgs = append(msgs, v)
		}
	}
	return paths, msgs
}

// finishCommit clears what was pending and restarts the window.
func finishCommit(store string) {
	os.Remove(pendingFile(store))
	os.WriteFile(stampFile(store), nil, 0o644)
	now := time.Now()
	os.Chtimes(stampFile(store), now, now)
}

func batchMessage(msgs []string) string {
	var keep []string
	for _, m := range msgs {
		if strings.TrimSpace(m) != "" {
			keep = append(keep, m)
		}
	}
	if len(keep) == 1 {
		return keep[0]
	}
	return fmt.Sprintf("data: %d writes\n\n%s", len(keep), strings.Join(keep, "\n"))
}

// dataCommitBatched is dataCommit for `db exec`, the one write that batches: inside the window it
// only records what to commit (no git process); the first exec after it, `memento commit`, `memento
// sync`, or any other command that changes the tree commits everything pending at once.
func dataCommitBatched(store, msg string, paths ...string) bool {
	if w := commitWindow(); w > 0 && time.Since(lastCommit(store)) < w {
		addPending(store, msg, paths)
		return false
	}
	return dataCommit(store, msg, paths...)
}

// flushPending commits every deferred write now; false when there was none.
func flushPending(store string) bool {
	pp, msgs := readPending(store)
	if len(pp) == 0 {
		return false
	}
	return dataCommitNow(store, batchMessage(msgs), pp)
}

// dataCommitNow commits paths regardless of the window.
func dataCommitNow(store, msg string, paths []string) bool {
	os.Remove(pendingFile(store))
	git(store, append([]string{"add", "-A", "--"}, paths...)...)
	defer finishCommit(store)
	if gitRun(store, "diff", "--cached", "--quiet").Code == 0 {
		return false
	}
	git(store, "-c", "user.name=memento", "-c", "user.email=memento@localhost", "commit", "-q", "-m", msg)
	return true
}
