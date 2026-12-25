package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"
)

const (
	startTimeout = 5 * time.Minute
	e2eTimeout   = 10 * time.Minute
	// Normally a few seconds.
	removalTimeout = time.Minute

	// Ports of AppHost/Properties/launchSettings.json: dashboard, telemetry and resource service.
	dashboardPort = 15200
	otlpPort      = 15201
	resourcePort  = 15202
)

func verifyCommand(w *Workspace) *cobra.Command {
	return &cobra.Command{
		Use:   "verify [service=source]...",
		Short: "Run the end-to-end tests on a temporary stack",
		Long: "Runs the end-to-end tests on a temporary stack with its own ports and an empty database, then removes it.\n" +
			"It can run next to `devtool up`. Services not named run the newest published image. Checkouts are\n" +
			"built into an image first, uncommitted changes included. Logs are kept in .devtool/verify.",
		Example: `  devtool verify                               what is on main everywhere
  devtool verify api=hotfix                    a worktree of the API, the rest from main
  devtool verify api=container:pr-12 frontend=local`,
		RunE: func(cmd *cobra.Command, args []string) error {
			sources, err := w.parseSources(args)
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return w.verify(ctx, sources, w.Root)
		},
	}
}

// parseSources reads "service=source" arguments. Services that are not named get the published image.
func (w *Workspace) parseSources(args []string) (map[string]Source, error) {
	sources := map[string]Source{}
	for _, arg := range args {
		name, query, ok := strings.Cut(arg, "=")
		if !ok {
			return nil, fmt.Errorf("%q should look like service=source, e.g. api=local", arg)
		}
		s, err := w.service(name)
		if err != nil {
			return nil, err
		}
		if _, dup := sources[name]; dup {
			return nil, fmt.Errorf("%s is given twice", name)
		}
		if sources[name], err = w.findSource(s, query); err != nil {
			return nil, err
		}
	}
	for _, s := range w.Services {
		if _, ok := sources[s.Name]; !ok {
			sources[s.Name] = containerSource(s, defaultTag)
		}
	}
	return sources, nil
}

// verify runs the end-to-end tests on a temporary stack made of the given sources. The tests and the AppHost
// come from orchestrator, which is this checkout or a worktree of it.
func (w *Workspace) verify(ctx context.Context, sources map[string]Source, orchestrator string) (err error) {
	target, err := w.service(w.E2E.Service)
	if err != nil {
		return fmt.Errorf("services.json, e2e: %w", err)
	}
	if err := exec.CommandContext(ctx, "docker", "info").Run(); err != nil {
		return errors.New("docker is not reachable; is Docker running?")
	}

	started := time.Now()
	dir, err := w.newRunDir()
	if err != nil {
		return err
	}
	name := "verify-" + filepath.Base(dir)
	fmt.Println(titleStyle.Render("Verifying"))
	for _, s := range w.Services {
		fmt.Printf("  %-20s %s\n", s.Name, sources[s.Name].Name)
	}
	defer func() {
		if ctx.Err() != nil {
			err = errStopped
		}
		if err != nil {
			err = fmt.Errorf("%w\nLogs: %s", err, dir)
			return
		}
		fmt.Printf("Passed in %s. Logs: %s\n", time.Since(started).Round(time.Second), dir)
	}()

	// The stack runs from a copy of the orchestrator. Aspire allows one running instance per AppHost path,
	// and rebuilding the AppHost must not replace files that `up` is using.
	stack := &Workspace{Root: filepath.Join(dir, "orchestrator"), Services: w.Services, E2E: w.E2E, Stack: name}
	defer os.RemoveAll(stack.Root)
	if err := copyCheckout(ctx, orchestrator, stack.Root); err != nil {
		return fmt.Errorf("copying the orchestrator: %w", err)
	}
	// Aspire would apply its fixed ports over the ones in stackEnv, even with --no-launch-profile.
	if err := os.Remove(filepath.Join(stack.Root, "AppHost", "Properties", "launchSettings.json")); err != nil {
		return err
	}

	defer w.removeImages(name)
	fmt.Println("Preparing images...")
	if err := w.prepareImages(ctx, sources, name, dir); err != nil {
		return err
	}
	choices := map[string]Choice{}
	for _, s := range w.Services {
		choices[s.Name] = Choice{Tag: name}
	}
	if err := stack.writeState(choices); err != nil {
		return err
	}

	offset, release, err := w.reservePorts()
	if err != nil {
		return err
	}
	defer release()
	stack.PortOffset = offset

	stackLog, err := os.Create(filepath.Join(dir, "stack.log"))
	if err != nil {
		return err
	}
	defer stackLog.Close()

	fmt.Println("Starting the stack...")
	cmd, exited, err := stack.startAppHost(os.Environ(), stackLog)
	if err != nil {
		return err
	}
	defer func() {
		fmt.Println("Removing the stack...")
		stack.saveLogs(dir)
		networks := stack.networks()
		stopAppHost(cmd, exited)
		if e := stack.awaitRemoval(networks); e != nil {
			err = errors.Join(err, e)
		}
	}()
	if err := stack.waitHealthy(ctx, exited); err != nil {
		return err
	}

	fmt.Println("Running the end-to-end tests...")
	return stack.runE2E(ctx, target, dir)
}

