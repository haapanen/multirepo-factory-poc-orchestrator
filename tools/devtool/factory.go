package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
)

// The factory turns an approved issue into linked pull requests. This program owns the order of the steps,
// git and GitHub; agents only plan and edit files, in a sandbox (see factory_agent.go).

const (
	labelPlan     = "factory:plan"
	labelApproved = "factory:approved"
	labelBlocked  = "factory:blocked"

	// systemTests is the name, next to the services, of the end-to-end tests in this repository.
	systemTests = "system-tests"

	maxAttempts   = 3 // of an agent at passing its repository's check
	maxRounds     = 3 // of sending a failed system test or review back
	defaultBranch = "main"
)

// Stages, in order. A run continues from the saved one.
const (
	stagePlan     = "plan"
	stageApproval = "approval"
	stageBuild    = "build"
	stageVerify   = "verify"
	stageReview   = "review"
	stagePublish  = "publish"
	stageMerge    = "merge"
	stageDone     = "done"
)

// Plan is what the planning agent returns.
type Plan struct {
	Summary   string     `json:"summary"`
	Tasks     []Task     `json:"tasks"` // in merge order
	Contract  []Contract `json:"contractChanges"`
	Tests     string     `json:"systemTests"` // end-to-end tests to add, empty for none
	Accept    []string   `json:"acceptance"`
	Questions []string   `json:"questions"`
}

type Task struct {
	Service string `json:"service"`
	Task    string `json:"task"`
	Safe    string `json:"safeToMerge"` // why main keeps working once this and the earlier tasks are merged
}

type Contract struct {
	Service string `json:"service"`
	Before  string `json:"before"`
	After   string `json:"after"`
}

// RepoRun is the work in one repository.
type RepoRun struct {
	Name     string  `json:"name"` // service, or systemTests
	Task     string  `json:"task"`
	Main     string  `json:"main"` // main checkout
	Worktree string  `json:"worktree"`
	Slug     string  `json:"slug"` // owner/name on GitHub
	Session  string  `json:"session,omitempty"`
	CostUSD  float64 `json:"costUsd"`
	Title    string  `json:"title,omitempty"`
	Summary  string  `json:"summary,omitempty"`
	Commit   string  `json:"commit,omitempty"`
	PR       string  `json:"pr,omitempty"`

	Fix   string   `json:"fix,omitempty"`   // what a system test or review found, not handled yet
	Reply string   `json:"reply,omitempty"` // why the agent changed nothing for the last Fix
	Notes []string `json:"notes,omitempty"` // remarks of the review that do not need a change
}

// Run is the saved progress of one issue.
type Run struct {
	Issue       Issue             `json:"issue"`
	Stage       string            `json:"stage"`
	Base        map[string]string `json:"base"` // commit of main each repository is built from
	Plan        *Plan             `json:"plan,omitempty"`
	PlannedAt   time.Time         `json:"plannedAt"` // when the plan was posted, by GitHub's clock
	PlanCostUSD float64           `json:"planCostUsd"`
	CheckCost   float64           `json:"checkCostUsd"` // finding causes and reviewing
	Rounds      int               `json:"rounds"`
	Tested      []string          `json:"tested,omitempty"` // system tests that passed
	Branch      string            `json:"branch,omitempty"`
	Repos       []*RepoRun        `json:"repos,omitempty"`
}

// blocked is a failure of the work itself, reported on the issue. Other errors, such as no network, are only
// printed, and running again continues.
type blocked struct{ err error }

func (b blocked) Error() string { return b.err.Error() }
func (b blocked) Unwrap() error { return b.err }

// errCheckFailed means the check ran and did not pass.
var errCheckFailed = errors.New("the check failed")

type factory struct {
	w    *Workspace
	run  *Run
	dir  string // .devtool/factory/<issue>
	slug string // this repository on GitHub

	// Replaced in tests.
	gh     func(ctx context.Context, stdin string, args ...string) (string, error)
	agent  func(ctx context.Context, job agentJob) (agentResult, error)
	check  func(ctx context.Context, repo *RepoRun) (output string, err error)
	verify func(ctx context.Context, sources map[string]Source, orchestrator string, out io.Writer) error
}

