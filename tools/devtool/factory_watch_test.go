package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// meet returns a function that only returns once n callers are in it, or fails.
func meet(n int) func() error {
	var mu sync.Mutex
	all := make(chan struct{})
	return func() error {
		mu.Lock()
		if n--; n == 0 {
			close(all)
		}
		mu.Unlock()
		select {
		case <-all:
			return nil
		case <-time.After(10 * time.Second):
			return errors.New("the others did not come")
		}
	}
}

func TestIndependentRepositoriesAreBuiltAtTheSameTime(t *testing.T) {
	x := newWorld(t)
	x.plan.Tasks = append(x.plan.Tasks, Task{"worker", "log it", "api has it"})
	x.approve()
	together := meet(2)
	x.during = func(agent string) error {
		if agent == "web" || agent == "worker" {
			return together()
		}
		return nil
	}
	x.run(stageMerge)
	names := x.names()
	if names[1] != "api" || names[4] != systemTests {
		t.Errorf("got agents %v", names)
	}
	for _, j := range x.jobs {
		if j.Name == "worker" && (!strings.Contains(j.Prompt, "due.cs") || strings.Contains(j.Prompt, "due.ts")) {
			t.Error("worker should see what it depends on, and nothing else")
		}
	}
	var order []string
	for _, r := range x.f.run.Repos {
		order = append(order, r.Name)
	}
	if want := []string{"api", "web", "worker", systemTests}; !slices.Equal(order, want) {
		t.Errorf("merge order %v, want %v", order, want)
	}
}

func TestRelatedRepositoriesAreBuiltInMergeOrder(t *testing.T) {
	x := newWorld(t)
	// Removing a field: its users go first.
	x.plan.Tasks = []Task{{"web", "stop using it", "x"}, {"api", "remove it", "x"}}
	x.approve()
	x.run(stageMerge)
	x.wantJobs("plan", "web", "api", systemTests, "review")
}

func TestABlockedRepositoryDoesNotStopTheOthers(t *testing.T) {
	x := newWorld(t)
	x.plan.Tasks = append(x.plan.Tasks, Task{"worker", "log it", "api has it"})
	x.checks["web"] = []error{errCheckFailed, errCheckFailed, errCheckFailed}
	x.approve()
	x.fails("web: no working change")
	if x.f.repo("worker").Commit == "" || x.f.repo(systemTests).Commit != "" {
		t.Error("worker should be done, and the end-to-end tests not started")
	}
	x.run(stageMerge)
}

// watched makes a watcher for worlds, whose issues get the numbers 1, 2, 3...
func watched(worlds ...*world) (*watcher, *bytes.Buffer) {
	var out bytes.Buffer
	list := func(context.Context) ([]candidate, error) {
		var found []candidate
		for i, x := range worlds {
			x.mu.Lock()
			_, blocked := x.labels[labelBlocked]
			if _, ok := x.labels[labelPlan]; ok && !x.closed {
				found = append(found, candidate{i + 1, x.title, blocked})
			}
			x.mu.Unlock()
		}
		return found, nil
	}
	open := func(issue int) (*factory, func(), error) {
		x := worlds[issue-1]
		_, release, err := openFactory(x.w, 7)
		if err != nil {
			return nil, nil, err
		}
		release()
		x.open()
		return x.f, func() {}, nil
	}
	return newWatcher(&out, list, open), &out
}

// round is one tick, and everything that follows from it.
func (x *watcher) round() {
	x.tick(context.Background())
	x.wg.Wait()
}

func TestWatchTakesThreeIssuesToPullRequestsTwoAtATime(t *testing.T) {
	worlds := []*world{newWorld(t), newWorld(t), newWorld(t)}
	var mu sync.Mutex
	most := 0
	busy := map[int]int{}
	for i, x := range worlds {
		x.label(labelPlan, "owner")
		x.during = func(string) error {
			mu.Lock()
			busy[i]++
			most = max(most, len(busy))
			mu.Unlock()
			time.Sleep(20 * time.Millisecond)
			mu.Lock()
			if busy[i]--; busy[i] == 0 {
				delete(busy, i)
			}
			mu.Unlock()
			return nil
		}
	}
	w, out := watched(worlds...)
	w.round()
	for _, x := range worlds {
		if x.f.run.Stage != stageApproval {
			t.Fatalf("stage %s\n%s", x.f.run.Stage, out)
		}
		x.label(labelApproved, "owner")
	}
	w.round()
	for _, x := range worlds {
		if x.f.run.Stage != stageMerge || len(x.prs) != 3 || x.f.run.Queued {
			t.Fatalf("stage %s, %d pull requests\n%s", x.f.run.Stage, len(x.prs), out)
		}
	}
	if most != parallelIssues {
		t.Errorf("worked on %d issues at once, want %d", most, parallelIssues)
	}
}

