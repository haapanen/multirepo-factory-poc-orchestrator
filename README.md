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
./check       # devtool's tests, and whether the AppHost builds
./e2e/run     # end-to-end tests against the running stack; also takes BASE_URL
```

The end-to-end tests run in the Playwright Docker image, which is about 2 GB the first time. They remove the
todos they create. Each service repository has its own `./check`.

## How it works

- `services.json` lists the services and is shared by everyone.
- `.devtool/state.json` holds your own choices and is not committed.
- `AppHost/` reads both files. For each service it adds either `dotnet watch` on the project or a container to Aspire,
  under the same name and with the same configuration.
- `tools/devtool/` is the CLI. It edits the state file and restarts the AppHost when that file changes.

You can also start the AppHost from an IDE. It uses the same choices, but does not restart on a switch.

To add a service, add it to `services.json` and describe how to run it in `AppHost/Program.cs`.

## Good to know

- On start, the Aspire CLI creates a localhost HTTPS development certificate and adds it to your trusted
  certificates. The services themselves use plain HTTP.
- All sources share one database. A migration from a worktree stays applied after you switch back.
- Ctrl+C in `up` stops the services but leaves Postgres running. `./devtool down` stops both and keeps the data.
- To reset the data, run `./devtool down`, remove the Postgres container, then
  `docker volume rm multirepo-factory-poc-postgres`.