// newRunDir creates .devtool/verify/<time>-<random>. The name also identifies the stack.
func (w *Workspace) newRunDir() (string, error) {
	parent := filepath.Join(w.Root, ".devtool", "verify")
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(parent, time.Now().Format("20060102-150405")+"-")
	if err != nil {
		return "", err
	}
	return dir, os.Chmod(dir, 0o755)
}

// copyCheckout copies the files git knows or would add, so uncommitted changes are included and build
// output is not.
func copyCheckout(ctx context.Context, from, to string) error {
	out, err := exec.CommandContext(ctx, "git", "-C", from, "ls-files", "-z", "--cached", "--others", "--exclude-standard").Output()
	if err != nil {
		return err
	}
	for _, name := range strings.Split(strings.TrimRight(string(out), "\x00"), "\x00") {
		info, err := os.Lstat(filepath.Join(from, name)) // a link could point anywhere, so links are left out
		if errors.Is(err, os.ErrNotExist) {
			continue // deleted, but not committed yet
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(from, name))
		if err != nil {
			return err
		}
		target := filepath.Join(to, name)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(target, data, info.Mode().Perm()); err != nil {
			return err
		}
	}
	return nil
}

// prepareImages gives every service an image with the given tag, all at the same time.
func (w *Workspace) prepareImages(ctx context.Context, sources map[string]Source, tag, dir string) error {
	errs := make([]error, len(w.Services))
	var wg sync.WaitGroup
	for i, s := range w.Services {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = w.prepareImage(ctx, s, sources[s.Name].Choice, s.Image+":"+tag, filepath.Join(dir, "image-"+s.Name+".log"))
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (w *Workspace) prepareImage(ctx context.Context, s Service, choice Choice, target, logPath string) error {
	log, err := os.Create(logPath)
	if err != nil {
		return err
	}
	defer log.Close()
	docker := func(args ...string) error {
		cmd := exec.CommandContext(ctx, "docker", args...)
		cmd.Stdout, cmd.Stderr = log, log
		return cmd.Run()
	}

	if choice.Path != "" {
		if err := docker("build", "--progress=plain", "-t", target, w.abs(choice.Path)); err != nil {
			return fmt.Errorf("building %s failed: %w", s.Name, err)
		}
		return nil
	}

	tag := choice.Tag
	if tag == "" {
		tag = defaultTag
	}
	image := s.Image + ":" + tag
	// Pulled by digest: a local "latest" may be old, and moving that tag would change what `up` runs.
	digest, err := exec.CommandContext(ctx, "docker", "buildx", "imagetools", "inspect", image, "--format", "{{json .Manifest.Digest}}").Output()
	if err == nil {
		pinned := s.Image + "@" + strings.Trim(string(digest), "\"\n")
		if err := docker("pull", pinned); err != nil {
			return fmt.Errorf("pulling %s failed: %w", image, err)
		}
		return docker("tag", pinned, target)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if docker("tag", image, target) != nil {
		return fmt.Errorf("%s was not found, in the registry or locally", image)
	}
	fmt.Println(warnStyle.Render(fmt.Sprintf("  %s is not in the registry, or it cannot be reached; using the local copy", image)))
	return nil
}

func (w *Workspace) removeImages(tag string) {
	for _, s := range w.Services {
		_ = exec.Command("docker", "image", "rm", s.Image+":"+tag).Run() // missing when preparing it failed
	}
}

// reservePorts finds an offset at which all fixed ports are free. The lock file keeps other runs from
// taking the same one before this stack has started listening.
func (w *Workspace) reservePorts() (offset int, release func(), err error) {
	for offset = 100; offset <= 5000; offset += 100 {
		path := filepath.Join(os.TempDir(), fmt.Sprintf("devtool-%d-ports-%d.lock", os.Getuid(), offset))
		lock, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return 0, nil, err
		}
		if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil && w.portsFree(offset) {
			return offset, func() { lock.Close() }, nil
		}
		lock.Close()
	}
	return 0, nil, errors.New("no free ports for a temporary stack")
}

func (w *Workspace) portsFree(offset int) bool {
	ports := []int{dashboardPort, otlpPort, resourcePort}
	for _, s := range w.Services {
		if s.Port != 0 {
			ports = append(ports, s.Port)
		}
	}
	for _, port := range ports {
		if !portFree(port + offset) {
			return false
		}
	}
	return true
}

// stackEnv tells the AppHost it is a temporary stack, and stands in for launchSettings.json.
func (w *Workspace) stackEnv() []string {
	url := func(port int) string { return fmt.Sprintf("http://localhost:%d", port+w.PortOffset) }
	return []string{
		"DEVTOOL_STACK=" + w.Stack,
		fmt.Sprintf("DEVTOOL_PORT_OFFSET=%d", w.PortOffset),
		"ASPNETCORE_ENVIRONMENT=Development",
		"DOTNET_ENVIRONMENT=Development",
		"ASPIRE_ALLOW_UNSECURED_TRANSPORT=true",
		"ASPNETCORE_URLS=" + url(dashboardPort),
		"ASPIRE_DASHBOARD_OTLP_ENDPOINT_URL=" + url(otlpPort),
		"ASPIRE_RESOURCE_SERVICE_ENDPOINT_URL=" + url(resourcePort),
	}
}

// waitHealthy waits until every service with a port answers on /health.
func (w *Workspace) waitHealthy(ctx context.Context, exited <-chan error) error {
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	client := &http.Client{Timeout: 2 * time.Second}
	for _, s := range w.Services {
		if s.Port == 0 {
			continue
		}
		url := fmt.Sprintf("http://localhost:%d/health", s.Port+w.PortOffset)
		for !healthy(client, url) {
			select {
			case err := <-exited:
				return fmt.Errorf("the stack stopped by itself (%w)", err)
			case <-ctx.Done():
				return fmt.Errorf("%s did not become healthy within %s", s.Name, startTimeout)
			case <-time.After(250 * time.Millisecond):
			}
		}
	}
	return nil
}

func healthy(client *http.Client, url string) bool {
	response, err := client.Get(url)
	if err != nil {
		return false
	}
	response.Body.Close()
	return response.StatusCode == http.StatusOK
}

func (w *Workspace) runE2E(ctx context.Context, target Service, dir string) error {
	log, err := os.Create(filepath.Join(dir, "e2e.log"))
	if err != nil {
		return err
	}
	defer log.Close()
	ctx, cancel := context.WithTimeout(ctx, e2eTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, filepath.Join(w.Root, w.E2E.Command))
	cmd.Dir = w.Root
	cmd.Env = append(os.Environ(),
		fmt.Sprintf("BASE_URL=http://localhost:%d", target.Port+w.PortOffset),
		"E2E_OUTPUT="+dir)
	cmd.Stdout, cmd.Stderr = io.MultiWriter(os.Stdout, log), io.MultiWriter(os.Stderr, log)
	// Interrupt instead of kill, so the command can clean up after itself.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("the end-to-end tests failed: %w", err)
	}
	return nil
}

func (w *Workspace) containers() ([]string, error) {
	out, err := exec.Command("docker", "ps", "-aq", "--filter", "label=devtool.stack="+w.Stack).Output()
	if err != nil {
		return nil, fmt.Errorf("listing containers: %w", err)
	}
	return strings.Fields(string(out)), nil
}

// saveLogs writes what each container logged to <service>.log.
func (w *Workspace) saveLogs(dir string) {
	ids, _ := w.containers()
	for _, id := range ids {
		service, err := exec.Command("docker", "inspect", "-f", `{{index .Config.Labels "devtool.service"}}`, id).Output()
		if err != nil {
			continue
		}
		logs, _ := exec.Command("docker", "logs", id).CombinedOutput()
		_ = os.WriteFile(filepath.Join(dir, strings.TrimSpace(string(service))+".log"), logs, 0o644)
	}
}

// networks returns the networks Aspire created for this stack.
func (w *Workspace) networks() []string {
	ids, _ := w.containers()
	seen := map[string]bool{}
	var names []string
	for _, id := range ids {
		out, _ := exec.Command("docker", "inspect", "-f", "{{range $name, $_ := .NetworkSettings.Networks}}{{println $name}}{{end}}", id).Output()
		for _, name := range strings.Fields(string(out)) {
			if strings.HasPrefix(name, "aspire-session-network-") && !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}
	return names
}

// awaitRemoval waits until Aspire has removed the containers and networks, which it does in the background
// after the AppHost has exited. Whatever is left after that is removed here.
func (w *Workspace) awaitRemoval(networks []string) error {
	left := func() (containers, nets []string, err error) {
		if containers, err = w.containers(); err != nil {
			return nil, nil, err
		}
		for _, name := range networks {
			if exec.Command("docker", "network", "inspect", name).Run() == nil {
				nets = append(nets, name)
			}
		}
		return containers, nets, nil
	}

	for deadline := time.Now().Add(removalTimeout); time.Now().Before(deadline); time.Sleep(250 * time.Millisecond) {
		containers, nets, err := left()
		if err != nil || len(containers)+len(nets) == 0 {
			return err
		}
	}
	containers, nets, err := left()
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range containers {
		errs = append(errs, exec.Command("docker", "rm", "-fv", id).Run())
	}
	for _, name := range nets {
		errs = append(errs, exec.Command("docker", "network", "rm", name).Run())
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("removing the stack %s: %w", w.Stack, err)
	}
	return nil
}
