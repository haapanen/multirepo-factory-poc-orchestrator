package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// newWorkspace creates an orchestrator with one cloned service, "api", that has one commit.
func newWorkspace(t *testing.T) (*Workspace, Service) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := Service{Name: "api", Directory: "../todo-api", Image: "example/api"}
	w := &Workspace{Root: filepath.Join(dir, "orchestrator"), Services: []Service{s}}
	repo := w.abs(s.Directory)
	git(t, dir, "init", "-q", "-b", "main", repo)
	git(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "init")
	return w, s
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestFindSource(t *testing.T) {
	w, s := newWorkspace(t)
	if err := addWorktree(w.abs(s.Directory), w.abs("../todo-api-hotfix"), "fix/login", "HEAD"); err != nil {
		t.Fatal(err)
	}
	tests := map[string]Choice{
		"container":       {},
		"container:pr-12": {Tag: "pr-12"},
		"local":           {Path: "../todo-api"},
		"hotfix":          {Path: "../todo-api-hotfix"},
		"todo-api-hotfix": {Path: "../todo-api-hotfix"},
		"fix/login":       {Path: "../todo-api-hotfix"},
	}
	for query, want := range tests {
		src, err := w.findSource(s, query)
		if err != nil || src.Choice != want {
			t.Errorf("findSource(%q) = %+v, %v; want %+v", query, src.Choice, err, want)
		}
	}
	for _, query := range []string{"nope", "container:"} {
		if _, err := w.findSource(s, query); err == nil {
			t.Errorf("findSource(%q) should fail", query)
		}
	}
}

func TestUnclonedServiceOnlyHasContainer(t *testing.T) {
	w := &Workspace{Root: t.TempDir()}
	s := Service{Name: "api", Directory: "not-cloned", Image: "example/api"}
	sources, err := w.sources(s, Choice{})
	if err != nil || len(sources) != 1 || sources[0].Name != "container" {
		t.Fatalf("got %+v, %v", sources, err)
	}
	if _, err := w.findSource(s, "local"); err == nil {
		t.Fatal("local should fail before cloning")
	}
}

func TestDeletedWorktreeIsReportedMissing(t *testing.T) {
	w, s := newWorkspace(t)
	path := w.abs("../todo-api-hotfix")
	if err := addWorktree(w.abs(s.Directory), path, "hotfix", "HEAD"); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	choice := Choice{Path: "../todo-api-hotfix"}
	sources, err := w.sources(s, choice)
	if err != nil {
		t.Fatal(err)
	}
	if _, missing := currentSource(s, sources, choice); !missing {
		t.Fatal("expected the choice to be missing")
	}
}

func TestStateRoundTrip(t *testing.T) {
	w := &Workspace{Root: t.TempDir()}
	if state, err := w.readState(); err != nil || len(state) != 0 {
		t.Fatalf("missing file: got %v, %v", state, err)
	}
	want := Choice{Path: "../todo-api-hotfix"}
	if err := w.writeState(map[string]Choice{"api": want}); err != nil {
		t.Fatal(err)
	}
	if state, err := w.readState(); err != nil || state["api"] != want {
		t.Fatalf("got %v, %v", state, err)
	}
}

func TestUpLockIsExclusive(t *testing.T) {
	w := &Workspace{Root: t.TempDir()}
	if w.isUp() {
		t.Fatal("up before anything started")
	}
	lock, ok, err := w.lockUp()
	if err != nil || !ok {
		t.Fatalf("got %v, %v", ok, err)
	}
	if !w.isUp() {
		t.Fatal("not up while locked")
	}
	lock.Close()
	if w.isUp() {
		t.Fatal("still up after release")
	}
}

func TestNodeVersions(t *testing.T) {
	if !versionMatches("v24.20.0\n", "24") || versionMatches("v24.20.0", "2") || versionMatches("v20.15.1", "24") {
		t.Error("versionMatches")
	}
	if !versionLess("v24.9.0", "v24.16.0") || versionLess("v24.16.0", "v24.9.0") {
		t.Error("versionLess")
	}
}