func factoryCommand(w *Workspace) *cobra.Command {
	cmd := &cobra.Command{Use: "factory", Short: "Turn an approved issue into linked pull requests"}
	cmd.AddCommand(&cobra.Command{
		Use:   "setup",
		Short: "Create the labels the factory uses",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			slug, err := repoSlug(w.Root)
			if err != nil {
				return err
			}
			for _, l := range [][3]string{
				{labelPlan, "1d76db", "Let the factory plan this issue"},
				{labelApproved, "0e8a16", "Let the factory build the plan it posted"},
				{labelBlocked, "d93f0b", "The factory stopped and needs a person"},
			} {
				if _, err := ghCommand(cmd.Context(), "", "label", "create", l[0], "-R", slug, "--color", l[1], "--description", l[2], "--force"); err != nil {
					return err
				}
			}
			fmt.Println("Labels are ready in", slug)
			return nil
		},
	}, &cobra.Command{
		Use:   "run <issue>",
		Short: "Work on an issue until it needs you, or continue where it stopped",
		Long: "Plans the issue, waits for your approval, builds and tests each repository, tests the whole system and\n" +
			"opens pull requests. It returns whenever it needs you; run it again to continue. It never merges.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := strconv.Atoi(args[0])
			if err != nil || number <= 0 {
				return fmt.Errorf("%q is not an issue number", args[0])
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			f, release, err := openFactory(w, number)
			if err != nil {
				return err
			}
			defer release()
			return f.work(ctx)
		},
	})
	return cmd
}

func openFactory(w *Workspace, issue int) (*factory, func(), error) {
	slug, err := repoSlug(w.Root)
	if err != nil {
		return nil, nil, err
	}
	f := &factory{w: w, slug: slug, gh: ghCommand, verify: w.verify,
		dir: filepath.Join(w.Root, ".devtool", "factory", strconv.Itoa(issue))}
	f.agent, f.check = f.runAgent, f.runCheck
	if err := os.MkdirAll(f.dir, 0o755); err != nil {
		return nil, nil, err
	}
	lock, err := os.OpenFile(filepath.Join(f.dir, "lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, nil, err
	}
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		lock.Close()
		return nil, nil, fmt.Errorf("issue %d is already being worked on", issue)
	}
	f.run = &Run{Stage: stagePlan, Issue: Issue{Number: issue}}
	data, err := os.ReadFile(f.runFile())
	if err == nil {
		err = json.Unmarshal(data, f.run)
	} else if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if err != nil {
		lock.Close()
		return nil, nil, fmt.Errorf("%s: %w", f.runFile(), err)
	}
	return f, func() { lock.Close() }, nil
}

func (f *factory) runFile() string { return filepath.Join(f.dir, "run.json") }

func (f *factory) save() error {
	data, err := json.MarshalIndent(f.run, "", "  ")
	if err != nil {
		return err
	}
	tmp := f.runFile() + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, f.runFile())
}

func (f *factory) enter(stage string) error {
	f.run.Stage = stage
	return f.save()
}

// work runs stages until the issue is done or needs a person.
func (f *factory) work(ctx context.Context) error {
	stages := map[string]func(context.Context) (wait bool, err error){
		stagePlan: f.plan, stageApproval: f.awaitApproval, stageBuild: f.build,
		stageVerify: f.verifySystem, stageReview: f.review, stagePublish: f.publish, stageMerge: f.awaitMerge,
	}
	for f.run.Stage != stageDone {
		stage, ok := stages[f.run.Stage]
		if !ok {
			return fmt.Errorf("%s has an unknown stage %q", f.runFile(), f.run.Stage)
		}
		if f.run.Stage != stagePlan && f.run.Stage != stageMerge {
			if err := f.checkUnchanged(ctx); err != nil {
				return err
			}
		}
		wait, err := stage(ctx)
		if ctx.Err() != nil {
			return errStopped
		}
		if err != nil {
			var b blocked
			if errors.As(err, &b) {
				f.reportBlocked(ctx, b)
			}
			return err
		}
		if wait {
			return nil
		}
	}
	fmt.Printf("Issue %d is done.\n", f.run.Issue.Number)
	return nil
}

