package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// land puts a commit by someone else on main.
func (x *world) land(repo, file, content string) {
	x.t.Helper()
	dir := filepath.Join(filepath.Dir(x.w.Root), repo)
	git(x.t, dir, "pull", "-q", "--ff-only", "origin", "main")
	put(x.t, dir, file, content)
	git(x.t, dir, "add", "-A")
	git(x.t, dir, "commit", "-q", "-m", "someone else")
	git(x.t, dir, "push", "-q", "origin", "main")
}

// merge merges a pull request the way GitHub does with a squash, so its commit is not on main.
func (x *world) merge(repo *RepoRun) {
	x.t.Helper()
	git(x.t, repo.Main, "pull", "-q", "--ff-only", "origin", "main")
	git(x.t, repo.Main, "fetch", "-q", "origin")
	git(x.t, repo.Main, "merge", "-q", "--squash", "origin/"+x.f.run.Branch)
	git(x.t, repo.Main, "commit", "-q", "-m", "squashed")
	git(x.t, repo.Main, "push", "-q", "origin", "main")
	x.prs[repo.PR] = "MERGED"
}

func (x *world) published() {
	x.t.Helper()
	x.approve()
	x.run(stageMerge)
	x.jobs, x.steps = nil, nil
}

func (x *world) read(repo *RepoRun, commit, file string) string {
	out, err := gitOutput(context.Background(), repo.Worktree, "show", commit+":"+file)
	if err != nil {
		return "missing"
	}
	return out
}

// wantPushed checks that the pull request has the current main and everything the factory committed.
func (x *world) wantPushed(repo *RepoRun) {
	x.t.Helper()
	ctx := context.Background()
	out, err := gitOutput(ctx, repo.Main, "ls-remote", "origin", "refs/heads/"+x.f.run.Branch)
	if err != nil || !strings.HasPrefix(out, repo.Commit) || repo.Pushed != repo.Commit {
		x.t.Errorf("%s: %s was not pushed: %s %v", repo.Name, repo.Commit, out, err)
	}
	if !isAncestor(ctx, repo.Worktree, x.f.run.Base[repo.Name], repo.Commit) {
		x.t.Errorf("%s does not have main in it", repo.Name)
	}
}

func TestMainIsMergedIntoOpenPullRequests(t *testing.T) {
	x := newWorld(t)
	x.published()
	x.land("api", "other.cs", "x")
	notes := len(x.notes)
	x.run(stageMerge)
	x.wantJobs("review")
	if len(x.steps) != 3 {
		t.Errorf("everything should be tested again, got %v", x.steps)
	}
	api := x.f.run.Repos[0]
	x.wantPushed(api)
	if x.read(api, api.Commit, "other.cs") != "x" || x.read(api, api.Commit, "due.cs") != "x" {
		t.Error("both changes should be there")
	}
	if len(x.notes) != notes {
		t.Error("nothing here is worth a message")
	}
	x.run(stageMerge)
	x.wantJobs("review") // not again
}

func TestAnAgentResolvesConflicts(t *testing.T) {
	x := newWorld(t)
	x.published()
	x.land("api", "due.cs", "theirs")
	var seen string
	x.edits["api"] = []func(string){
		func(string) {}, // leaves the markers
		func(d string) {
			data, _ := os.ReadFile(filepath.Join(d, "due.cs"))
			seen = string(data)
			put(t, d, "due.cs", "both")
		},
	}
	x.run(stageMerge)
	x.wantJobs("api", "api", "review")
	if first := x.jobs[0]; first.Session != "s-api" || !strings.Contains(first.Prompt, "- due.cs") {
		t.Errorf("the agent that wrote it should hear about the conflict, got %q", first.Prompt)
	}
	if !strings.Contains(x.jobs[1].Prompt, "still conflict markers in due.cs") || !strings.Contains(seen, "<<<<<<<") {
		t.Error("markers should be sent back")
	}
	api := x.f.run.Repos[0]
	x.wantPushed(api)
	if got := x.read(api, api.Commit, "due.cs"); got != "both" {
		t.Errorf("got %q", got)
	}
	if !strings.Contains(x.bodies[api.PR], api.Commit) {
		t.Error("the pull request should point at the commit")
	}
	if last := x.notes[len(x.notes)-1]["body"].(string); !strings.Contains(last, api.PR) || strings.Contains(last, x.f.run.Repos[1].PR) {
		t.Errorf("got comment %q", last)
	}
}

