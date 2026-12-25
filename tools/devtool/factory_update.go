package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Main moves on while an issue is built and while its pull requests wait to be merged. The new main is then merged into
// the changes, an agent resolves conflicts, and everything is tested and reviewed again before it is pushed.

// settleTime is how long main has to be left alone first: the pull requests of an issue are merged one after the
// other, and each would start this again.
const settleTime = 5 * time.Minute

// merging is a merge of main that is not committed yet.
type merging struct {
	conflicts []string
}

// pushed is the commit the pull request had when the factory last looked or pushed.
func (r *RepoRun) pushed() string {
	if r.Pushed == "" {
		return r.Commit
	}
	return r.Pushed
}

func (r *RepoRun) merged() bool { return r.Outcome.State == prMerged }

// published says whether there are pull requests already.
func (f *factory) published() bool {
	return slices.ContainsFunc(f.run.Repos, func(r *RepoRun) bool { return r.PR != "" })
}

// movedMains fetches every repository and returns those whose main has something these changes were not tested with.
func (f *factory) movedMains(ctx context.Context) (moved []string, latest time.Time, err error) {
	for name, checkout := range f.checkouts() {
		if err := f.gitLocked(ctx, name, checkout, "fetch", "--quiet", "origin"); err != nil {
			return nil, latest, err
		}
		main, err := gitOutput(ctx, checkout, "rev-parse", "origin/"+defaultBranch)
		if err != nil {
			return nil, latest, err
		}
		if main == f.run.Base[name] {
			continue
		}
		// Merging our own pull request moves main too, to exactly the files that were tested.
		if repo := f.repo(name); repo != nil && repo.merged() {
			same, err := sameFiles(ctx, checkout, main, repo.Commit)
			if err != nil {
				return nil, latest, err
			}
			if same {
				continue
			}
		}
		seconds, err := gitOutput(ctx, checkout, "log", "-1", "--format=%ct", main)
		if err != nil {
			return nil, latest, err
		}
		unix, err := strconv.ParseInt(seconds, 10, 64)
		if err != nil {
			return nil, latest, err
		}
		if at := time.Unix(unix, 0); at.After(latest) {
			latest = at
		}
		moved = append(moved, name)
	}
	slices.Sort(moved)
	return moved, latest, nil
}

func sameFiles(ctx context.Context, dir, a, b string) (bool, error) {
	treeA, err := gitOutput(ctx, dir, "rev-parse", a+"^{tree}")
	if err != nil {
		return false, err
	}
	treeB, err := gitOutput(ctx, dir, "rev-parse", b+"^{tree}")
	return treeA == treeB, err
}

// needsUpdate says whether to bring open pull requests up to date now.
func (f *factory) needsUpdate(ctx context.Context) (bool, error) {
	moved, latest, err := f.movedMains(ctx)
	if err != nil || len(moved) == 0 {
		return false, err
	}
	names := strings.Join(moved, ", ")
	issue, _, open, err := f.fetchIssue(ctx, f.run.Issue.Number)
	if err != nil {
		return false, err
	}
	if !open || issue.Title != f.run.Issue.Title || issue.Body != f.run.Issue.Body {
		f.printf("Main of %s has changed, but the issue was closed or edited, so the pull requests are left as they are.\n", names)
		return false, nil
	}
	if f.unattended && time.Since(latest) < settleTime {
		f.printf("Main of %s has changed. The pull requests are updated once it has been quiet for %s.\n", names, settleTime)
		return false, nil
	}
	return true, nil
}

// updateIfMoved enters stageUpdate when main has something that these changes do not.
func (f *factory) updateIfMoved(ctx context.Context) (bool, error) {
	moved, _, err := f.movedMains(ctx)
	if err != nil || len(moved) == 0 {
		return false, err
	}
	f.printf("Main of %s has changed\n", strings.Join(moved, ", "))
	return true, f.enter(stageUpdate)
}

