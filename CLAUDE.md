# Orchestrator

Runs a system made of several repositories, listed in `services.json`. README.md explains how to use it.

Run `./check` before calling a change done. CI runs the same script, and it must pass to merge. Do not weaken
or remove a test to make it pass; if a test is wrong, say so and explain why.

- `AppHost/` describes the running system with Aspire.
- `tools/devtool/` is the Go CLI. It knows services only through `services.json`; keep names of specific
  services out of it.
- `e2e/` tests the whole system in a browser. Run it with `./devtool verify`, which uses a temporary stack; name
  the services to take from a checkout, e.g. `./devtool verify api=local`. The tests can also run against a stack
  that is in use (`./e2e/run`), so use unique titles and clean up.
- Do not stop or switch the stack from `./devtool up`. It belongs to the developer.

Each service repository has a `factory.json` with the command that checks it, the services it depends on, and
whether the check needs Docker.

The factory (`tools/devtool/factory*.go`) runs code written by agents, from issues anyone can write. When changing
it, keep these true: agents never get credentials, the home directory or Docker; nothing they wrote runs outside a
sandbox or container; and text from GitHub is used only when someone with write access approved it.
