# Orchestrator

Runs a system made of several repositories, listed in `services.json`. README.md explains how to use it.

Run `./check` before calling a change done. CI runs the same script, and it must pass to merge. Do not weaken
or remove a test to make it pass; if a test is wrong, say so and explain why.

- `AppHost/` describes the running system with Aspire.
- `tools/devtool/` is the Go CLI. It knows services only through `services.json`; keep names of specific
  services out of it.
- `e2e/` tests the whole system in a browser: `./e2e/run` against the stack from `./devtool up`, or against
  another one with `BASE_URL`. Tests share a database with whatever else is there, so use unique titles and
  clean up.

Each service repository has a `factory.json` with the command that checks it and the services it depends on.
