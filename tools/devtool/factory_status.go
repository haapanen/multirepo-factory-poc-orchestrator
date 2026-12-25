package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
)

// Records say how well the factory does. They are part of the saved run.
type Records struct {
	StartedAt   time.Time          `json:"startedAt,omitzero"`
	PublishedAt time.Time          `json:"publishedAt,omitzero"`
	FinishedAt  time.Time          `json:"finishedAt,omitzero"`
	Seconds     map[string]float64 `json:"seconds,omitempty"` // worked, by stage; waiting is not included
	Retries     Retries            `json:"retries"`
}

type Retries struct {
	Checks      int `json:"checks"`      // changes that were not accepted, for example because the check failed
	SystemTests int `json:"systemTests"` // failed system tests that were repeated
	Rounds      int `json:"rounds"`      // times a system test or the review sent work back
}

func (r Retries) total() int { return r.Checks + r.SystemTests + r.Rounds }

func (r *Records) worked(stage string, d time.Duration) {
	if r.Seconds == nil {
		r.Seconds = map[string]float64{}
	}
	r.Seconds[stage] += d.Seconds()
}

// Stop is why a run does not continue by itself.
type Stop struct {
	Reason      string `json:"reason"`
	Blocked     bool   `json:"blocked,omitempty"`
	NeedsPerson bool   `json:"needsPerson,omitempty"`
	Posted      bool   `json:"posted,omitempty"` // on the issue
}

const (
	prOpen   = "open"
	prMerged = "merged"
	prClosed = "closed" // without merging
)

// Outcome is what people did with a pull request.
type Outcome struct {
	State            string `json:"state,omitempty"`
	Changed          bool   `json:"changed,omitempty"` // someone changed the code
	ChangesRequested bool   `json:"changesRequested,omitempty"`
}

func (r *Run) cost() float64 {
	cost := r.PlanCostUSD + r.CheckCost
	for _, repo := range r.Repos {
		cost += repo.CostUSD
	}
	return cost
}

// followPR looks at what happened to a pull request since it was opened.
func (f *factory) followPR(ctx context.Context, repo *RepoRun) error {
	if repo.Outcome.State == prMerged {
		return nil
	}
	out, err := f.gh(ctx, "", "pr", "view", repo.PR, "--json", "state,commits,reviews")
	if err != nil {
		return err
	}
	var pr struct {
		State   string
		Commits []struct{ OID, MessageHeadline string }
		Reviews []struct {
			State  string
			Author struct{ Login string }
		}
	}
	if err := json.Unmarshal([]byte(out), &pr); err != nil {
		return err
	}
	switch pr.State {
	case "MERGED":
		repo.Outcome.State = prMerged
	case "OPEN":
		repo.Outcome.State = prOpen
	default:
		repo.Outcome.State = prClosed
	}

	last := -1
	for i, c := range pr.Commits {
		if c.OID == repo.pushed() {
			last = i
		}
	}
	changed := last < 0 // replaced by a force push
	for _, c := range pr.Commits[last+1:] {
		// The button that updates a branch from main is no change to the code.
		if !strings.HasPrefix(c.MessageHeadline, "Merge branch '"+defaultBranch+"' into ") {
			changed = true
		}
	}
	repo.Outcome.Changed = repo.Outcome.Changed || changed
	for _, r := range pr.Reviews {
		if r.State == "CHANGES_REQUESTED" && !repo.Outcome.ChangesRequested {
			// Anyone can review a public pull request.
			if repo.Outcome.ChangesRequested, err = f.canWrite(ctx, r.Author.Login); err != nil {
				return err
			}
		}
	}
	return nil
}

func factoryStatusCommand(w *Workspace) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show what the factory is doing, what it needs from you, and how it has done so far",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			runs, err := w.savedRuns()
			if err != nil {
				return err
			}
			watching, err := isLocked(filepath.Join(w.factoryDir(), "locks", "watch"))
			if err != nil {
				return err
			}
			if watching {
				fmt.Println("watch is running")
			} else {
				fmt.Println("watch is not running; start it with: ./devtool factory watch")
			}
			busy := map[int]bool{}
			for _, r := range runs {
				if busy[r.Issue.Number], err = isLocked(filepath.Join(w.factoryDir(), strconv.Itoa(r.Issue.Number), "lock")); err != nil {
					return err
				}
			}
			return printRuns(os.Stdout, runs, busy, watching)
		},
	}
}

// savedRuns reads the progress of every issue, in order of their numbers.
func (w *Workspace) savedRuns() ([]*Run, error) {
	files, err := filepath.Glob(filepath.Join(w.factoryDir(), "*", "run.json"))
	if err != nil {
		return nil, err
	}
	var runs []*Run
	for _, file := range files {
		data, err := os.ReadFile(file)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		r := &Run{}
		if err := json.Unmarshal(data, r); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		runs = append(runs, r)
	}
	slices.SortFunc(runs, func(a, b *Run) int { return a.Issue.Number - b.Issue.Number })
	return runs, nil
}