func (f *factory) say(format string, args ...any) {
	fmt.Println(titleStyle.Render(fmt.Sprintf(format, args...)))
}

// plan takes a snapshot of the issue and has an agent plan it, with read access to main of every repository.
func (f *factory) plan(ctx context.Context) (bool, error) {
	issue, err := f.approvedIssue(ctx, f.run.Issue.Number)
	if err != nil {
		return false, err
	}
	comments, err := f.trustedComments(ctx, time.Time{})
	if err != nil {
		return false, err
	}
	f.run.Issue = issue
	f.say("Planning issue %d: %s", issue.Number, issue.Title)

	sources, err := f.exportMain(ctx)
	if err != nil {
		return false, err
	}

	var plan Plan
	result, err := f.agent(ctx, agentJob{
		Name: "plan", Dir: sources, ReadOnly: true, Schema: planSchema, Out: &plan,
		Prompt: f.planPrompt(comments), BudgetUSD: planBudgetUSD,
	})
	f.run.PlanCostUSD += result.CostUSD
	if err != nil {
		return false, errors.Join(err, f.save())
	}
	if err := f.w.validatePlan(&plan); err != nil {
		return false, errors.Join(fmt.Errorf("the plan cannot be used: %w; run again for a new one", err), f.save())
	}
	at, err := f.comment(ctx, planComment(&plan))
	if err != nil {
		return false, err
	}
	f.run.Plan, f.run.PlannedAt = &plan, at
	f.run.Branch = fmt.Sprintf("factory/%d-%s", issue.Number, slugify(issue.Title))
	return false, f.enter(stageApproval)
}

// exportMain fetches every repository, and writes out main of each for agents to read and tests to run from.
func (f *factory) exportMain(ctx context.Context) (string, error) {
	sources := filepath.Join(f.dir, "sources")
	if err := os.RemoveAll(sources); err != nil {
		return "", err
	}
	f.run.Base = map[string]string{}
	for name, checkout := range f.checkouts() {
		if !isDir(checkout) {
			return "", fmt.Errorf("%s is not cloned; run: ./devtool clone %s", name, name)
		}
		if err := runGit(ctx, checkout, nil, "fetch", "--quiet", "origin"); err != nil {
			return "", err
		}
		base, err := gitOutput(ctx, checkout, "rev-parse", "origin/"+defaultBranch)
		if err != nil {
			return "", err
		}
		f.run.Base[name] = base
		if err := exportCommit(ctx, checkout, base, filepath.Join(sources, name)); err != nil {
			return "", err
		}
	}
	return sources, nil
}

// checkouts are the main checkouts of every repository an agent may work in.
func (f *factory) checkouts() map[string]string {
	dirs := map[string]string{systemTests: f.w.Root}
	for _, s := range f.w.Services {
		dirs[s.Name] = f.w.abs(s.Directory)
	}
	return dirs
}

func (w *Workspace) validatePlan(p *Plan) error {
	seen := map[string]bool{}
	for _, t := range p.Tasks {
		if _, err := w.service(t.Service); err != nil {
			return err
		}
		if seen[t.Service] {
			return fmt.Errorf("%s has more than one task", t.Service)
		}
		seen[t.Service] = true
		if strings.TrimSpace(t.Task) == "" {
			return fmt.Errorf("%s has an empty task", t.Service)
		}
	}
	if len(p.Tasks) == 0 && len(p.Questions) == 0 {
		return errors.New("it has neither tasks nor questions")
	}
	return nil
}

