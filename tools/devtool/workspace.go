package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Service is one entry of services.json, which is shared by the team.
type Service struct {
	Name      string `json:"name"`
	Repo      string `json:"repo"`
	Directory string `json:"directory"` // main checkout, relative to the orchestrator
	Image     string `json:"image"`
	Port      int    `json:"port"` // fixed local port, 0 when the service has none
}

// Choice is where one service runs from: a local checkout when Path is set, otherwise an image.
type Choice struct {
	Path string `json:"path,omitempty"` // relative to the orchestrator
	Tag  string `json:"tag,omitempty"`
}

type stateFile struct {
	Services map[string]Choice `json:"services"`
}

// Workspace is the orchestrator checkout. The AppHost reads the same two files.
type Workspace struct {
	Root     string
	Services []Service
	E2E      E2E

	// Set for a temporary stack, which can run next to the one from `up`.
	Stack      string
	PortOffset int
}

// E2E is how to test the running system. The command gets the address of Service in BASE_URL.
type E2E struct {
	Command string `json:"command"` // relative to the orchestrator
	Service string `json:"service"`
	Tests   string `json:"tests"` // pattern of the files an agent may change to add tests
}

const defaultTag = "latest"

func openWorkspace() (*Workspace, error) {
	root := os.Getenv("DEVTOOL_ROOT")
	if root == "" {
		return nil, errors.New("DEVTOOL_ROOT is not set; run devtool through the ./devtool script")
	}
	data, err := os.ReadFile(filepath.Join(root, "services.json"))
	if err != nil {
		return nil, err
	}
	var file struct {
		Services []Service
		E2E      E2E
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("services.json: %w", err)
	}
	return &Workspace{Root: root, Services: file.Services, E2E: file.E2E}, nil
}

func (w *Workspace) service(name string) (Service, error) {
	var names []string
	for _, s := range w.Services {
		if s.Name == name {
			return s, nil
		}
		names = append(names, s.Name)
	}
	return Service{}, fmt.Errorf("unknown service %q (have: %s)", name, strings.Join(names, ", "))
}

// abs resolves a path stored relative to the orchestrator.
func (w *Workspace) abs(path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(w.Root, path)
}

func (w *Workspace) statePath() string { return filepath.Join(w.Root, ".devtool", "state.json") }

func (w *Workspace) readState() (map[string]Choice, error) {
	data, err := os.ReadFile(w.statePath())
	if errors.Is(err, os.ErrNotExist) {
		return map[string]Choice{}, nil
	}
	if err != nil {
		return nil, err
	}
	var state stateFile
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("%s: %w", w.statePath(), err)
	}
	if state.Services == nil {
		state.Services = map[string]Choice{}
	}
	return state.Services, nil
}

func (w *Workspace) writeState(choices map[string]Choice) error {
	data, err := json.MarshalIndent(stateFile{choices}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(w.statePath()), 0o755); err != nil {
		return err
	}
	// Rename, so `devtool up` never sees a half-written file.
	tmp := w.statePath() + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, w.statePath())
}

// Source is something a service can run from, as shown to the user.
type Source struct {
	Name   string // what the user types: "container", "container:pr-12", "local" or a worktree name
	Detail string // image reference or directory
	Branch string
	Choice Choice
}

// sources lists what a service can run from right now: the image, then its checkouts.
func (w *Workspace) sources(s Service, current Choice) ([]Source, error) {
	sources := []Source{containerSource(s, defaultTag)}
	if current.Path == "" && current.Tag != "" && current.Tag != defaultTag {
		sources = append(sources, containerSource(s, current.Tag))
	}

	main := w.abs(s.Directory)
	if !isDir(main) {
		return sources, nil
	}
	worktrees, err := listWorktrees(main)
	if err != nil {
		return nil, err
	}
	for i, wt := range worktrees {
		if !isDir(wt.Path) {
			continue // deleted by hand, not pruned yet
		}
		rel, err := filepath.Rel(w.Root, wt.Path)
		if err != nil {
			rel = wt.Path
		}
		name := "local" // git lists the main checkout first
		if i > 0 {
			name = worktreeName(main, wt.Path)
		}
		sources = append(sources, Source{Name: name, Detail: rel, Branch: wt.Branch, Choice: Choice{Path: rel}})
	}
	return sources, nil
}

func containerSource(s Service, tag string) Source {
	src := Source{Name: "container", Detail: s.Image + ":" + tag}
	if tag != defaultTag {
		src.Name += ":" + tag
		src.Choice.Tag = tag
	}
	return src
}

// worktreeName shortens ../multirepo-factory-poc-api-hotfix to "hotfix".
func worktreeName(main, path string) string {
	base := filepath.Base(path)
	if short, ok := strings.CutPrefix(base, filepath.Base(main)+"-"); ok && short != "" {
		return short
	}
	return base
}

// findSource resolves what the user typed. Worktrees also match by directory or branch name.
func (w *Workspace) findSource(s Service, query string) (Source, error) {
	if tag, ok := strings.CutPrefix(query, "container:"); ok {
		if tag == "" {
			return Source{}, errors.New("missing tag after \"container:\"")
		}
		return containerSource(s, tag), nil
	}
	sources, err := w.sources(s, Choice{})
	if err != nil {
		return Source{}, err
	}
	for _, src := range sources {
		if src.Name == query {
			return src, nil
		}
	}
	var names []string
	for _, src := range sources {
		if src.Choice.Path != "" && (filepath.Base(src.Detail) == query || src.Branch == query) {
			return src, nil
		}
		names = append(names, src.Name)
	}
	if query == "local" {
		return Source{}, fmt.Errorf("%s is not cloned; run: ./devtool clone %s", s.Name, s.Name)
	}
	return Source{}, fmt.Errorf("%s has no source %q (have: %s)", s.Name, query, strings.Join(names, ", "))
}

// currentSource describes the saved choice, even when its checkout has since disappeared.
func currentSource(s Service, sources []Source, choice Choice) (src Source, missing bool) {
	for _, src := range sources {
		if src.Choice == choice {
			return src, false
		}
	}
	return Source{Name: filepath.Base(choice.Path), Detail: choice.Path, Choice: choice}, true
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