func TestAnIssueThatWaitsForAPersonTakesNoPlace(t *testing.T) {
	x := newWorld(t)
	x.label(labelPlan, "owner")
	w, out := watched(x)
	w.round()
	for range parallelIssues { // nothing else can start
		w.places <- struct{}{}
	}
	done := make(chan struct{})
	go func() { w.round(); w.round(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("looking at the issue needed a place")
	}
	if n := strings.Count(out.String(), "The plan is ready"); n != 1 {
		t.Errorf("said %d times that the plan is ready:\n%s", n, out)
	}
	if strings.Contains(out.String(), "run this again") {
		t.Error("watch continues by itself")
	}
}

func TestWatchLeavesABlockedIssueUntilTheLabelIsRemoved(t *testing.T) {
	x := newWorld(t)
	x.checks["api"] = []error{errCheckFailed, errCheckFailed, errCheckFailed}
	x.approve()
	w, out := watched(x)
	w.round()
	jobs := len(x.jobs)
	if _, ok := x.labels[labelBlocked]; !ok {
		t.Fatalf("not blocked:\n%s", out)
	}
	w.round()
	if len(x.jobs) != jobs {
		t.Fatal("a blocked issue was tried again")
	}
	delete(x.labels, labelBlocked)
	w.round()
	if x.f.run.Stage != stageMerge || x.f.run.Stop != nil {
		t.Errorf("stopped in %s: %+v", x.f.run.Stage, x.f.run.Stop)
	}
}

func TestWatchAsksAPersonOnce(t *testing.T) {
	x := newWorld(t)
	x.approve()
	x.title = "Something else"
	w, _ := watched(x)
	notes := len(x.notes)
	w.round()
	w.round()
	if len(x.notes) != notes+1 {
		t.Fatalf("got %d comments", len(x.notes)-notes)
	}
	if body := fmt.Sprint(x.notes[notes]["body"]); !strings.Contains(body, "undo the edit") || strings.Contains(body, x.w.Root) {
		t.Errorf("got comment %q", body)
	}
	x.title = "Add due dates!"
	w.round()
	if x.f.run.Stage != stageMerge {
		t.Errorf("stopped in %s", x.f.run.Stage)
	}
}

func TestWatchPausesAfterAFailure(t *testing.T) {
	x := newWorld(t)
	x.checks["api"] = []error{errors.New("no network"), errors.New("no network")}
	x.approve()
	w, _ := watched(x)
	w.round()
	jobs := len(x.jobs)
	w.round()
	if len(x.jobs) != jobs {
		t.Fatal("it did not pause")
	}
	for i, want := range []time.Duration{2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, maxPause, maxPause} {
		if got := w.pause(1); got != want {
			t.Errorf("pause %d is %s, want %s", i+2, got, want)
		}
	}
}

func TestWatchStopsSpendingOnAgentsThatKeepFailing(t *testing.T) {
	x := newWorld(t)
	x.label(labelPlan, "owner")
	x.plan = Plan{} // not usable, but paid for
	for range maxFailures {
		if _, ok := x.labels[labelBlocked]; ok {
			t.Fatal("blocked too early")
		}
		w, _ := watched(x) // a restart does not forget
		w.round()
	}
	if _, ok := x.labels[labelBlocked]; !ok {
		t.Error("the issue should be labelled")
	}
}

func TestAnAnswerCountsEvenWhenThePlanWasApprovedToo(t *testing.T) {
	x := newWorld(t)
	x.plan.Questions = []string{"Which time zone?"}
	x.approve()
	x.note("owner", "UTC")
	x.plan.Questions = nil
	x.run(stageApproval)
	if _, ok := x.labels[labelApproved]; ok || len(x.jobs) != 2 {
		t.Error("there should be a new plan, without the approval of the old one")
	}
}

func TestWhatPeopleDoWithPullRequestsIsRecorded(t *testing.T) {
	x := newWorld(t)
	x.approve()
	x.run(stageMerge)
	r := x.f.run
	if r.StartedAt.IsZero() || r.PublishedAt.IsZero() || r.Seconds[stageBuild] <= 0 {
		t.Errorf("got records %+v", r.Records)
	}
	pr := func(i int, state, more, reviews string) {
		repo := r.Repos[i]
		x.prs[repo.PR] = state
		x.pr = map[string]string{repo.PR: fmt.Sprintf(`{"state":%q,"commits":[{"oid":%q}%s],"reviews":[%s]}`, state, repo.Commit, more, reviews)}
	}
	outcome := func(i int) Outcome { return x.f.run.Repos[i].Outcome }

	pr(0, "OPEN", `,{"oid":"x","messageHeadline":"Merge branch 'main' into factory/7"}`, `{"state":"CHANGES_REQUESTED","author":{"login":"stranger"}}`)
	x.run(stageMerge)
	if got := outcome(0); got != (Outcome{State: prOpen}) {
		t.Errorf("got %+v", got)
	}
	pr(0, "MERGED", `,{"oid":"x","messageHeadline":"Rename it"}`, `{"state":"CHANGES_REQUESTED","author":{"login":"owner"}}`)
	x.run(stageMerge)
	if got := outcome(0); got != (Outcome{prMerged, true, true}) {
		t.Errorf("got %+v", got)
	}
	pr(1, "CLOSED", "", "")
	x.fails("closed without merging")
	if got := outcome(1); got.State != prClosed {
		t.Errorf("got %+v", got)
	}

	runs, err := x.w.savedRuns()
	if err != nil || len(runs) != 1 {
		t.Fatal(runs, err)
	}
	var out bytes.Buffer
	if err := printRuns(&out, runs, nil, true); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Needs you", "closed without merging", "1 merged, 0 of them as they were; 1 closed", "1 changed by someone; 1 with changes requested"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("%q is missing in\n%s", want, &out)
		}
	}
}