// update merges main into every change that is not merged yet. Building, testing and reviewing follow as for a new change.
func (f *factory) update(ctx context.Context) (bool, error) {
	open, closed := false, false
	for _, repo := range f.run.Repos {
		if repo.PR == "" {
			open = true
			continue
		}
		if err := f.followPR(ctx, repo); err != nil {
			return false, err
		}
		if repo.Pushed == "" { // from before this was recorded
			repo.Pushed = repo.Commit
		}
		open = open || repo.Outcome.State == prOpen
		closed = closed || repo.Outcome.State == prClosed
	}
	if !open || closed {
		return false, f.enter(stageMerge) // which knows what to do
	}
	f.say("Merging the new main into the changes")
	before := f.run.Base
	if _, err := f.exportMain(ctx); err != nil {
		f.run.Base = before
		return false, err
	}
	for _, s := range f.w.Services {
		if f.run.Base[s.Name] != before[s.Name] && !slices.Contains(f.run.FromSource, s.Name) {
			f.run.FromSource = append(f.run.FromSource, s.Name)
		}
	}
	if err := f.save(); err != nil {
		return false, err
	}
	for _, repo := range f.run.Repos {
		if repo.merged() {
			continue
		}
		if err := f.adopt(ctx, repo); err != nil {
			return false, err
		}
		if err := f.mergeMain(ctx, repo); err != nil {
			return false, err
		}
	}
	f.run.Rounds = 0
	return false, f.enter(stageBuild) // which only does what a finding still asks for
}

// touched says whether people pushed to the pull requests, merged or closed them since the factory last looked.
func (f *factory) touched(ctx context.Context) (bool, error) {
	for _, repo := range f.run.Repos {
		if repo.PR == "" || repo.merged() {
			continue
		}
		before := repo.Outcome.State
		if err := f.followPR(ctx, repo); err != nil {
			return false, err
		}
		if repo.Outcome.State != before {
			return true, nil
		}
		if pushed, err := f.pushedByPeople(ctx, repo); pushed || err != nil {
			return pushed, err
		}
	}
	return false, nil
}

func (f *factory) pushedByPeople(ctx context.Context, repo *RepoRun) (bool, error) {
	remote, err := f.remoteHead(ctx, repo)
	return err == nil && remote != repo.pushed() && remote != repo.Commit, err
}

// remoteHead fetches the branch of a pull request.
func (f *factory) remoteHead(ctx context.Context, repo *RepoRun) (string, error) {
	ref := "refs/remotes/origin/" + f.run.Branch
	if err := f.gitLocked(ctx, repo.Name, repo.Main, "fetch", "--quiet", "origin", "+refs/heads/"+f.run.Branch+":"+ref); err != nil {
		return "", err
	}
	return gitOutput(ctx, repo.Main, "rev-parse", ref)
}

