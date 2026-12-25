package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseSources(t *testing.T) {
	w, api := newWorkspace(t)
	w.Services = append(w.Services, Service{Name: "web", Directory: "not-cloned", Image: "example/web"})

	sources, err := w.parseSources([]string{"api=local"})
	if err != nil {
		t.Fatal(err)
	}
	if got := sources["api"].Choice; got != (Choice{Path: api.Directory}) {
		t.Errorf("api: got %+v", got)
	}
	if got, ok := sources["web"]; !ok || got.Choice != (Choice{}) {
		t.Errorf("a service that is not named should run the published image, got %+v", got)
	}
	for _, args := range [][]string{{"api"}, {"nope=local"}, {"api=nope"}, {"api=local", "api=container"}} {
		if _, err := w.parseSources(args); err == nil {
			t.Errorf("parseSources(%q) should fail", args)
		}
	}
}

func TestCopyCheckoutTakesUncommittedChangesButNotIgnoredFiles(t *testing.T) {
	w, s := newWorkspace(t)
	repo := w.abs(s.Directory)
	write := func(name, content string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(".gitignore", "ignored\n", 0o644)
	write("changed", "old", 0o644)
	write("deleted", "", 0o644)
	git(t, repo, "add", "-A")
	write("changed", "new", 0o644)
	write("ignored", "", 0o644)
	write("untracked script", "", 0o755)
	if err := os.Remove(filepath.Join(repo, "deleted")); err != nil {
		t.Fatal(err)
	}

	to := filepath.Join(t.TempDir(), "copy")
	if err := copyCheckout(context.Background(), repo, to); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(to, "changed")); string(data) != "new" {
		t.Errorf("changed: got %q", data)
	}
	if info, err := os.Stat(filepath.Join(to, "untracked script")); err != nil || info.Mode().Perm()&0o100 == 0 {
		t.Errorf("untracked script: got %v, %v", info, err)
	}
	for _, name := range []string{"ignored", "deleted", ".git"} {
		if _, err := os.Stat(filepath.Join(to, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s should not be copied", name)
		}
	}
}

func TestTwoStacksGetDifferentPorts(t *testing.T) {
	w := &Workspace{Services: []Service{{Name: "api", Port: 5210}}}
	first, release, err := w.reservePorts()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	second, release, err := w.reservePorts()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if first == second {
		t.Fatalf("both got offset %d", first)
	}
}

func TestStoppingAnAppHostThatAlreadyStopped(t *testing.T) {
	// There is no AppHost here, so `dotnet run` fails right away, as does a machine without dotnet.
	w := &Workspace{Root: t.TempDir(), Stack: "test"}
	cmd, exited, err := w.startAppHost(os.Environ(), nil)
	if err != nil {
		t.Skip(err)
	}
	if err := w.waitHealthy(context.Background(), exited); err != nil {
		t.Fatal(err) // no services, nothing to wait for
	}
	<-exited
	done := make(chan struct{})
	go func() { stopAppHost(cmd, exited); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("still waiting")
	}
}

func TestParseEndpoint(t *testing.T) {
	network, url, err := parseEndpoint([]byte(`{"Networks":{"bridge":{"Aliases":null},"stack":{"Aliases":["web","web.dev.internal"]}},
		"Ports":{"8080/tcp":[{"HostPort":"63019"}],"9000/tcp":null}}`), "web")
	if err != nil || network != "stack" || url != "http://web:8080" {
		t.Errorf("got %q, %q, %v", network, url, err)
	}
	if _, _, err := parseEndpoint([]byte(`{"Networks":{},"Ports":{}}`), "web"); err == nil {
		t.Error("no network should fail")
	}
}

func TestCopyCheckoutOfAnExportedCommit(t *testing.T) {
	from, to := t.TempDir(), t.TempDir()
	put(t, from, "e2e/run", "x")
	if err := os.Symlink("/etc/passwd", filepath.Join(from, "link")); err != nil {
		t.Fatal(err)
	}
	if err := copyCheckout(context.Background(), from, to); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(to, "e2e/run")); err != nil {
		t.Error(err)
	}
	if _, err := os.Lstat(filepath.Join(to, "link")); err == nil {
		t.Error("links should not be copied")
	}
}