func TestACleanMergeThatDoesNotWorkGoesToTheAgent(t *testing.T) {
	x := newWorld(t)
	x.published()
	x.land("api", "other.cs", "x")
	x.checks["api"] = []error{errCheckFailed}
	x.edits["api"] = []func(string){func(d string) { put(t, d, "due.cs", "adapted") }}
	x.run(stageMerge)
	x.wantJobs("api", "review")
	if !strings.Contains(x.jobs[0].Prompt, "check output") {
		t.Error("the agent should see why")
	}
	x.wantPushed(x.f.run.Repos[0])
}

func TestAConflictNobodyCanResolveLeavesNoTrace(t *testing.T) {
	x := newWorld(t)
	x.published()
	x.land("api", "due.cs", "theirs")
	leave := func(d string) { put(t, d, "junk", "x") }
	x.edits["api"] = []func(string){leave, leave, leave}
	x.fails("no working change after 3 attempts")
	if _, ok := x.labels[labelBlocked]; !ok {
		t.Error("the issue should be labelled")
	}
	api := x.f.run.Repos[0]
	if out, _ := gitOutput(context.Background(), api.Worktree, "status", "--porcelain"); out != "" {
		t.Errorf("left behind: %s", out)
	}

	// Someone resolves it instead.
	other := t.TempDir()
	git(t, other, "clone", "-q", "-b", x.f.run.Branch, filepath.Join(filepath.Dir(x.w.Root), "github.com/acme/api.git"), "c")
	c := filepath.Join(other, "c")
	git(t, c, "merge", "-q", "-X", "ours", "origin/main")
	put(t, c, "due.cs", "by hand")
	git(t, c, "commit", "-q", "-am", "by hand")
	git(t, c, "push", "-q")
	x.jobs = nil
	x.run(stageMerge)
	x.wantJobs("review")
	api = x.f.run.Repos[0]
	x.wantPushed(api)
	if got := x.read(api, api.Commit, "due.cs"); got != "by hand" {
		t.Errorf("got %q", got)
	}
}

func TestMergingInOrderDoesNotStartAnUpdate(t *testing.T) {
	x := newWorld(t)
	x.published()
	x.merge(x.f.run.Repos[0])
	x.run(stageMerge)
	x.wantJobs()

	// But something else on that main does. The merged part comes from source: its image may not be published yet.
	x.land("api", "other.cs", "x")
	x.verify = func(name string, sources map[string]Source) error {
		if _, err := os.Stat(filepath.Join(sources["api"].Choice.Path, "other.cs")); err != nil {
			t.Error(err)
		}
		if sources["worker"].Choice.Path != "" {
			t.Error("main of worker did not change")
		}
		return nil
	}
	x.run(stageMerge)
	x.wantJobs("review")
	if !strings.Contains(x.jobs[0].Prompt, "merged already") {
		t.Error("the reviewer should know what is merged")
	}
	if len(x.steps) != 2 {
		t.Errorf("two merges are left, got %v", x.steps)
	}

	x.found["review"] = [][]Finding{{{Repo: "api", Severity: severityBlocking, Problem: "wrong"}}}
	x.land("web", "other.ts", "x")
	x.fails("already merged")
}

func TestWorkInTheWorktreeIsKept(t *testing.T) {
	x := newWorld(t)
	x.published()
	x.land("api", "due.cs", "theirs")
	api := x.f.run.Repos[0]
	put(t, api.Worktree, "due.cs", "mine")
	x.fails("uncommitted changes")
	git(t, api.Worktree, "commit", "-q", "-am", "mine")
	x.fails("commits that are not in its pull request")
	if got := x.read(api, "HEAD", "due.cs"); got != "mine" {
		t.Errorf("got %q", got)
	}
	x.wantJobs()
	git(t, api.Worktree, "push", "-q", "origin", "HEAD")
	x.edits["api"] = []func(string){func(d string) { put(t, d, "due.cs", "both") }}
	x.run(stageMerge)
	x.wantJobs("api", "review")
	x.wantPushed(x.f.run.Repos[0])
}