// adopt brings the worktree to what is in the pull request, where people may have pushed. It never throws away work
// that exists only in the worktree.
func (f *factory) adopt(ctx context.Context, repo *RepoRun) error {
	if !isDir(repo.Worktree) {
		if err := f.gitLocked(ctx, repo.Name, repo.Main, "worktree", "add", "--quiet", "--force", repo.Worktree, f.run.Branch); err != nil {
			return err
		}
	}
	status, err := gitOutput(ctx, repo.Worktree, "status", "--porcelain")
	if err != nil {
		return err
	}
	if status != "" {
		return needsPerson{err: fmt.Errorf("%s has uncommitted changes, and main has to be merged into it; commit and push them, or remove them", repo.Worktree)}
	}
	head, err := gitOutput(ctx, repo.Worktree, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	remote := repo.pushed()
	if repo.PR != "" {
		if remote, err = f.remoteHead(ctx, repo); err != nil {
			return err
		}
	}
	if head != repo.Commit && !isAncestor(ctx, repo.Worktree, head, remote) {
		return needsPerson{err: fmt.Errorf("%s has commits that are not in its pull request; push or remove them", repo.Worktree)}
	}
	if remote == repo.pushed() || remote == repo.Commit {
		if head == repo.Commit {
			return nil
		}
		remote = repo.Commit
	} else {
		f.printf("  %s: continuing from what was pushed to the pull request\n", repo.Name)
	}
	if err := runGit(ctx, repo.Worktree, nil, "reset", "--quiet", "--hard", remote); err != nil {
		return err
	}
	return f.change(func() { repo.Commit, repo.Pushed = remote, remote })
}

func isAncestor(ctx context.Context, dir, older, newer string) bool {
	return runGit(ctx, dir, nil, "merge-base", "--is-ancestor", older, newer) == nil
}

// mergeMain merges main into the worktree. An agent helps when there are conflicts, or when the check fails.
func (f *factory) mergeMain(ctx context.Context, repo *RepoRun) (err error) {
	main := f.run.Base[repo.Name]
	if isAncestor(ctx, repo.Worktree, main, repo.Commit) {
		return nil
	}
	link, err := os.ReadFile(filepath.Join(repo.Worktree, ".git"))
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, f.discard(ctx, repo, link))
		}
	}()

	m := &merging{}
	if mergeErr := runGit(ctx, repo.Worktree, nil, "merge", "--quiet", "--no-ff", "--no-commit", main); mergeErr != nil {
		if _, err := gitOutput(ctx, repo.Worktree, "rev-parse", "--quiet", "--verify", "MERGE_HEAD"); err != nil {
			return mergeErr // it did not even start
		}
		names, err := gitOutput(ctx, repo.Worktree, "diff", "--name-only", "-z", "--diff-filter=U")
		if err != nil {
			return err
		}
		m.conflicts = strings.Split(strings.TrimRight(names, "\x00"), "\x00")
		f.printf("  %s: resolving conflicts in %s\n", repo.Name, strings.Join(m.conflicts, ", "))
		return f.attempt(ctx, repo, main, link, m, m.prompt(""))
	}

	f.printf("  %s: merged main without conflicts\n", repo.Name)
	err = f.acceptChange(ctx, repo, main, link, m, repo.Title, repo.Summary)
	if errors.Is(err, errCheckFailed) {
		f.printf("%s\n", warnStyle.Render("  "+repo.Name+": "+firstLine(err.Error())))
		return f.attempt(ctx, repo, main, link, m, m.prompt(err.Error()))
	}
	return err
}

// discard removes what an agent left in a worktree that has a pull request, so that what is there later is from a
// person.
func (f *factory) discard(ctx context.Context, repo *RepoRun, link []byte) error {
	ctx = context.WithoutCancel(ctx) // also after Ctrl+C
	if err := linkUntouched(repo, link); err != nil {
		return err
	}
	if err := runGit(ctx, repo.Worktree, nil, "reset", "--quiet", "--hard", repo.Commit); err != nil {
		return err
	}
	return runGit(ctx, repo.Worktree, nil, "clean", "--quiet", "--force", "-d")
}

// unresolved returns the files that still have conflict markers. It reads what is staged, not the worktree, where an
// agent could have put a link.
func (m *merging) unresolved(ctx context.Context, repo *RepoRun) []string {
	var found []string
	for _, name := range m.conflicts {
		text, err := gitOutput(ctx, repo.Worktree, "show", ":"+name)
		if err != nil {
			continue // resolved by deleting it
		}
		for line := range strings.Lines(text) {
			if strings.HasPrefix(line, "<<<<<<< ") || strings.HasPrefix(line, ">>>>>>> ") {
				found = append(found, name)
				break
			}
		}
	}
	return found
}

func (m *merging) prompt(problem string) string {
	var b strings.Builder
	b.WriteString(`Main has changed since you made your change. It is now being merged into your branch, and the merge is in your working
tree, not committed yet. Files may differ from what you remember, also because people may have changed your branch.

`)
	if len(m.conflicts) > 0 {
		fmt.Fprintf(&b, `These files have conflicts:

%s
Resolve them, and remove all conflict markers. A file without markers was changed on one side and deleted or renamed on
the other; "git status" shows which. Look for code elsewhere that main changed and that no longer fits yours.
`, bullets(m.conflicts))
	} else {
		fmt.Fprintf(&b, `There were no conflicts, but the result does not work:

%s

Fix the cause.
`, problem)
	}
	b.WriteString(`
"git diff HEAD...MERGE_HEAD" shows what main changed, and "git diff MERGE_HEAD...HEAD" what you changed.

- Keep both: what main does now, and what your task asks for. Do not undo or weaken anything from main, tests included.
- If both cannot be kept, main wins. Say in the summary what that means for your change.
- Do nothing else. The rules from before still apply: do not commit, and leave no temporary files.

Answer with the title and summary of your whole change in this repository as it is now, not of this merge.
`)
	return b.String()
}
