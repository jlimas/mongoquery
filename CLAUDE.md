# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Commands

- `make build` — compile `./mongoquery` (Go 1.27.5+).
- `make install` — install to `$HOME/.local/bin` (override with `PREFIX=...`).
- `make run ARGS='find --env staging ...'` — build and run with arguments.
- `make fmt` / `make vet` / `make test` / `make tidy` — standard Go workflow targets.
- `make test-mongo` — run the tests against a throwaway MongoDB in Docker; without it, `integration_test.go` is skipped.
- `make vuln` — scan dependencies with the `govulncheck` tool pinned in `go.mod`.
- `go test ./... -run TestName` — run a single test.
- `make config` — seed `~/.mongoquery.yaml` from `config.example.yaml`. `MONGOQUERY_CONFIG` overrides the path.

## Architecture

Single-package Go CLI (`package main`) for read-only MongoDB inspection. Application source files sit at the repo root; the separate `internal/release` command builds release archives and generates the Homebrew formula.

Request flow per invocation:
1. `main.go` dispatches `os.Args[1:]` on the first positional token to a `cmd*` handler. Subcommands beyond the README: `home`, `list`, `count`, `distinct` (see `main.go` switch for the full set).
2. Handlers in `commands.go` parse their own `flag.FlagSet`, call `loadConfig()` (`config.go`), then `open()` (`server.go`) to resolve env+service into a `conn`: one session, `SecondaryPreferred` read preference, and a context with the deadline. The database name comes from `ServiceConfig.Database` or is parsed from the URI.
3. Filters/projections/pipelines are decoded into `bson.D`/`bson.A` and passed through `safety.go` (`validateFilter` / `scanForbidden` / `validatePipeline`) **before** being sent to Mongo. This is the load-bearing safety layer — any new query-shaped subcommand must run user input through `scanForbidden` (rejects `$where`, `$function`, `$accumulator`) and, for aggregations, the stage-level check for `$out`/`$merge`.
4. Results are rendered via helpers in `output.go` (field projection, string truncation, pretty-printing). `home.go` renders the no-arg landing screen listing configured envs/services.

Database commands support `--format json` for canonical Extended JSON with no truncation or hints. Errors go to stderr. Find only runs an exact matching count when `--count` is requested.

## Releases and installation

- Publishing a GitHub Release with a `vYYYY.MM.DD.N` CalVer tag triggers `.github/workflows/release.yml`.
- `go run ./internal/release --version v2026.11.17.1 --output dist` builds all six platform archives, checksums, and the Homebrew formula into a new directory.
- After assets upload, the workflow updates `jlimas/homebrew-tap` using the repo-scoped `HOMEBREW_TAP_SSH_KEY` deploy key. Prereleases/older releases do not update the stable formula.
- `scripts/install.sh` downloads the latest Linux/macOS archive, verifies its checksum, and installs without sudo. Tests stub only network/platform discovery; they use real archive, checksum, and install utilities.

Config model (`config.go`): two-level map `environments[env].services[service] → {uri, database?}`. Resolution errors list configured keys via `joinKeys` to make typos obvious.

## Load contract

A query must never outlive its client or its time limit:
- Send queries with `conn.run` / `conn.runCursor`, never `Collection.Find` or `Collection.Aggregate`: the driver leaves `maxTimeMS` out of those two. `TestEveryCommandCarriesMaxTimeMS` checks every command.
- Always call the `done` that `open()` returns. It ends the session on the server if the context was cancelled or timed out.
- New query subcommands use `registerQuery` and `applyLimits` (`limits.go`), and call `checkScan` or `checkPipeline` (`scan.go`) unless `--allow-scan`.
- The `MONGOQUERY_*` limits bind callers who only control the flags, so no flag may lift them.

## Safety contract

The tool's value proposition is *read-only by construction*. Two layers, both must hold:
- Operator/stage validation in `safety.go` (in-process).
- Mongo connection strings must use users with the `read` role only (operational, enforced outside the binary).

When adding features, do not introduce code paths that bypass `validateFilter`/`validatePipeline`, and do not add write-capable Mongo operations (`InsertOne`, `UpdateMany`, etc.) — the binary intentionally has none.
