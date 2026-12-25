package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"golang.org/x/term"
)

func main() {
	w, err := openWorkspace()
	if err == nil {
		err = rootCommand(w).Execute()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}

func rootCommand(w *Workspace) *cobra.Command {
	root := &cobra.Command{
		Use:           "devtool",
		Short:         "Choose, per service, between a container image and a local checkout",
		Long:          "Choose, per service, between a container image and a local checkout.\nWithout a command it opens an interactive picker.",
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
				return w.printStatus()
			}
			picked, err := w.pick()
			if err != nil || picked == nil {
				return err
			}
			return w.save(picked)
		},
	}
	root.AddCommand(upCommand(w), downCommand(w), statusCommand(w), useCommand(w), worktreeCommand(w),
		cloneCommand(w), buildCommand(w), pullCommand(w), verifyCommand(w), factoryCommand(w))
	return root
}

func upCommand(w *Workspace) *cobra.Command {
	return &cobra.Command{
		Use:   "up",
		Short: "Run the system, restarting it whenever a service is switched",
		Args:  cobra.NoArgs,
		RunE:  func(*cobra.Command, []string) error { return w.up() },
	}
}

func downCommand(w *Workspace) *cobra.Command {
	return &cobra.Command{
		Use:   "down",
		Short: "Stop everything, including Postgres (data is kept)",
		Args:  cobra.NoArgs,
		RunE:  func(*cobra.Command, []string) error { return w.down() },
	}
}

func statusCommand(w *Workspace) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show where each service runs from",
		Args:  cobra.NoArgs,
		RunE:  func(*cobra.Command, []string) error { return w.printStatus() },
	}
}

func (w *Workspace) printStatus() error {
	choices, err := w.readState()
	if err != nil {
		return err
	}
	out := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(out, "SERVICE\tSOURCE\tFROM\tBRANCH")
	for _, s := range w.Services {
		sources, err := w.sources(s, choices[s.Name])
		if err != nil {
			return err
		}
		src, missing := currentSource(s, sources, choices[s.Name])
		if missing {
			src.Detail += " (missing)"
		}
		fmt.Fprintf(out, "%s\t%s\t%s\t%s\n", s.Name, src.Name, src.Detail, src.Branch)
	}
	if err := out.Flush(); err != nil {
		return err
	}
	if w.isUp() {
		fmt.Println("\nRunning:")
		for _, s := range w.Services {
			if s.Port != 0 {
				fmt.Printf("  %s http://localhost:%d\n", s.Name, s.Port)
			}
		}
	} else {
		fmt.Println("\nNot running. Start with: ./devtool up")
	}
	return nil
}

func useCommand(w *Workspace) *cobra.Command {
	return &cobra.Command{
		Use:   "use <service|all> <source>",
		Short: "Switch a service to a container image, the main checkout or a worktree",
		Example: `  devtool use api local              main checkout
  devtool use frontend hotfix        worktree ../multirepo-factory-poc-frontend-hotfix
  devtool use api container          published image, latest tag
  devtool use api container:pr-12    published image, specific tag
  devtool use all container`,
		Args: cobra.ExactArgs(2),
		ValidArgsFunction: func(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
			switch len(args) {
			case 0:
				return append(w.serviceNames(), "all"), cobra.ShellCompDirectiveNoFileComp
			case 1:
				return w.sourceNames(args[0]), cobra.ShellCompDirectiveNoFileComp
			}
			return nil, cobra.ShellCompDirectiveNoFileComp
		},
		RunE: func(_ *cobra.Command, args []string) error {
			services, err := w.selectServices(args[0])
			if err != nil {
				return err
			}
			choices, err := w.readState()
			if err != nil {
				return err
			}
			for _, s := range services {
				src, err := w.findSource(s, args[1])
				if err != nil {
					return err
				}
				choices[s.Name] = src.Choice
			}
			return w.save(choices)
		},
	}
}

// save stores the choices and shows the result.
func (w *Workspace) save(choices map[string]Choice) error {
	if err := w.writeState(choices); err != nil {
		return err
	}
	return w.printStatus()
}