// awaitApproval continues when the plan is approved, and plans again when there are new comments.
func (f *factory) awaitApproval(ctx context.Context) (bool, error) {
	approved, err := f.labelledSince(ctx, labelApproved, f.run.PlannedAt)
	if err != nil {
		return false, err
	}
	comments, err := f.trustedComments(ctx, f.run.PlannedAt)
	if err != nil {
		return false, err
	}
	switch {
	case approved && len(f.run.Plan.Questions) > 0:
		return true, fmt.Errorf("the plan has open questions: answer them in a comment on %s, then run again for a new plan", f.run.Issue.URL)
	case approved:
		// Main may have moved on since the plan was made.
		if _, err := f.exportMain(ctx); err != nil {
			return false, err
		}
		if err := f.prepareRepos(); err != nil {
			return false, err
		}
		return false, f.enter(stageBuild)
	case len(comments) > 0:
		return false, f.enter(stagePlan)
	case len(f.run.Plan.Questions) > 0:
		f.say("The plan has questions. Answer them in a comment, then run this again: %s", f.run.Issue.URL)
	default:
		f.say("The plan is ready: %s", f.run.Issue.URL)
		fmt.Printf("Add the label %s to approve it, or comment to change it. Then run this again.\n", labelApproved)
	}
	return true, nil
}

func (f *factory) prepareRepos() error {
	f.run.Repos = nil
	add := func(name, task string) error {
		main := f.checkouts()[name]
		slug, err := repoSlug(main)
		if err != nil {
			return err
		}
		f.run.Repos = append(f.run.Repos, &RepoRun{
			Name: name, Task: task, Main: main, Slug: slug,
			Worktree: fmt.Sprintf("%s-factory-%d", main, f.run.Issue.Number),
		})
		return nil
	}
	for _, t := range f.run.Plan.Tasks {
		if err := add(t.Service, t.Task); err != nil {
			return err
		}
	}
	// Last: these tests only pass once the services are merged.
	if strings.TrimSpace(f.run.Plan.Tests) != "" {
		return add(systemTests, f.run.Plan.Tests)
	}
	return nil
}

// build has one agent per repository make its change, in merge order, until the repository's check passes.
func (f *factory) build(ctx context.Context) (bool, error) {
	for _, repo := range f.run.Repos {
		if repo.Commit != "" && repo.Fix == "" {
			continue
		}
		if repo.Fix == "" {
			f.say("Building %s", repo.Name)
		} else {
			f.say("Fixing %s", repo.Name)
		}
		base := f.run.Base[repo.Name]
		if !isDir(repo.Worktree) {
			if err := runGit(ctx, repo.Main, nil, "worktree", "add", "--quiet", "-b", f.run.Branch, repo.Worktree, base); err != nil {
				return false, err
			}
		}
		if err := f.buildRepo(ctx, repo, base); err != nil {
			return false, errors.Join(err, f.save())
		}
		if err := f.save(); err != nil {
			return false, err
		}
	}
	return false, f.enter(stageVerify)
}

func (f *factory) buildRepo(ctx context.Context, repo *RepoRun, base string) error {
	link, err := os.ReadFile(filepath.Join(repo.Worktree, ".git"))
	if err != nil {
		return err
	}
	prompt := f.buildPrompt(ctx, repo)
	if repo.Fix != "" {
		prompt = fixPrompt(repo.Fix)
	}
	var problem error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if attempt > 1 {
			fmt.Printf("  Attempt %d of %d\n", attempt, maxAttempts)
		}
		var out struct{ Title, Summary string }
		result, err := f.agent(ctx, agentJob{
			Name: repo.Name, Dir: repo.Worktree, GitDir: filepath.Join(repo.Main, ".git"), Session: repo.Session,
			Schema: buildSchema, Out: &out, Prompt: prompt, BudgetUSD: buildBudgetUSD,
		})
		if result.Session != "" {
			repo.Session = result.Session
			repo.CostUSD = result.CostUSD // counts the whole session
		}
		if err != nil {
			return err
		}

		problem = f.acceptChange(ctx, repo, base, link, out.Title, out.Summary)
		var b blocked
		if !errors.As(problem, &b) {
			return problem
		}
		fmt.Println(warnStyle.Render("  " + firstLine(problem.Error())))
		prompt = "The change was not accepted. Fix the cause and answer in the same format.\n\n" + problem.Error()
	}
	return blocked{fmt.Errorf("%s: no working change after %d attempts: %w", repo.Name, maxAttempts, problem)}
}