func TestRetriesAreCounted(t *testing.T) {
	x := newWorld(t)
	x.checks["api"] = []error{errCheckFailed}
	x.found["review"] = [][]Finding{{{Repo: "web", Severity: severityBlocking, Problem: "wrong"}}}
	first := true
	x.verify = func(string, map[string]Source) error {
		if first {
			first = false
			return failure
		}
		return nil
	}
	x.approve()
	x.run(stageMerge)
	if got := x.f.run.Retries; got != (Retries{Checks: 1, SystemTests: 1, Rounds: 1}) {
		t.Errorf("got %+v", got)
	}
}

func TestCandidates(t *testing.T) {
	x := newWorld(t)
	x.approve()
	x.run(stageMerge)
	gh := func(context.Context, string, ...string) (string, error) {
		return `[{"number":9,"title":"b","labels":[{"name":"factory:blocked"}]},{"number":3,"title":"a","labels":[]}]`, nil
	}
	got, err := x.w.candidates(context.Background(), "acme/x", gh)
	want := []candidate{{3, "a", false}, {9, "b", true}, {7, "Add due dates!", false}}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("got %v, %v", got, err)
	}
}

func TestLocks(t *testing.T) {
	w := &Workspace{Root: t.TempDir()}
	ctx := context.Background()
	one, err := w.lock(ctx, "a", "b")
	if err != nil {
		t.Fatal(err)
	}
	two, err := w.lock(ctx, "a", "b")
	if err != nil {
		t.Fatal(err)
	}
	defer two()
	short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	if _, err := w.lock(short, "a", "b"); err == nil {
		t.Fatal("two locks were given out three times")
	}
	path := filepath.Join(w.factoryDir(), "locks", "a")
	if _, err := os.Stat("/proc/locks"); err == nil {
		if locked, err := isLocked(path); err != nil || !locked {
			t.Error("a is locked", err)
		}
	}
	one()
	if locked, _ := isLocked(path); locked {
		t.Error("a is not locked any more")
	}
}
