package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

type Worktree struct {
	Path   string
	Branch string
}

func listWorktrees(repo string) ([]Worktree, error) {
	cmd := exec.Command("git", "-C", repo, "worktree", "list", "--porcelain")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("listing worktrees of %s: %s", repo, strings.TrimSpace(stderr.String()))
	}
	return parseWorktrees(string(out)), nil
}

func parseWorktrees(porcelain string) []Worktree {
	var worktrees []Worktree
	for line := range strings.Lines(porcelain) {
		key, value, _ := strings.Cut(strings.TrimRight(line, "\n"), " ")
		switch key {
		case "worktree":
			worktrees = append(worktrees, Worktree{Path: value})
		case "branch":
			worktrees[len(worktrees)-1].Branch = strings.TrimPrefix(value, "refs/heads/")
		case "detached":
			worktrees[len(worktrees)-1].Branch = "(detached)"
		}
	}
	return worktrees
}

func refExists(repo, ref string) bool {
	return exec.Command("git", "-C", repo, "rev-parse", "--verify", "--quiet", ref+"^{commit}").Run() == nil
}

// addWorktree checks out branch at path, creating the branch from `from` when it does not exist yet.
func addWorktree(repo, path, branch, from string) error {
	if refExists(repo, "refs/heads/"+branch) || refExists(repo, "refs/remotes/origin/"+branch) {
		return run("git", "-C", repo, "worktree", "add", path, branch)
	}
	if !refExists(repo, from) {
		return fmt.Errorf("%s has no commit %q to branch from", repo, from)
	}
	return run("git", "-C", repo, "worktree", "add", "-b", branch, path, from)
}

// run executes a command with its output going straight to the user.
func run(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", strings.Join(cmd.Args, " "), err)
	}
	return nil
}