// acceptChange stages, checks and commits what the agent left in the worktree. A blocked error is something
// the agent can fix.
func (f *factory) acceptChange(ctx context.Context, repo *RepoRun, base string, link []byte, title, summary string) error {
	// Git runs outside the sandbox, so make sure it still uses the repository it should.
	untouched := func() error {
		now, err := os.ReadFile(filepath.Join(repo.Worktree, ".git"))
		if err != nil || string(now) != string(link) {
			return fmt.Errorf("%s/.git was changed; stopping", repo.Worktree)
		}
		return nil
	}
	if err := untouched(); err != nil {
		return err
	}
	if err := runGit(ctx, repo.Worktree, nil, "add", "--all"); err != nil {
		return err
	}
	if repo.Fix != "" {
		staged, err := gitOutput(ctx, repo.Worktree, "diff", "--cached", "--name-only", "HEAD")
		if err != nil {
			return err
		}
		if staged == "" { // it disagrees; the next test or review decides
			repo.Fix, repo.Reply = "", summary
			return nil
		}
	}
	if err := f.checkChangedFiles(ctx, repo, base); err != nil {
		return err
	}
	if repo.Name != systemTests { // those are type checked and run with the whole system
		fmt.Println("  Running its check...")
		if output, err := f.check(ctx, repo); err != nil {
			if ctx.Err() != nil || !errors.Is(err, errCheckFailed) {
				return err
			}
			return blocked{fmt.Errorf("%w\n\n%s", err, tail(output, 12_000))}
		}
	}
	if err := untouched(); err != nil {
		return err
	}
	// Only what was staged before the check, so nothing the check wrote ends up in the commit.
	message := fmt.Sprintf("%s\n\n%s\n\nCo-Authored-By: Claude <noreply@anthropic.com>", title, summary)
	if err := runGit(ctx, repo.Worktree, strings.NewReader(message), "commit", "--quiet", "--no-verify", "--file", "-"); err != nil {
		return err
	}
	commit, err := gitOutput(ctx, repo.Worktree, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	repo.Commit, repo.Title, repo.Summary = commit, title, summary
	repo.Fix, repo.Reply = "", ""
	return nil
}

func (f *factory) checkChangedFiles(ctx context.Context, repo *RepoRun, base string) error {
	// Mode, name: ":000000 100644 <old> <new> A\0path\0"
	raw, err := gitOutput(ctx, repo.Worktree, "diff", "--cached", "--raw", "-z", "--no-renames", base)
	if err != nil {
		return err
	}
	fields := strings.Split(strings.TrimRight(raw, "\x00"), "\x00")
	if len(fields) < 2 {
		return blocked{errors.New("no files were changed")}
	}
	for i := 0; i+1 < len(fields); i += 2 {
		meta, name := strings.Fields(fields[i]), fields[i+1]
		if mode := meta[1]; mode == "120000" || mode == "160000" {
			return blocked{fmt.Errorf("%s is a symbolic link or submodule, which is not allowed", name)}
		}
		if repo.Name == systemTests {
			if ok, _ := filepath.Match(f.w.E2E.Tests, name); !ok {
				return blocked{fmt.Errorf("only %s may be changed here, not %s", f.w.E2E.Tests, name)}
			}
		}
	}
	return nil
}

// publish pushes the branches and opens the pull requests, then links them to each other.
func (f *factory) publish(ctx context.Context) (bool, error) {
	f.say("Opening pull requests")
	for _, repo := range f.run.Repos {
		if repo.PR != "" {
			continue
		}
		if err := runGit(ctx, repo.Worktree, nil, "push", "--quiet", "origin", repo.Commit+":refs/heads/"+f.run.Branch); err != nil {
			return false, err
		}
		// There is one already when an earlier run stopped right after creating it.
		url, err := f.gh(ctx, "", "pr", "list", "-R", repo.Slug, "--head", f.run.Branch, "--state", "open", "--json", "url", "--jq", ".[0].url // empty")
		if err != nil {
			return false, err
		}
		if strings.TrimSpace(url) == "" {
			url, err = f.gh(ctx, f.prBody(ctx, repo), "pr", "create", "-R", repo.Slug, "--base", defaultBranch, "--head", f.run.Branch, "--title", repo.Title, "--body-file", "-")
			if err != nil {
				return false, err
			}
		}
		repo.PR = strings.TrimSpace(url)
		fmt.Println(" ", repo.PR)
		if err := f.save(); err != nil {
			return false, err
		}
	}
	for _, repo := range f.run.Repos {
		if _, err := f.gh(ctx, f.prBody(ctx, repo), "pr", "edit", repo.PR, "--body-file", "-"); err != nil {
			return false, err
		}
	}
	if _, err := f.comment(ctx, f.publishedComment()); err != nil {
		return false, err
	}
	fmt.Printf("  Agents cost $%.2f\n", f.totalCost())
	return false, f.enter(stageMerge)
}

// awaitMerge cleans up and closes the issue once a person has merged everything.
func (f *factory) awaitMerge(ctx context.Context) (bool, error) {
	var open []*RepoRun
	for _, repo := range f.run.Repos {
		state, err := f.gh(ctx, "", "pr", "view", repo.PR, "--json", "state", "--jq", ".state")
		if err != nil {
			return false, err
		}
		switch strings.TrimSpace(state) {
		case "MERGED":
		case "OPEN":
			open = append(open, repo)
		default:
			return false, fmt.Errorf("%s was closed without merging; nothing was cleaned up", repo.PR)
		}
	}
	if len(open) > 0 {
		f.say("Ready for you to merge, in this order. Then run this again to finish.")
		for _, repo := range open {
			fmt.Printf("  %-20s %s\n", repo.Name, repo.PR)
		}
		return true, nil
	}

	choices, err := f.w.readState()
	if err != nil {
		return false, err
	}
	for _, repo := range f.run.Repos {
		if path := choices[repo.Name].Path; path != "" && f.w.abs(path) == repo.Worktree {
			return false, fmt.Errorf("everything is merged, but your stack is set to run %s from %s, which would be removed; switch first:\n  ./devtool pull %[1]s && ./devtool use %[1]s container", repo.Name, repo.Worktree)
		}
	}

	f.say("Everything is merged, cleaning up")
	for _, repo := range f.run.Repos {
		if isDir(repo.Worktree) {
			if err := runGit(ctx, repo.Main, nil, "worktree", "remove", repo.Worktree); err != nil {
				return false, err
			}
		}
		if refExists(repo.Main, "refs/heads/"+f.run.Branch) {
			if err := runGit(ctx, repo.Main, nil, "branch", "--quiet", "-D", f.run.Branch); err != nil {
				return false, err
			}
		}
	}
	for _, dir := range []string{"sources", "review"} {
		if err := os.RemoveAll(filepath.Join(f.dir, dir)); err != nil {
			return false, err
		}
	}
	if _, err := f.gh(ctx, "", "issue", "close", strconv.Itoa(f.run.Issue.Number), "-R", f.slug, "--reason", "completed"); err != nil {
		return false, err
	}
	return false, f.enter(stageDone)
}

func (f *factory) reportBlocked(ctx context.Context, b blocked) {
	number := strconv.Itoa(f.run.Issue.Number)
	// Only the first line: the rest can hold logs and local paths, and the issue is public.
	_, err := f.comment(ctx, "The factory stopped while in stage **"+f.run.Stage+"**.\n\n> "+firstLine(b.Error())+"\n\nThe logs are on the machine that ran it.")
	if err == nil {
		_, err = f.gh(ctx, "", "issue", "edit", number, "-R", f.slug, "--add-label", labelBlocked)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, warnStyle.Render("Could not report this on the issue: "+err.Error()))
	}
}

