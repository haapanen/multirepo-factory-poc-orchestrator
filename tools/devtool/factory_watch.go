package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"
)

// watch does what `run` does, for every labelled issue, without anyone looking.

const (
	parallelIssues = 2
	watchInterval  = time.Minute
	// After a failure that may pass, such as no network. The pause doubles each time.
	maxPause = 30 * time.Minute
	// Agents that failed in a row in one stage. Each costs money, so then a person has to look.
	maxFailures = 3
)

var errBusy = errors.New("already being worked on")

func (w *Workspace) factoryDir() string { return filepath.Join(w.Root, ".devtool", "factory") }

func watchCommand(w *Workspace) *cobra.Command {
	return &cobra.Command{
		Use:   "watch",
		Short: "Work on every labelled issue, until you stop it",
		Long: "Does what `run` does for every open issue with the label " + labelPlan + ", at most " + strconv.Itoa(parallelIssues) + " at the same time.\n" +
			"An issue that waits for you does not take one of those places. Stop it with Ctrl+C; it continues where\n" +
			"it was when you start it again. It leaves issues labelled " + labelBlocked + " alone until you remove that label.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			for _, tool := range []string{"gh", "claude", "docker", "bwrap", "socat"} {
				if _, err := exec.LookPath(tool); err != nil {
					return fmt.Errorf("%s is not installed", tool)
				}
			}
			slug, err := repoSlug(w.Root)
			if err != nil {
				return err
			}
			lock, err := w.lockNow("watch")
			if err != nil {
				return err
			}
			if lock == nil {
				return errors.New("watch is already running")
			}
			defer lock.Close()

			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			x := newWatcher(os.Stdout,
				func(ctx context.Context) ([]candidate, error) { return w.candidates(ctx, slug, ghCommand) },
				func(issue int) (*factory, func(), error) { return openFactory(w, issue) })
			fmt.Printf("Watching %s for issues labelled %s. Stop with Ctrl+C.\n", slug, labelPlan)
			for ctx.Err() == nil {
				x.tick(ctx)
				select {
				case <-ctx.Done():
				case <-time.After(watchInterval):
				}
			}
			fmt.Println("Stopping...")
			x.wg.Wait()
			return nil
		},
	}
}

// candidate is an issue there may be something to do for.
type candidate struct {
	Number  int
	Title   string
	Blocked bool
}

// candidates are the open issues with the label, and those whose pull requests still have to be followed.
func (w *Workspace) candidates(ctx context.Context, slug string, gh func(context.Context, string, ...string) (string, error)) ([]candidate, error) {
	out, err := gh(ctx, "", "issue", "list", "-R", slug, "--label", labelPlan, "--state", "open", "--limit", "200", "--json", "number,title,labels")
	if err != nil {
		return nil, err
	}
	var issues []struct {
		Number int
		Title  string
		Labels []struct{ Name string }
	}
	if err := json.Unmarshal([]byte(out), &issues); err != nil {
		return nil, err
	}
	var found []candidate
	seen := map[int]bool{}
	for i := len(issues) - 1; i >= 0; i-- { // newest first, and the oldest should get a place first
		c := candidate{Number: issues[i].Number, Title: issues[i].Title}
		for _, l := range issues[i].Labels {
			c.Blocked = c.Blocked || l.Name == labelBlocked
		}
		seen[c.Number] = true
		found = append(found, c)
	}
	runs, err := w.savedRuns()
	for _, r := range runs {
		if r.Stage == stageMerge && !seen[r.Issue.Number] {
			found = append(found, candidate{Number: r.Issue.Number, Title: r.Issue.Title})
		}
	}
	return found, err
}

type watcher struct {
	out    *lines
	list   func(ctx context.Context) ([]candidate, error)
	open   func(issue int) (*factory, func(), error)
	places chan struct{}
	wg     sync.WaitGroup

	mu     sync.Mutex
	active map[int]bool
	pauses map[int]pause
	said   map[int]string // what was printed last while waiting for a person; 0 is for watch itself
}

type pause struct {
	length time.Duration
	until  time.Time
}

func newWatcher(out io.Writer, list func(context.Context) ([]candidate, error), open func(int) (*factory, func(), error)) *watcher {
	return &watcher{out: &lines{to: out}, list: list, open: open, places: make(chan struct{}, parallelIssues),
		active: map[int]bool{}, pauses: map[int]pause{}, said: map[int]string{}}
}

// tick starts work on every issue that nobody is working on. It does not wait for it.
func (x *watcher) tick(ctx context.Context) {
	// From before the list: an issue that stops in between may have been listed without its new label.
	x.mu.Lock()
	active := map[int]bool{}
	for issue := range x.active {
		active[issue] = true
	}
	x.mu.Unlock()

	found, err := x.list(ctx)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		x.once(0, warnStyle.Render("Could not list the issues, trying again: "+firstLine(err.Error()))+"\n")
	} else {
		x.once(0, "")
	}
	for _, c := range found {
		x.mu.Lock()
		skip := c.Blocked || active[c.Number] || time.Now().Before(x.pauses[c.Number].until)
		if !skip {
			x.active[c.Number] = true
		}
		x.mu.Unlock()
		if skip {
			continue
		}
		x.wg.Add(1)
		go func() {
			defer x.wg.Done()
			defer func() {
				x.mu.Lock()
				defer x.mu.Unlock()
				delete(x.active, c.Number)
			}()
			x.attempt(ctx, c)
		}()
	}
}

