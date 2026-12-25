package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// preflight checks everything the AppHost needs for the current choices, so problems surface as one
// clear message instead of a failed resource in the dashboard. It returns the environment to use.
func (w *Workspace) preflight() ([]string, error) {
	if err := exec.Command("docker", "info").Run(); err != nil {
		return nil, errors.New("docker is not reachable; is Docker running?")
	}
	choices, err := w.readState()
	if err != nil {
		return nil, err
	}

	env := os.Environ()
	for _, s := range w.Services {
		choice := choices[s.Name]
		if choice.Path == "" {
			if err := ensureImage(s, choice); err != nil {
				return nil, err
			}
			continue
		}
		path := w.abs(choice.Path)
		if !isDir(path) {
			return nil, fmt.Errorf("%s is set to run from %s, which does not exist; pick another source with ./devtool", s.Name, path)
		}
		nodeDir, err := findNode(path)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", s.Name, err)
		}
		if nodeDir != "" {
			env = append(env, "PATH="+nodeDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		}
	}
	return env, nil
}

func ensureImage(s Service, choice Choice) error {
	tag := choice.Tag
	if tag == "" {
		tag = defaultTag
	}
	image := s.Image + ":" + tag
	if exec.Command("docker", "image", "inspect", image).Run() == nil {
		return nil
	}
	if err := run("docker", "pull", image); err != nil {
		return fmt.Errorf("cannot pull %s; build it from a checkout with: ./devtool build %s --tag %s", image, s.Name, tag)
	}
	return nil
}

// findNode returns the directory to put first on PATH so that node matches the checkout's .nvmrc,
// or "" when there is no .nvmrc or the node already on PATH matches.
func findNode(checkout string) (string, error) {
	data, err := os.ReadFile(filepath.Join(checkout, ".nvmrc"))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	want := strings.TrimPrefix(strings.TrimSpace(string(data)), "v")
	if out, err := exec.Command("node", "--version").Output(); err == nil && versionMatches(string(out), want) {
		return "", nil
	}

	nvm := os.Getenv("NVM_DIR")
	if nvm == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		nvm = filepath.Join(home, ".nvm")
	}
	installed, err := filepath.Glob(filepath.Join(nvm, "versions", "node", "v*"))
	if err != nil {
		return "", err
	}
	best := ""
	for _, dir := range installed {
		if versionMatches(filepath.Base(dir), want) && (best == "" || versionLess(filepath.Base(best), filepath.Base(dir))) {
			best = dir
		}
	}
	if best == "" {
		return "", fmt.Errorf("needs Node %s; install it with: nvm install %s", want, want)
	}
	return filepath.Join(best, "bin"), nil
}

// versionMatches reports whether version (v24.1.0) falls under want (24, 24.1 or 24.1.0).
func versionMatches(version, want string) bool {
	return strings.HasPrefix(strings.TrimPrefix(strings.TrimSpace(version), "v")+".", want+".")
}

func versionLess(a, b string) bool {
	as, bs := strings.Split(strings.TrimPrefix(a, "v"), "."), strings.Split(strings.TrimPrefix(b, "v"), ".")
	for i := range min(len(as), len(bs)) {
		x, _ := strconv.Atoi(as[i])
		y, _ := strconv.Atoi(bs[i])
		if x != y {
			return x < y
		}
	}
	return len(as) < len(bs)
}