func (f *factory) totalCost() float64 {
	cost := f.run.PlanCostUSD + f.run.CheckCost
	for _, r := range f.run.Repos {
		cost += r.CostUSD
	}
	return cost
}

// --- git ---

// gitArgs turns off everything through which files in a worktree could make git run a program.
func gitArgs(dir string, args []string) []string {
	return append([]string{"-C", dir, "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false"}, args...)
}

func runGit(ctx context.Context, dir string, stdin *strings.Reader, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", gitArgs(dir, args)...)
	if stdin != nil {
		cmd.Stdin = stdin
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git %s: %w\n%s", args[0], err, strings.TrimSpace(string(out)))
	}
	return nil
}

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, "git", gitArgs(dir, args)...).Output()
	if err != nil {
		return "", fmt.Errorf("git %s in %s: %w", args[0], dir, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// exportCommit writes the files of a commit to a directory, without a repository.
func exportCommit(ctx context.Context, repo, commit, to string) error {
	if err := os.MkdirAll(to, 0o755); err != nil {
		return err
	}
	archive := to + ".tar"
	defer os.Remove(archive)
	if err := runGit(ctx, repo, nil, "archive", "--output", archive, commit); err != nil {
		return err
	}
	if out, err := exec.CommandContext(ctx, "tar", "-xf", archive, "-C", to).CombinedOutput(); err != nil {
		return fmt.Errorf("unpacking %s: %w\n%s", repo, err, out)
	}
	return nil
}

var slugPattern = regexp.MustCompile(`github\.com[:/]([\w.-]+/[\w.-]+?)(?:\.git)?$`)

// repoSlug returns owner/name of the GitHub repository a checkout was cloned from.
func repoSlug(checkout string) (string, error) {
	url, err := gitOutput(context.Background(), checkout, "remote", "get-url", "origin")
	if err != nil {
		return "", err
	}
	m := slugPattern.FindStringSubmatch(url)
	if m == nil {
		return "", fmt.Errorf("%s is not a GitHub repository: %s", checkout, url)
	}
	return m[1], nil
}

// --- text ---

var notSlug = regexp.MustCompile(`[^a-z0-9]+`)

func slugify(title string) string {
	s := strings.Trim(notSlug.ReplaceAllString(strings.ToLower(title), "-"), "-")
	if len(s) > 40 {
		s = s[:40]
		if i := strings.LastIndex(s, "-"); i > 0 {
			s = s[:i]
		}
	}
	if s == "" {
		return "change"
	}
	return s
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return line
}

func tail(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return "[...]\n" + strings.ToValidUTF8(s[len(s)-max:], "")
}

func bullets(items []string) string {
	var b strings.Builder
	for _, item := range items {
		fmt.Fprintf(&b, "- %s\n", item)
	}
	return b.String()
}

func planComment(p *Plan) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## Plan\n\n%s\n", p.Summary)
	if len(p.Questions) > 0 {
		fmt.Fprintf(&b, "\n### Questions\n\n%s", bullets(p.Questions))
	}
	if len(p.Tasks) > 0 {
		b.WriteString("\n### Changes, in merge order\n")
		for i, t := range p.Tasks {
			fmt.Fprintf(&b, "\n%d. **%s**\n\n%s\n\n   *Safe to merge at this point:* %s\n", i+1, t.Service, indent(t.Task), t.Safe)
		}
		if p.Tests != "" {
			fmt.Fprintf(&b, "\n%d. **End-to-end tests**\n\n%s\n", len(p.Tasks)+1, indent(p.Tests))
		}
	}
	if len(p.Contract) > 0 {
		b.WriteString("\n### Contract changes\n")
		for _, c := range p.Contract {
			fmt.Fprintf(&b, "\n**%s**\n\n- Before: %s\n- After: %s\n", c.Service, c.Before, c.After)
		}
	}
	if len(p.Accept) > 0 {
		fmt.Fprintf(&b, "\n### Done when\n\n%s", bullets(p.Accept))
	}
	b.WriteString("\n---\n")
	if len(p.Questions) > 0 {
		b.WriteString("Answer the questions in a comment to get a new plan.")
	} else {
		fmt.Fprintf(&b, "Add the label `%s` to build this, or comment to change the plan.", labelApproved)
	}
	return b.String()
}

func indent(s string) string {
	return "   " + strings.ReplaceAll(strings.TrimSpace(s), "\n", "\n   ")
}

// guards are files through which a change could weaken its own checks.
func isGuard(name string) bool {
	return name == "check" || name == "factory.json" || name == "CLAUDE.md" || strings.HasPrefix(name, ".github/")
}

var testFile = regexp.MustCompile(`(^|/)tests?/|\.(test|spec)\.[a-z]+$|_test\.go$`)

// notable lists changes a reviewer should look at first: guards, and tests that existed before.
func notable(nameStatus string) []string {
	var found []string
	for _, line := range strings.Split(nameStatus, "\n") {
		status, name, ok := strings.Cut(line, "\t")
		if ok && (isGuard(name) || (status != "A" && testFile.MatchString(name))) {
			found = append(found, fmt.Sprintf("`%s` (%s)", name, map[string]string{"A": "added", "M": "changed", "D": "deleted"}[status]))
		}
	}
	slices.Sort(found)
	return found
}

func (f *factory) prBody(ctx context.Context, repo *RepoRun) string {
	var b strings.Builder
	changes, err := gitOutput(ctx, repo.Worktree, "diff", "--name-status", "--no-renames", f.run.Base[repo.Name], repo.Commit)
	if err != nil {
		changes = ""
		b.WriteString("> [!WARNING]\n> Could not list changes to checks and existing tests.\n\n")
	}
	if found := notable(changes); len(found) > 0 {
		fmt.Fprintf(&b, "> [!IMPORTANT]\n> Changes checks or existing tests, so review these first: %s\n\n", strings.Join(found, ", "))
	}
	fmt.Fprintf(&b, "%s\n\nPart of %s.\n\n### Merge order\n\n", repo.Summary, f.run.Issue.URL)
	for i, r := range f.run.Repos {
		ref := r.PR
		if ref == "" {
			ref = "not opened yet"
		}
		here := ""
		if r == repo {
			here = " **(this one)**"
		}
		fmt.Fprintf(&b, "%d. %s: %s%s\n", i+1, r.Name, ref, here)
	}
	if repo.Name == systemTests {
		b.WriteString("\nIts check fails until the others are merged and their images are published. Rerun it then.\n")
	}
	for _, t := range f.run.Plan.Tasks {
		if t.Service == repo.Name {
			fmt.Fprintf(&b, "\n**Safe to merge at this point:** %s\n", t.Safe)
		}
	}
	b.WriteString("\n### Tested\n\n")
	if repo.Name != systemTests {
		b.WriteString("- `./check` in this repository\n")
	}
	for _, step := range f.run.Tested {
		fmt.Fprintf(&b, "- End-to-end tests: %s\n", step)
	}
	b.WriteString("- Reviewed by an agent that did not write it\n")
	if len(repo.Notes) > 0 {
		fmt.Fprintf(&b, "\n### Notes from the review\n\nNot fixed, for you to judge:\n\n%s", bullets(repo.Notes))
	}
	b.WriteString("\n🤖 Generated with [Claude Code](https://claude.com/claude-code)\n")
	return b.String()
}

func (f *factory) publishedComment() string {
	var b strings.Builder
	b.WriteString("## Ready to merge\n\nMerge in this order:\n\n")
	for i, r := range f.run.Repos {
		fmt.Fprintf(&b, "%d. %s: %s\n", i+1, r.Name, r.PR)
	}
	return b.String()
}
