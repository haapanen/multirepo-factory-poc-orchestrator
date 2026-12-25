package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The repositories are public, so anyone can write issues and comments. Only what people with write access
// approved is used.

// commentMarker recognizes the factory's own comments, which are posted from the user's account.
const commentMarker = "<!-- devtool factory -->"

type Issue struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	URL    string `json:"url"`
}

type Comment struct {
	Author string
	Body   string
	At     time.Time
}

func ghCommand(ctx context.Context, stdin string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "gh", args...)
	cmd.Stdin = strings.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("gh %s: %w: %s", strings.Join(args[:min(2, len(args))], " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

func (f *factory) fetchIssue(ctx context.Context, number int) (issue Issue, labels []string, open bool, err error) {
	out, err := f.gh(ctx, "", "issue", "view", strconv.Itoa(number), "-R", f.slug, "--json", "number,title,body,url,state,labels")
	if err != nil {
		return
	}
	var data struct {
		Issue
		State  string
		Labels []struct{ Name string }
	}
	if err = json.Unmarshal([]byte(out), &data); err != nil {
		return
	}
	for _, l := range data.Labels {
		labels = append(labels, l.Name)
	}
	return data.Issue, labels, data.State == "OPEN", nil
}

// approvedIssue returns the issue if a person with write access labelled it and its text has not changed since.
func (f *factory) approvedIssue(ctx context.Context, number int) (Issue, error) {
	issue, labels, open, err := f.fetchIssue(ctx, number)
	if err != nil {
		return Issue{}, err
	}
	if !open {
		return Issue{}, fmt.Errorf("issue %d is closed", number)
	}
	if !slices.Contains(labels, labelPlan) {
		return Issue{}, fmt.Errorf("add the label %s to %s first", labelPlan, issue.URL)
	}
	labelled, changed, err := f.history(ctx, number, labelPlan)
	if err != nil {
		return Issue{}, err
	}
	if labelled.IsZero() {
		return Issue{}, askPerson("%s was not added by someone with write access", labelPlan)
	}
	if changed.After(labelled) {
		return Issue{}, askPerson("issue %d was edited after it was labelled; read it again, then remove and add %s", number, labelPlan)
	}
	return issue, nil
}

// checkUnchanged stops a run when the issue no longer says what it was planned from.
func (f *factory) checkUnchanged(ctx context.Context) error {
	issue, labels, open, err := f.fetchIssue(ctx, f.run.Issue.Number)
	if err != nil {
		return err
	}
	if !open {
		return fmt.Errorf("issue %d was closed", issue.Number)
	}
	if issue.Title != f.run.Issue.Title || issue.Body != f.run.Issue.Body {
		return needsPerson{
			fmt.Errorf("issue %d was edited since it was planned; delete %s to start over", issue.Number, f.runFile()),
			fmt.Sprintf("issue %d was edited since it was planned; undo the edit, or delete the saved run on the machine that runs the factory to start over", issue.Number)}
	}
	if !slices.Contains(labels, labelBlocked) {
		return nil
	}
	if f.unattended {
		return needsPerson{err: fmt.Errorf("someone added %s; remove it to continue", labelBlocked)}
	}
	return f.removeLabel(ctx, labelBlocked) // trying again
}

// removeLabel removes a label from the issue if it is there.
func (f *factory) removeLabel(ctx context.Context, label string) error {
	_, labels, _, err := f.fetchIssue(ctx, f.run.Issue.Number)
	if err == nil && slices.Contains(labels, label) {
		_, err = f.gh(ctx, "", "issue", "edit", strconv.Itoa(f.run.Issue.Number), "-R", f.slug, "--remove-label", label)
	}
	return err
}

// labelledSince reports whether someone with write access added a label after t, and it is still there.
func (f *factory) labelledSince(ctx context.Context, label string, t time.Time) (bool, error) {
	_, labels, _, err := f.fetchIssue(ctx, f.run.Issue.Number)
	if err != nil || !slices.Contains(labels, label) {
		return false, err
	}
	at, _, err := f.history(ctx, f.run.Issue.Number, label)
	return at.After(t), err
}

// history returns when the label was last added, by someone with write access, and when the issue's text last
// changed. Zero means never.
func (f *factory) history(ctx context.Context, number int, label string) (labelled, changed time.Time, err error) {
	out, err := f.gh(ctx, "", "api", "--paginate", fmt.Sprintf("repos/%s/issues/%d/timeline?per_page=100", f.slug, number),
		"--jq", ".[] | select(.event == \"labeled\" or .event == \"renamed\") | {event, label: .label.name, actor: .actor.login, at: .created_at}")
	if err != nil {
		return
	}
	var actor string
	err = decodeEach(out, func(e struct {
		Event, Label, Actor string
		At                  time.Time
	}) {
		switch {
		case e.Event == "labeled" && e.Label == label:
			labelled, actor = e.At, e.Actor
		case e.Event == "renamed":
			changed = e.At
		}
	})
	if err != nil {
		return
	}
	if !labelled.IsZero() {
		trusted, err := f.canWrite(ctx, actor)
		if err != nil {
			return time.Time{}, time.Time{}, err
		}
		if !trusted {
			labelled = time.Time{}
		}
	}

	owner, name, _ := strings.Cut(f.slug, "/")
	out, err = f.gh(ctx, "", "api", "graphql",
		"-f", "query=query($owner:String!,$name:String!,$number:Int!){repository(owner:$owner,name:$name){issue(number:$number){lastEditedAt}}}",
		"-f", "owner="+owner, "-f", "name="+name, "-F", "number="+strconv.Itoa(number),
		"--jq", ".data.repository.issue.lastEditedAt // empty")
	if err != nil {
		return
	}
	if out = strings.TrimSpace(out); out != "" {
		edited, err := time.Parse(time.RFC3339, out)
		if err != nil {
			return time.Time{}, time.Time{}, err
		}
		if edited.After(changed) {
			changed = edited
		}
	}
	return labelled, changed, nil
}

func (f *factory) canWrite(ctx context.Context, user string) (bool, error) {
	out, err := f.gh(ctx, "", "api", fmt.Sprintf("repos/%s/collaborators/%s/permission", f.slug, user), "--jq", ".permission")
	if err != nil {
		return false, err
	}
	permission := strings.TrimSpace(out)
	return permission == "admin" || permission == "write", nil
}

// trustedComments returns comments after t from people with write access, without the factory's own.
func (f *factory) trustedComments(ctx context.Context, t time.Time) ([]Comment, error) {
	out, err := f.gh(ctx, "", "api", "--paginate", fmt.Sprintf("repos/%s/issues/%d/comments?per_page=100", f.slug, f.run.Issue.Number),
		"--jq", ".[] | {author: .user.login, body, at: .created_at}")
	if err != nil {
		return nil, err
	}
	var all, trusted []Comment
	if err := decodeEach(out, func(c Comment) { all = append(all, c) }); err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for _, c := range all {
		if !c.At.After(t) || strings.Contains(c.Body, commentMarker) {
			continue
		}
		ok, seen := known[c.Author]
		if !seen {
			if ok, err = f.canWrite(ctx, c.Author); err != nil {
				return nil, err
			}
			known[c.Author] = ok
		}
		if ok {
			trusted = append(trusted, c)
		}
	}
	return trusted, nil
}

// comment posts on the issue and returns GitHub's time of posting.
func (f *factory) comment(ctx context.Context, body string) (time.Time, error) {
	payload, err := json.Marshal(map[string]string{"body": commentMarker + "\n" + body})
	if err != nil {
		return time.Time{}, err
	}
	out, err := f.gh(ctx, string(payload), "api", fmt.Sprintf("repos/%s/issues/%d/comments", f.slug, f.run.Issue.Number), "--input", "-", "--jq", ".created_at")
	if err != nil {
		return time.Time{}, err
	}
	return time.Parse(time.RFC3339, strings.TrimSpace(out))
}

// decodeEach decodes a stream of JSON values, as gh prints with --jq '.[]'.
func decodeEach[T any](stream string, do func(T)) error {
	decoder := json.NewDecoder(strings.NewReader(stream))
	for {
		var v T
		if err := decoder.Decode(&v); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		do(v)
	}
}
