# multirepo-factory-poc-orchestrator

Runs a system made of several repositories. For each service you choose whether it runs from a
published container image or from a local checkout, including any git worktree. This is the only
repository you need to clone.

| Service | Repository | What it does |
|---|---|---|
| frontend | multirepo-factory-poc-frontend | YARP gateway and React todo app, http://localhost:5200 |
| api | multirepo-factory-poc-api | Todo CRUD API on Postgres, http://localhost:5210 |
| background-service | multirepo-factory-poc-background-service | Archives todos 30 seconds after completion |

## Requirements

- Linux, macOS or WSL
- Docker, the .NET 10 SDK and Go 1.21 or newer (Go downloads the exact toolchain it needs)
- Node 24 when the frontend runs locally. If another version is active, devtool uses one installed with nvm.

## Usage

```bash
./devtool up
```

`up` prints a link to the Aspire dashboard. Leave it running, and switch services from another
terminal. It notices the change and restarts, which takes about 15 seconds. The database keeps running.

```bash
./devtool                                       # interactive picker
./devtool status                                # what runs from where
./devtool down                                  # stop everything, from any terminal

./devtool clone api                             # clone next to this repository
./devtool use api local                         # run the main checkout
./devtool worktree add frontend hotfix --use    # create ../multirepo-factory-poc-frontend-hotfix and run it
./devtool use frontend hotfix                   # switch to an existing worktree
./devtool use frontend container                # back to the image
./devtool use frontend container:pr-12          # image built from pull request 12
./devtool worktree remove frontend hotfix       # delete the worktree, keep the branch
```

Worktrees created with plain `git worktree add` show up too, wherever they are.

### Seeing your changes

Services running from a checkout pick up saved changes by themselves, in a few seconds:

- React code hot reloads through Vite.
- .NET code is applied by `dotnet watch`, which restarts the service when it has to.

Code that only runs at startup is the exception. A new route in `TodoEndpoints.cs`, for example, does not
appear until you restart that service from the Aspire dashboard.

### Images

Each service repository has a GitHub Actions workflow that publishes its image to `ghcr.io`: `latest`
from main, `pr-<number>` from pull requests. New ghcr.io packages are private. Make them public, or run
`docker login ghcr.io`.

An image that already exists locally is not pulled again. Use `./devtool pull api` to update it.
To build one yourself, for example before anything is published:

```bash
./devtool build all
./devtool build api --from hotfix --tag hotfix  # then: ./devtool use api container:hotfix
```

### Tests

```bash
./check                                         # devtool's tests, and whether the AppHost builds
./devtool verify                                # end-to-end tests of what is on main everywhere
./devtool verify api=hotfix                     # a worktree of the API, the rest from main
./devtool verify api=container:pr-12 frontend=local
./e2e/run                                       # the same tests against the stack from `up`
```

`verify` starts a temporary stack with its own ports and an empty database, tests it and removes it. It takes
about a minute and a half, does not touch the stack from `up`, and can run several times at once; each needs
about 1.7 GB of memory. Services you do not name run the newest image from the registry, whatever `use` says.
Checkouts are built into an image first, uncommitted changes included.

Logs of every service, and browser traces of failed tests, are kept in `.devtool/verify`. Delete them whenever
you like.

The tests run in the Playwright Docker image, which is about 2 GB the first time. Each service repository also
has its own `./check`.

## Factory

The factory turns an issue in this repository into linked, tested pull requests. You approve the plan and you
merge; it never merges.

```bash
./devtool factory setup     # once: create the labels
./devtool factory watch     # work on every labelled issue, until you stop it
./devtool factory status    # what it is doing, what it needs from you, and how it has done so far
./devtool factory run 12    # or work on issue 12 only, until it needs you; run again to continue
```

With `watch` running, labels and merges are all it needs from you. It looks at GitHub every minute.

1. Write an issue and add the label `factory:plan`. The factory posts a plan as a comment.
2. Comment to change the plan, or add the label `factory:approved`. An agent then changes each
   repository, and the factory runs its `./check`. It tests the whole system as it will be after each merge, has an
   agent that wrote none of it review the result, and opens the pull requests.
3. Merge them in the order given. The factory then removes the worktrees and closes the issue, unless your own stack still
   runs from one of the worktrees.

