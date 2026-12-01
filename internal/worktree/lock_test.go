package worktree

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func lockRepo(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	root := filepath.Join(dir, "repo")
	_ = os.MkdirAll(root, 0o755)
	runGit(t, root, "init", "-q", "-b", "main")
	_ = os.WriteFile(filepath.Join(root, "a.txt"), []byte("a"), 0o644)
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-qm", "init")
	return dir, root
}

func TestSetupConcurrently(t *testing.T) {
	dir, root := lockRepo(t)
	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			key := fmt.Sprint(i)
			_, errs[i] = Setup(Spec{Root: root, Path: Dir(filepath.Join(dir, "data"), "demo", key), Branch: "agent/issue-" + key, Base: "main"})
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("setup %d: %v", i, err)
		}
	}
}

func TestSetupWaitsForTheLock(t *testing.T) {
	dir, root := lockRepo(t)
	spec := Spec{Root: root, Path: Dir(filepath.Join(dir, "data"), "demo", "1"), Branch: "agent/issue-1", Base: "main"}
	unlock := spec.lockWorktrees()
	done := make(chan error, 1)
	go func() {
		_, err := Setup(spec)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("setup finished while another held the worktree lock: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("setup didn't go on once the lock was let go")
	}
}

func TestSetupRetriesAHalfWrittenEntry(t *testing.T) {
	dir, root := lockRepo(t)
	old := addRetries
	addRetries = []time.Duration{400 * time.Millisecond, 400 * time.Millisecond}
	t.Cleanup(func() { addRetries = old })
	// What another git worktree add leaves while it is part-way through: an entry whose commondir it has made
	// but not yet written, which it finishes a moment later.
	runGit(t, root, "worktree", "add", "-q", "--detach", filepath.Join(dir, "other"), "main")
	commondir := filepath.Join(root, ".git", "worktrees", "other", "commondir")
	whole, err := os.ReadFile(commondir)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(commondir, nil, 0o644)
	go func() {
		time.Sleep(150 * time.Millisecond)
		_ = os.WriteFile(commondir, whole, 0o644)
	}()
	var log strings.Builder
	spec := Spec{Root: root, Path: Dir(filepath.Join(dir, "data"), "demo", "1"), Branch: "agent/issue-1", Base: "main", Log: &log}
	if err := spec.addWorktree("--no-track", "-b", spec.Branch, spec.Path, "main"); err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	if !strings.Contains(log.String(), "trying again") {
		t.Fatalf("the add didn't need a second try, so the test doesn't show the retry:\n%s", log.String())
	}
	if !spec.toplevel() {
		t.Fatal("no worktree after the retry")
	}
}

func TestHalfWritten(t *testing.T) {
	for msg, want := range map[string]bool{
		"git worktree add -q -b x p origin/main: fatal: failed to read .git/worktrees/issue-120/commondir: Undefined error: 0": true,
		"git worktree add -q x p: fatal: 'p' already exists":                                                                   false,
	} {
		if got := halfWritten(fmt.Errorf("%s", msg)); got != want {
			t.Errorf("halfWritten(%q) = %v, want %v", msg, got, want)
		}
	}
}

// fetchRepo is a clone of a bare origin with one commit, and a second clone that can push more.
func fetchRepo(t *testing.T) (dir, root, other string) {
	t.Helper()
	dir = t.TempDir()
	origin := filepath.Join(dir, "origin.git")
	root, other = filepath.Join(dir, "repo"), filepath.Join(dir, "other")
	runGit(t, dir, "init", "-q", "--bare", "-b", "main", origin)
	runGit(t, dir, "clone", "-q", origin, root)
	_ = os.WriteFile(filepath.Join(root, "a.txt"), []byte("v1"), 0o644)
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-qm", "one")
	runGit(t, root, "push", "-q", "origin", "HEAD:main")
	runGit(t, dir, "clone", "-q", origin, other)
	return dir, root, other
}

func TestFetchWaitsForTheLock(t *testing.T) {
	_, root, _ := fetchRepo(t)
	spec := Spec{Root: root, Base: "main"}
	unlock := spec.lock(fetchLockName, "fetch")
	done := make(chan error, 1)
	go func() { done <- spec.Fetch("main") }()
	select {
	case err := <-done:
		t.Fatalf("the fetch finished while another held the fetch lock: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the fetch didn't go on once the lock was let go")
	}
}

// Fresh checkouts for jobs and catch-ups of the main checkout fetch the same remote-tracking ref at once, as jobs
// started on the same minute do; none of them fails on another's update of it.
func TestFreshAndBehindConcurrently(t *testing.T) {
	dir, root, other := fetchRepo(t)
	for round := range 3 {
		_ = os.WriteFile(filepath.Join(other, "a.txt"), []byte(fmt.Sprint("v", round+2)), 0o644)
		runGit(t, other, "commit", "-qam", fmt.Sprint("round ", round))
		runGit(t, other, "push", "-q", "origin", "HEAD:main")
		const n = 6
		var wg sync.WaitGroup
		errs := make([]string, n)
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				spec := Spec{Root: root, Base: "main", Path: filepath.Join(dir, "data", fmt.Sprintf("job-%d-%d", round, i))}
				if i%2 == 0 {
					if got := Behind(spec); got.Stale != "" {
						errs[i] = got.Stale
					}
					return
				}
				if _, err := Fresh(spec); err != nil {
					errs[i] = err.Error()
				}
			}()
		}
		wg.Wait()
		for i, msg := range errs {
			if msg != "" {
				t.Errorf("round %d, run %d: %s", round, i, msg)
			}
		}
	}
}

func TestRefRace(t *testing.T) {
	for msg, want := range map[string]bool{
		"git fetch -q origin main: error: fetching ref refs/remotes/origin/main failed: incorrect old value provided":    true,
		"git fetch -q origin: error: cannot lock ref 'refs/remotes/origin/main': is at 1a2b but expected 3c4d":           true,
		"git fetch -q origin: fatal: Unable to create '/r/.git/refs/remotes/origin/main.lock': File exists.":             true,
		"git fetch -q origin main: fatal: couldn't find remote ref main":                                                 false,
		"git fetch -q origin: fatal: unable to access 'https://example.com/r.git/': Could not resolve host: example.com": false,
	} {
		if got := refRace(fmt.Errorf("%s", msg)); got != want {
			t.Errorf("refRace(%q) = %v, want %v", msg, got, want)
		}
	}
}