func worktreeCommand(w *Workspace) *cobra.Command {
	cmd := &cobra.Command{Use: "worktree", Short: "Add or remove worktrees of a service"}

	var branch, from string
	var use bool
	add := &cobra.Command{
		Use:     "add <service> <name>",
		Short:   "Create ../<repo>-<name> on its own branch",
		Example: "  devtool worktree add frontend hotfix --use",
		Args:    cobra.ExactArgs(2),
		RunE: func(_ *cobra.Command, args []string) error {
			s, main, path, err := w.worktreePath(args[0], args[1])
			if err != nil {
				return err
			}
			if branch == "" {
				branch = args[1]
			}
			if err := addWorktree(main, path, branch, from); err != nil {
				return err
			}
			if !use {
				fmt.Printf("Created %s. Run it with: ./devtool use %s %s\n", path, s.Name, args[1])
				return nil
			}
			src, err := w.findSource(s, args[1])
			if err != nil {
				return err
			}
			choices, err := w.readState()
			if err != nil {
				return err
			}
			choices[s.Name] = src.Choice
			return w.save(choices)
		},
	}
	add.Flags().StringVarP(&branch, "branch", "b", "", "branch to check out, created if new (default: the worktree name)")
	add.Flags().StringVar(&from, "from", "HEAD", "commit a new branch starts from")
	add.Flags().BoolVar(&use, "use", false, "switch the service to the new worktree")

	var force bool
	remove := &cobra.Command{
		Use:   "remove <service> <name>",
		Short: "Delete a worktree (its branch is kept)",
		Args:  cobra.ExactArgs(2),
		RunE: func(_ *cobra.Command, args []string) error {
			s, main, path, err := w.worktreePath(args[0], args[1])
			if err != nil {
				return err
			}
			choices, err := w.readState()
			if err != nil {
				return err
			}
			if current := choices[s.Name].Path; current != "" && w.abs(current) == path {
				return fmt.Errorf("%s is running from this worktree; switch it first, e.g.: ./devtool use %s container", s.Name, s.Name)
			}
			gitArgs := []string{"-C", main, "worktree", "remove", path}
			if force {
				gitArgs = append(gitArgs, "--force")
			}
			if err := run("git", gitArgs...); err != nil {
				return err
			}
			fmt.Println("Removed", path)
			return nil
		},
	}
	remove.Flags().BoolVar(&force, "force", false, "also discard uncommitted changes")

	cmd.AddCommand(add, remove)
	return cmd
}

func (w *Workspace) worktreePath(service, name string) (s Service, main, path string, err error) {
	if s, err = w.service(service); err != nil {
		return
	}
	if name == "local" || name == "container" || filepath.Base(name) != name || name == "." || name == ".." {
		err = fmt.Errorf("%q cannot be used as a worktree name", name)
		return
	}
	main = w.abs(s.Directory)
	if !isDir(main) {
		err = fmt.Errorf("%s is not cloned; run: ./devtool clone %s", s.Name, s.Name)
		return
	}
	return s, main, main + "-" + name, nil
}

func cloneCommand(w *Workspace) *cobra.Command {
	return &cobra.Command{
		Use:               "clone <service|all>",
		Short:             "Clone a service next to the orchestrator",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: w.completeService,
		RunE: func(_ *cobra.Command, args []string) error {
			return w.each(args[0], func(s Service) error {
				if dir := w.abs(s.Directory); isDir(dir) {
					fmt.Println("Already there:", dir)
					return nil
				}
				return run("git", "clone", s.Repo, w.abs(s.Directory))
			})
		},
	}
}

func buildCommand(w *Workspace) *cobra.Command {
	var tag, source string
	cmd := &cobra.Command{
		Use:               "build <service|all>",
		Short:             "Build a service's image locally from a checkout",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: w.completeService,
		RunE: func(_ *cobra.Command, args []string) error {
			return w.each(args[0], func(s Service) error {
				src, err := w.findSource(s, source)
				if err != nil {
					return err
				}
				if src.Choice.Path == "" {
					return errors.New("--from must be a checkout, not a container")
				}
				return run("docker", "build", "-t", s.Image+":"+tag, w.abs(src.Choice.Path))
			})
		},
	}
	cmd.Flags().StringVarP(&tag, "tag", "t", defaultTag, "image tag")
	cmd.Flags().StringVar(&source, "from", "local", "checkout to build: local or a worktree")
	return cmd
}

func pullCommand(w *Workspace) *cobra.Command {
	return &cobra.Command{
		Use:               "pull <service|all>",
		Short:             "Fetch the newest image for the selected tag",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: w.completeService,
		RunE: func(_ *cobra.Command, args []string) error {
			choices, err := w.readState()
			if err != nil {
				return err
			}
			return w.each(args[0], func(s Service) error {
				tag := choices[s.Name].Tag
				if tag == "" {
					tag = defaultTag
				}
				return run("docker", "pull", s.Image+":"+tag)
			})
		},
	}
}

func (w *Workspace) selectServices(name string) ([]Service, error) {
	if name == "all" {
		return w.Services, nil
	}
	s, err := w.service(name)
	return []Service{s}, err
}

func (w *Workspace) each(name string, do func(Service) error) error {
	services, err := w.selectServices(name)
	if err != nil {
		return err
	}
	for _, s := range services {
		if err := do(s); err != nil {
			return err
		}
	}
	return nil
}

func (w *Workspace) serviceNames() []string {
	var names []string
	for _, s := range w.Services {
		names = append(names, s.Name)
	}
	return names
}

func (w *Workspace) sourceNames(service string) []string {
	s, err := w.service(service)
	if err != nil {
		return []string{"container", "local"}
	}
	sources, _ := w.sources(s, Choice{})
	var names []string
	for _, src := range sources {
		names = append(names, src.Name)
	}
	return names
}

func (w *Workspace) completeService(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	return append(w.serviceNames(), "all"), cobra.ShellCompDirectiveNoFileComp
}