A failed system test is tried once more, and then an agent looks for the cause. That, and what the review finds, goes
back to the agent of the repository responsible, and everything is tested and reviewed again. Remarks that do not need
a fix end up in the pull request.

If a check does not pass after three attempts, or the system or the review after three rounds of fixes, the issue gets
the label `factory:blocked`. Remove the label to let `watch` try again. Everything is saved in
`.devtool/factory/<issue>`: progress, prompts, answers and logs.

It needs Linux or WSL with `bubblewrap` and `socat`, the GitHub CLI, and Claude Code, all logged in. Every
service must be cloned.

### Several at once

- `watch` works on two issues at the same time. One that waits for you does not count.
- Repositories of one issue are built at the same time, unless one depends on the other according to `dependsOn` in
  `factory.json`. Those are built in merge order.
- At most two test stacks of the factory run at once, over all issues and terminals. One uses 1.7 GB of memory at its
  peak and two use 2.7 GB, with every image built from source. The limits are `parallelIssues` and `parallelStacks` in
  `tools/devtool`.
- Each issue is tested against main, not against the pull requests of other issues. When you merge one, the others are
  updated as described below.

`watch` tries again by itself after a failure that may pass, such as no network. It stops and labels the issue when
agents fail three times in a row or reach their spending limit.

`status` shows the cost, the time worked and the retries of each issue. It also counts how many pull requests were
merged as they were, changed by someone after the factory opened them, or closed without merging. Those numbers are
in `run.json`, so deleting `.devtool/factory/<issue>` loses them.

### When main changes

The factory compares its changes with main of every repository, before it tests the system and while the pull requests
are open. When main has changed, it merges main into the branches, tests every merge step again, has the whole reviewed
again, and only then pushes.

- Conflicts go to the agent that wrote the change, and so does a merge without conflicts whose `./check` fails. The pull
  request then lists the commits to look at, and the issue gets a comment. If the agent cannot do it, the issue gets the
  label `factory:blocked`: resolve it in the pull request, push, and remove the label.
- Once the pull requests are open, `watch` waits until main has been quiet for five minutes (`settleTime`). Merging the pull requests of one issue in
  order does not start an update of that issue.
- What people push to the pull requests is kept. The factory stops if one of its worktrees has changes that were not
  pushed.
- Each update costs a review, and more when an agent has to help. Nothing is updated when the issue was closed or edited.

### What agents can do

- Issues are public, so labels and comments only count from people with write access. An issue that is edited after
  it was labelled stops the run.
- The agents that plan, review and look for causes can only read. Building agents can write only in their own
  worktree, reach only the npm and NuGet registries, and cannot see your home directory, your credentials or Docker.
- Git, GitHub and the order of the steps are in the hands of devtool, not of an agent.
- `./check` runs what the agent wrote, so it gets a sandbox too, but one with network access. A repository with
  `"docker": true` in `factory.json` also gets the Docker socket, and code that can use Docker can get out of the
  sandbox. This is the weakest spot; use it only where the tests need it.

## How it works

- `services.json` lists the services and is shared by everyone.
- `.devtool/state.json` holds your own choices and is not committed.
- `AppHost/` reads both files. For each service it adds either `dotnet watch` on the project or a container to Aspire,
  under the same name and with the same configuration.
- `services.json` also says how to test the system: the command, and the service whose address it gets.
- `verify` starts the AppHost from a temporary copy of this repository, because Aspire runs only one instance
  per path. `DEVTOOL_STACK` and `DEVTOOL_PORT_OFFSET` tell the AppHost to move its ports and to keep the
  database in memory.
- `tools/devtool/` is the CLI. It edits the state file and restarts the AppHost when that file changes.

You can also start the AppHost from an IDE. It uses the same choices, but does not restart on a switch.

To add a service, add it to `services.json` and describe how to run it in `AppHost/Program.cs`. If it has a
port, it must answer on `/health`.

## Good to know

- On start, the Aspire CLI creates a localhost HTTPS development certificate and adds it to your trusted
  certificates. The services themselves use plain HTTP.
- All sources share one database. A migration from a worktree stays applied after you switch back.
- Ctrl+C in `up` stops the services but leaves Postgres running. `./devtool down` stops both and keeps the data.
- To reset the data, run `./devtool down`, remove the Postgres container, then
  `docker volume rm multirepo-factory-poc-postgres`.