// isLocked looks at a lock without taking it, which could make another process fail.
func isLocked(path string) (bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false, nil
	}
	data, err := os.ReadFile("/proc/locks")
	if errors.Is(err, os.ErrNotExist) { // not Linux, where the factory does not run either
		return false, nil
	}
	return hasLock(string(data), stat.Ino), err
}

// hasLock finds a flock in /proc/locks: "1: FLOCK  ADVISORY  WRITE 1234 08:30:5678 0 EOF". The device is left out,
// as it can differ from what stat says.
func hasLock(table string, inode uint64) bool {
	for line := range strings.Lines(table) {
		fields := strings.Fields(line)
		if len(fields) > 5 && fields[1] == "FLOCK" && strings.HasSuffix(fields[5], ":"+strconv.FormatUint(inode, 10)) {
			return true
		}
	}
	return false
}

func printRuns(to io.Writer, runs []*Run, busy map[int]bool, watching bool) error {
	if len(runs) == 0 {
		fmt.Fprintf(to, "\nNo issues yet. Add the label %s to one.\n", labelPlan)
		return nil
	}
	out := tabwriter.NewWriter(to, 0, 0, 3, ' ', 0)
	fmt.Fprintln(out, "\nISSUE\tSTAGE\tWORKED\tCOST\tRETRIES\tTITLE")
	for _, r := range runs {
		worked := "-"
		if len(r.Seconds) > 0 {
			var total float64
			for _, s := range r.Seconds {
				total += s
			}
			worked = time.Duration(total * float64(time.Second)).Round(time.Second).String()
		}
		retries := strconv.Itoa(r.Retries.total())
		if r.Retries.total() > 0 {
			retries += fmt.Sprintf(" (%d check, %d system test, %d fix round)", r.Retries.Checks, r.Retries.SystemTests, r.Retries.Rounds)
		}
		if r.StartedAt.IsZero() && r.Stage != stagePlan { // from before this was recorded
			retries = "-"
		}
		fmt.Fprintf(out, "%d\t%s\t%s\t$%.2f\t%s\t%s\n", r.Issue.Number, r.Stage, worked, r.cost(), retries, r.Issue.Title)
	}
	if err := out.Flush(); err != nil {
		return err
	}

	var you, factory []string
	for _, r := range runs {
		text, person := r.next(busy[r.Issue.Number], watching)
		line := fmt.Sprintf("  %d: %s\n", r.Issue.Number, text)
		switch {
		case text == "":
		case person:
			you = append(you, line)
		default:
			factory = append(factory, line)
		}
	}
	if len(factory) > 0 {
		fmt.Fprint(to, "\nFactory\n", strings.Join(factory, ""))
	}
	if len(you) > 0 {
		fmt.Fprint(to, "\nNeeds you\n", strings.Join(you, ""))
	}
	printTotals(to, runs)
	return nil
}

// next says what has to happen for a run to continue, and whether that is up to a person.
func (r *Run) next(busy, watching bool) (text string, person bool) {
	switch {
	case r.Stage == stageDone:
		return "", false
	case r.Stop != nil && r.Stop.Blocked:
		return fmt.Sprintf("blocked: %s. Remove the label %s to try again: %s", r.Stop.Reason, labelBlocked, r.Issue.URL), true
	case r.Stop != nil && r.Stop.NeedsPerson:
		return r.Stop.Reason, true
	case r.Stage == stageApproval && r.Plan != nil && len(r.Plan.Questions) > 0:
		return "answer the questions about the plan in a comment: " + r.Issue.URL, true
	case r.Stage == stageApproval:
		return fmt.Sprintf("read the plan and add the label %s: %s", labelApproved, r.Issue.URL), true
	case r.Stage == stageMerge:
		text := "merge, in this order"
		for _, repo := range r.Repos {
			if repo.Outcome.State != prMerged {
				text += fmt.Sprintf("\n       %-20s %s", repo.Name, repo.PR)
			}
		}
		return text, true
	case busy && r.Queued:
		return "waiting for a place", false
	case busy:
		return "working on it", false
	case r.Stop != nil && watching:
		return "will try again after: " + r.Stop.Reason, false
	case r.Stop != nil:
		return "stopped: " + r.Stop.Reason, false
	case watching:
		return "will continue within a minute", false
	}
	return "will continue when watch runs", false
}

func printTotals(to io.Writer, runs []*Run) {
	var cost float64
	var merged, asIs, changed, requested, closed, unknown int
	for _, r := range runs {
		cost += r.cost()
		for _, repo := range r.Repos {
			o := repo.Outcome
			switch o.State {
			case prMerged:
				merged++
				if !o.Changed && !o.ChangesRequested {
					asIs++
				}
			case prClosed:
				closed++
			case "":
				if r.Stage == stageDone { // finished before this was recorded
					unknown++
				}
			}
			if o.Changed {
				changed++
			}
			if o.ChangesRequested {
				requested++
			}
		}
	}
	fmt.Fprintf(to, "\nTotal cost $%.2f. Pull requests: %d merged, %d of them as they were; %d closed without merging; %d changed by someone; %d with changes requested.\n",
		cost, merged, asIs, closed, changed, requested)
	if unknown > 0 {
		fmt.Fprintf(to, "Not included: %d pull requests from before this was recorded.\n", unknown)
	}
}