func TestAPushDuringTheUpdateIsNotOverwritten(t *testing.T) {
	x := newWorld(t)
	x.published()
	x.land("api", "other.cs", "x")
	api := x.f.run.Repos[0]
	other := t.TempDir()
	git(t, other, "clone", "-q", "-b", x.f.run.Branch, filepath.Join(filepath.Dir(x.w.Root), "github.com/acme/api.git"), "c")
	pushed := false
	x.during = func(string) error {
		if !pushed {
			pushed = true
			c := filepath.Join(other, "c")
			put(t, c, "person.cs", "x")
			git(t, c, "add", "-A")
			git(t, c, "commit", "-q", "-m", "person")
			git(t, c, "push", "-q")
		}
		return nil
	}
	x.run(stageMerge)
	x.wantJobs("review", "review")
	api = x.f.run.Repos[0]
	x.wantPushed(api)
	if x.read(api, api.Commit, "person.cs") != "x" || x.read(api, api.Commit, "other.cs") != "x" {
		t.Error("something was lost")
	}
}

func TestMergedWhileBlocked(t *testing.T) {
	x := newWorld(t)
	x.published()
	x.land("api", "other.cs", "x")
	x.verify = func(string, map[string]Source) error { return failure }
	x.fails("no cause was found")
	for _, r := range x.f.run.Repos {
		x.merge(r)
	}
	x.run(stageDone)
}

func TestARepeatedFailureStillCounts(t *testing.T) {
	x := newWorld(t)
	x.published()
	x.land("api", "other.cs", "x")
	x.during = func(string) error { return errors.New("no answer") }
	x.fails("no answer")
	steps := len(x.steps)
	x.fails("no answer")
	if x.f.run.Stage != stageReview || len(x.steps) != steps {
		t.Errorf("should continue with the review, not start over: %s, %v", x.f.run.Stage, x.steps)
	}
}

func TestUpdatesWaitUntilMainIsQuiet(t *testing.T) {
	x := newWorld(t)
	x.published()
	x.land("api", "other.cs", "x")
	x.open()
	x.f.unattended = true
	if err := x.f.work(context.Background()); err != nil {
		t.Fatal(err)
	}
	x.wantJobs()

	x.title = "Edited"
	x.run(stageMerge) // the pull requests can still be merged as they are
	x.wantJobs()
}

func TestMainThatMovedBeforePublishingIsMergedFirst(t *testing.T) {
	x := newWorld(t)
	x.approve()
	x.during = func(agent string) error {
		if agent == systemTests { // after api and web were built
			x.land("api", "due.cs", "theirs")
			x.land("worker", "other.go", "x")
		}
		return nil
	}
	x.edits["api"] = append(x.edits["api"], func(d string) { put(t, d, "due.cs", "both") })
	x.verify = func(_ string, sources map[string]Source) error {
		if _, err := os.Stat(filepath.Join(sources["worker"].Choice.Path, "other.go")); err != nil {
			t.Error("the tests should use the main that the changes are based on")
		}
		return nil
	}
	x.run(stageMerge)
	x.wantJobs("plan", "api", "web", systemTests, "api", "review")
	if len(x.steps) != 3 {
		t.Errorf("nothing should be tested before the update, got %v", x.steps)
	}
	api := x.f.run.Repos[0]
	x.wantPushed(api)
	if got := x.read(api, api.Commit, "due.cs"); got != "both" {
		t.Errorf("got %q", got)
	}
	if len(api.Later) != 0 || strings.Contains(x.bodies[api.PR], "Changed since it was opened") {
		t.Error("nobody saw the pull request before the conflict was resolved")
	}
}

func TestAFailureWhileMainMovesIsNotBlamedOnTheChange(t *testing.T) {
	x := newWorld(t)
	x.approve()
	landed := false
	x.verify = func(_ string, sources map[string]Source) error {
		if !landed {
			landed = true
			x.land("worker", "other.go", "x")
		}
		if sources["worker"].Choice.Path == "" {
			return failure
		}
		return nil
	}
	x.run(stageMerge)
	x.wantJobs("plan", "api", "web", systemTests, "review")
}
