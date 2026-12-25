package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	statePollInterval = 500 * time.Millisecond
	shutdownTimeout   = 30 * time.Second
	portTimeout       = 20 * time.Second
)

var errStopped = errors.New("stopped")

// lockUp takes the lock held for as long as `devtool up` runs. ok is false when another one has it.
func (w *Workspace) lockUp() (lock *os.File, ok bool, err error) {
	path := w.lockPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, false, err
	}
	lock, err = os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, false, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return lock, true, nil
}

func (w *Workspace) lockPath() string { return filepath.Join(w.Root, ".devtool", "up.lock") }

func (w *Workspace) isUp() bool {
	lock, ok, err := w.lockUp()
	if ok {
		lock.Close()
	}
	return err == nil && !ok
}

// up runs the AppHost and restarts it whenever the saved choices change. Aspire's resource graph is
// fixed once started, so switching a service means starting a new AppHost. Postgres stays up.
func (w *Workspace) up() error {
	lock, ok, err := w.lockUp()
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("already running; `./devtool use` switches it live")
	}
	defer lock.Close()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)

	// The lock file doubles as the pid file for `down`.
	if err := lock.Truncate(0); err != nil {
		return err
	}
	if _, err := lock.WriteString(strconv.Itoa(os.Getpid())); err != nil {
		return err
	}

	for first := true; ; first = false {
		state := w.stateSnapshot()

		var exited <-chan error
		var cmd *exec.Cmd
		env, err := w.preflight()
		if err == nil {
			err = w.waitForPorts(stop)
		}
		if errors.Is(err, errStopped) {
			return nil
		}
		if err == nil {
			cmd, exited, err = w.startAppHost(env, os.Stdout)
		}
		if err != nil {
			if first {
				return err
			}
			// Mid-session, a bad choice should not end `up`: the next switch can fix it.
			fmt.Fprintln(os.Stderr, warnStyle.Render("Not started: "+err.Error()))
			fmt.Fprintln(os.Stderr, "Waiting for another switch, or Ctrl+C to quit.")
		}

		switch reason, err := w.wait(state, exited, stop); reason {
		case appHostExited:
			return fmt.Errorf("the AppHost stopped by itself (%w)", err)
		case stopRequested:
			fmt.Println("\nStopping...")
			stopAppHost(cmd, exited)
			return nil
		case stateChanged:
			fmt.Println(titleStyle.Render("\nSources changed, restarting..."))
			stopAppHost(cmd, exited)
		}
	}
}

// waitForPorts waits for the services' fixed ports. After a switch they are briefly still taken:
// Aspire finishes stopping the old services in the background, after the AppHost has exited.
func (w *Workspace) waitForPorts(stop <-chan os.Signal) error {
	deadline := time.After(portTimeout)
	for _, s := range w.Services {
		if s.Port == 0 {
			continue
		}
		for !portFree(s.Port) {
			select {
			case <-stop:
				return errStopped
			case <-deadline:
				return fmt.Errorf("port %d (%s) is in use by another program", s.Port, s.Name)
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	return nil
}

func portFree(port int) bool {
	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return false
	}
	listener.Close()
	return true
}

// down stops a running `up`, from any terminal, and then this checkout's Postgres.
func (w *Workspace) down() error {
	if w.isUp() {
		fmt.Println("Stopping services...")
		if err := w.stopUp(); err != nil {
			return err
		}
	}

	out, err := exec.Command("docker", "ps", "-q", "--filter", "label=multirepo-factory-poc.root="+w.Root).Output()
	if err != nil {
		return fmt.Errorf("listing containers: %w", err)
	}
	if ids := strings.Fields(string(out)); len(ids) > 0 {
		fmt.Println("Stopping Postgres...")
		if err := exec.Command("docker", append([]string{"stop"}, ids...)...).Run(); err != nil {
			return fmt.Errorf("stopping Postgres: %w", err)
		}
	}
	fmt.Println("Everything is stopped. Your data is kept.")
	return nil
}

func (w *Workspace) stopUp() error {
	data, err := os.ReadFile(w.lockPath())
	if err != nil {
		return err
	}
	pid, err := strconv.Atoi(string(data))
	if err != nil {
		return errors.New("cannot tell which process is running `up`; press Ctrl+C in its terminal")
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		return fmt.Errorf("stopping process %d: %w", pid, err)
	}
	for deadline := time.Now().Add(shutdownTimeout + 5*time.Second); w.isUp(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			return fmt.Errorf("process %d did not stop", pid)
		}
	}
	return w.waitForPorts(nil)
}

func (w *Workspace) startAppHost(env []string, out io.Writer) (*exec.Cmd, <-chan error, error) {
	args := []string{"run", "--project", filepath.Join(w.Root, "AppHost")}
	if w.Stack == "" {
		args = append(args, "--launch-profile", "http")
	} else {
		args = append(args, "--no-launch-profile") // its ports are fixed
		env = append(env, w.stackEnv()...)
	}
	cmd := exec.Command("dotnet", args...)
	cmd.Dir, cmd.Env = w.Root, env
	cmd.Stdout, cmd.Stderr = out, out
	// Own process group: Ctrl+C then reaches only devtool, which forwards it once.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	exited := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		if err == nil {
			err = errors.New("exit status 0")
		}
		exited <- err
		close(exited) // so that stopAppHost does not wait forever after someone else received it
	}()
	return cmd, exited, nil
}

// stopAppHost interrupts the AppHost and waits for its whole process group. `dotnet run` is only the
// outermost process and exits well before the AppHost has finished stopping the services.
func stopAppHost(cmd *exec.Cmd, exited <-chan error) {
	if cmd == nil {
		return
	}
	group := -cmd.Process.Pid
	_ = syscall.Kill(group, syscall.SIGINT)
	for deadline := time.Now().Add(shutdownTimeout); syscall.Kill(group, 0) == nil; {
		if time.Now().After(deadline) {
			fmt.Fprintln(os.Stderr, "The AppHost did not stop in time, killing it.")
			_ = syscall.Kill(group, syscall.SIGKILL)
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	<-exited
}

type wakeReason int

const (
	appHostExited wakeReason = iota
	stopRequested
	stateChanged
)

func (w *Workspace) wait(state []byte, exited <-chan error, stop <-chan os.Signal) (wakeReason, error) {
	ticker := time.NewTicker(statePollInterval)
	defer ticker.Stop()
	for {
		select {
		case err := <-exited:
			return appHostExited, err
		case <-stop:
			return stopRequested, nil
		case <-ticker.C:
			if !bytes.Equal(state, w.stateSnapshot()) {
				return stateChanged, nil
			}
		}
	}
}

// stateSnapshot returns the raw state file; nil when there is none yet.
func (w *Workspace) stateSnapshot() []byte {
	data, _ := os.ReadFile(w.statePath())
	return data
}