// attempt works on an issue until it needs a person or fails.
func (x *watcher) attempt(ctx context.Context, c candidate) {
	f, release, err := x.open(c.Number)
	if err != nil {
		x.once(c.Number, fmt.Sprintf("#%d %v\n", c.Number, err))
		return
	}
	defer release()
	if s := f.run.Stop; s != nil && s.Blocked {
		if !s.Posted { // so nobody could have removed the label
			_ = f.change(func() { s.Posted = f.reportBlocked(ctx, s.Reason) })
			return
		}
		_ = f.change(func() { f.run.Stop = nil })
	}

	// What it says while nothing happens is the same every time, so print it only when it changes.
	var quiet bytes.Buffer
	held := false
	f.unattended, f.idle = true, &quiet
	loud := &lines{to: x.out, prefix: func() string { return x.prefix(c.Number) }}
	defer func() {
		if held {
			<-x.places
		}
	}()
	f.place = func(ctx context.Context) error {
		f.out = loud
		if held {
			return nil
		}
		select {
		case x.places <- struct{}{}:
		default:
			if f.run.Issue.Title == "" {
				f.run.Issue.Title = c.Title // for status; planning takes its own snapshot
			}
			if err := f.change(func() { f.run.Queued = true }); err != nil {
				return err
			}
			x.print(c.Number, "Waiting for a place\n")
			select {
			case x.places <- struct{}{}:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		held = true
		return f.change(func() { f.run.Queued = false })
	}

	cost := f.run.cost()
	err = f.work(ctx)
	if errors.Is(err, errStopped) {
		return
	}
	var b blocked
	var n needsPerson
	if err != nil && !errors.As(err, &b) && !errors.As(err, &n) {
		if f.run.cost() > cost || errors.Is(err, errNoAnswer) {
			if e := f.change(func() { f.run.Failures++ }); e != nil {
				err = errors.Join(err, e)
			}
			if f.run.Failures >= maxFailures {
				err = f.stopped(ctx, blocked{fmt.Errorf("agents failed %d times in a row\n\n%w", maxFailures, err)})
				_ = f.change(func() { f.run.Failures = 0 }) // removing the label is a new chance
				x.print(c.Number, err.Error()+"\n")
				return
			}
		}
		wait := x.pause(c.Number)
		x.print(c.Number, warnStyle.Render(fmt.Sprintf("%s (trying again in %s)", tail(err.Error(), 2000), wait))+"\n")
		return
	}
	x.mu.Lock()
	delete(x.pauses, c.Number)
	x.mu.Unlock()
	text := quiet.String()
	if err != nil {
		text += tail(err.Error(), 2000) + "\n"
	}
	if text != "" {
		var b strings.Builder
		for line := range strings.Lines(text) {
			b.WriteString("#" + strconv.Itoa(c.Number) + " " + line)
		}
		x.once(c.Number, b.String())
	}
}

func (x *watcher) pause(issue int) time.Duration {
	x.mu.Lock()
	defer x.mu.Unlock()
	length := min(max(2*x.pauses[issue].length, watchInterval), maxPause)
	x.pauses[issue] = pause{length, time.Now().Add(length)}
	return length
}

func (x *watcher) prefix(issue int) string {
	return fmt.Sprintf("%s #%d ", time.Now().Format("15:04"), issue)
}

func (x *watcher) print(issue int, text string) {
	fmt.Fprint(&lines{to: x.out, prefix: func() string { return x.prefix(issue) }}, text)
}

// once prints text unless it was the last thing said this way about the issue.
func (x *watcher) once(issue int, text string) {
	x.mu.Lock()
	same := x.said[issue] == text
	x.said[issue] = text
	x.mu.Unlock()
	if !same && text != "" {
		fmt.Fprint(x.out, text)
	}
}

// lines writes whole texts from several goroutines, optionally with something in front of each line.
type lines struct {
	mu     sync.Mutex
	to     io.Writer
	prefix func() string
}

func (l *lines) Write(p []byte) (int, error) {
	text := p
	if l.prefix != nil {
		var b bytes.Buffer
		for line := range bytes.Lines(p) {
			b.WriteString(l.prefix())
			b.Write(line)
		}
		text = b.Bytes()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_, err := l.to.Write(text)
	return len(p), err
}

// --- locks ---

// tryLock returns nil when another process, or another part of this one, has the lock. Closing the file releases it.
func tryLock(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		return file, nil
	}
	file.Close()
	if errors.Is(err, syscall.EWOULDBLOCK) {
		err = nil
	}
	return nil, err
}

func (w *Workspace) lockNow(name string) (*os.File, error) {
	return tryLock(filepath.Join(w.factoryDir(), "locks", name))
}

// lock waits for any one of the named locks. They also count for factories in other terminals.
func (w *Workspace) lock(ctx context.Context, names ...string) (unlock func(), err error) {
	for {
		for _, name := range names {
			file, err := w.lockNow(name)
			if err != nil {
				return nil, err
			}
			if file != nil {
				return func() { file.Close() }, nil
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}
