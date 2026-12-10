# mongoquery

A read-only MongoDB query CLI for inspecting environments and services from the terminal. Built for safe ad-hoc investigation — no GUI, no write risk, just fast access to your data.

Filters and pipelines are validated before they reach MongoDB, rejecting any operator or stage that writes data or executes server-side code. Pair it with a `read`-only database user for defense in depth.

## Features

- **Commands:** `find`, `aggregate`, `count`, `distinct`, `collections`, `list`, `version`
- **Multi-environment config:** define named environments and services in a single YAML file
- **Read-only by construction:** blocks `$out`, `$merge`, `$where`, `$function`, and `$accumulator` before the query is sent
- **Readable output:** field projection, sort, limit, skip, and string truncation
- **Timeouts the server enforces too,** so a query never outlives its time limit
- **Stopping the command stops the query:** Ctrl-C also ends it on the server
- **No accidental full scans:** refuses to scan a collection over 1 GB unless you pass `--allow-scan`
- **`--explain`** shows a query's plan without running it

## Install

### Homebrew (macOS and Linux)

```sh
brew install jlimas/tap/mongoquery
```

### Quick install (macOS and Linux, no Go required)

```sh
curl -fsSL https://raw.githubusercontent.com/jlimas/mongoquery/main/scripts/install.sh | sh
```

The installer downloads the latest release for your OS and CPU, verifies its
SHA-256 checksum, and installs to `~/.local/bin` without sudo. Add that directory
to your `PATH`. To choose another location:

```sh
curl -fsSL https://raw.githubusercontent.com/jlimas/mongoquery/main/scripts/install.sh \
  | MONGOQUERY_INSTALL_DIR="$HOME/bin" sh
```

To inspect the installer first, download the script and run it locally instead
of piping it to `sh`. On Windows, download the matching `windows_amd64.zip` or
`windows_arm64.zip` archive from [GitHub Releases](https://github.com/jlimas/mongoquery/releases/latest),
verify it against `checksums.txt`, and put `mongoquery.exe` on your `PATH`.

Binary installation and the Homebrew formula become available with the first
published CalVer release. `mongoquery --version` shows the installed release.

### From source (requires Go 1.27.5+)

```sh
git clone https://github.com/jlimas/mongoquery.git
cd mongoquery
make install     # installs to $HOME/.local/bin (override with PREFIX=...)
```

Make sure `$HOME/.local/bin` is on your `PATH`.

### Build only

```sh
make build       # produces ./mongoquery binary in the current directory
```

Builds embed the Git tag or revision (with `-dirty` for local changes).
Override it for releases with `make build VERSION=v2026.11.17.1`. Builds made directly
with `go build` report `dev` unless `-ldflags '-X main.version=v2026.11.17.1'` is supplied.

## Configuration

Create `~/.mongoquery.yaml` (or point the `MONGOQUERY_CONFIG` environment variable at another path):

```sh
make config      # seeds ~/.mongoquery.yaml from config.example.yaml
```

Config structure:

```yaml
environments:
  staging:
    services:
      orders:
        uri: mongodb+srv://readonly:pass@staging-orders.example.net/orders_db
      billing:
        uri: mongodb+srv://readonly:pass@staging-billing.example.net/billing_db
  production:
    services:
      orders:
        uri: mongodb+srv://readonly:pass@prod-orders.example.net/orders_db
        database: orders_db    # optional — overrides the database parsed from the URI
```

> **Important:** always use connection strings whose user has the `read` role only.

`make config` respects `MONGOQUERY_CONFIG`, creates the file with owner-only
permissions (`0600`), and leaves existing files untouched. Keep credentials out of
version control. Configuration rejects unknown keys, empty environment maps, and
multiple YAML documents so typos do not silently change the selected target.

Run `mongoquery` with no arguments to see all configured environments and services.

## Usage

### Show the version

```sh
mongoquery version
mongoquery --version
```

Both print `mongoquery <version>` and work without configuration or a database.

### List configured environments and services

```sh
mongoquery list
```

### List collections

```sh
mongoquery collections --env <env> --service <svc>
```

### Find documents

```sh
mongoquery find --env <env> --service <svc> --collection <c> [flags]
```

| Flag | Default | Description |
| --- | --- | --- |
| `--query JSON` | `{}` | filter in MongoDB Extended JSON |
| `--projection JSON` | — | e.g. `{"_id":0,"email":1}` |
| `--sort JSON` | — | e.g. `{"createdAt":-1}` |
| `--limit N` | `20` | max documents to return |
| `--count` | `false` | include exact matching total; may scan many documents |
| `--skip N` | `0` | documents to skip |
| `--fields a,b,c` | — | restrict displayed top-level fields |
| `--full` | — | disable string truncation |
| `--timeout N` | `30` | query timeout in seconds |
| `--explain` | — | show the query plan without running the query |
| `--allow-scan` | — | run even if it scans a collection over 1 GB |

```sh
mongoquery find --env staging --service orders --collection users \
  --query '{"email":"x@example.com"}'

mongoquery find --env production --service billing --collection invoices \
  --sort '{"createdAt":-1}' --limit 5 --fields _id,amount,status
```

### Count documents

```sh
mongoquery count --env <env> --service <svc> --collection <c> [--query JSON]
```

```sh
mongoquery count --env staging --service orders --collection users \
  --query '{"active":true}'
```

`count` also takes `--timeout` (default `30`), `--explain` and `--allow-scan`.
Without a filter, counting a collection over 1 GB exactly would scan it, so the
answer comes from its metadata and is labeled `estimate` instead of `matched`.

### Distinct values

```sh
mongoquery distinct --env <env> --service <svc> --collection <c> --field <field> [flags]
```

| Flag | Default | Description |
| --- | --- | --- |
| `--field` | (required) | field to compute distinct values for |
| `--query JSON` | `{}` | filter to apply before computing distinct values |
| `--limit N` | `100` | max values to display |
| `--timeout N` | `30` | query timeout in seconds |
| `--explain` | — | show the query plan without running the query |
| `--allow-scan` | — | run even if it scans a collection over 1 GB |

```sh
mongoquery distinct --env staging --service orders --collection orders --field status
```

`--limit` only caps displayed distinct values: MongoDB still computes and returns
the complete set, which can be expensive or exceed its BSON response size limit.
For high-cardinality fields, use an aggregation with `$group` followed by `$limit`
to bound returned results (grouping itself can still scan the full input).

### Aggregate

```sh
mongoquery aggregate --env <env> --service <svc> --collection <c> --pipeline JSON [flags]
```

| Flag | Default | Description |
| --- | --- | --- |
| `--pipeline JSON` | (required) | aggregation pipeline array |
| `--limit N` | `100` | soft cap on results |
| `--fields a,b,c` | — | restrict displayed top-level fields |
| `--full` | — | disable string truncation |
| `--timeout N` | `60` | query timeout in seconds |
| `--explain` | — | show the query plan without running the query |
| `--allow-scan` | — | run even if it scans a collection over 1 GB |

Limits and timeouts must be positive; skip must be nonnegative. Aggregation
`--limit` caps client-side output, not the work required by the pipeline. Put
appropriate `$match`, `$project`, and `$limit` stages in the pipeline to reduce
server work where semantics allow. Find queries do not compute an exact total
unless `--count` is supplied; text output says when `--limit` was reached. JSON
output doesn't, so compare the number of documents with your `--limit`.

```sh
mongoquery aggregate --env staging --service orders --collection orders \
  --pipeline '[{"$match":{"status":"paid"}},{"$group":{"_id":"$userId","n":{"$sum":1}}}]'
```

### Check a query's plan

```sh
mongoquery find --env production --service orders --collection orders \
  --query '{"userId":42}' --explain
```

`find`, `aggregate`, `count` and `distinct` accept `--explain`. It prints the
plan's stages, the indexes it uses and any full scans, without running the query.
Add `--format json` for MongoDB's complete explain output.

### Per-subcommand help

```sh
mongoquery find --help
mongoquery aggregate --help
mongoquery count --help
mongoquery distinct --help
mongoquery collections --help
```

### Machine-readable output

All database commands (`find`, `aggregate`, `count`, `distinct`, `collections`)
accept `--format json`. This emits canonical MongoDB Extended JSON, preserving
ObjectIDs, numeric types, dates, and decimals without string truncation or help
text. `--fields` still restricts displayed fields for find and aggregate.

```sh
mongoquery find --env staging --service orders --collection users \
  --format json > users.json
```

Find and aggregate return arrays of documents; distinct returns an array of
values; collections returns an array of names. With `find --count`, the result
is an object containing `results` and `total`. Count returns an object containing
`collection` and `matched` (or `estimate`). Empty result arrays are `[]`, not `null`.

Errors go to stderr and return a nonzero exit status. Subcommand `--help`
succeeds without requiring configuration. Unknown positional arguments are
rejected; supply all query options as flags.

## Safety

`mongoquery` enforces read-only behavior at two layers:

1. **In-process validation** — filters and pipelines are scanned before being sent to MongoDB. The following are rejected outright:
   - Aggregation stages: `$out`, `$merge`
   - Operators in filters, projections, and pipelines: `$where`, `$function`, `$accumulator`
2. **Connection-level enforcement** — use a database user with the `read` role only. The binary has no write operations (`InsertOne`, `UpdateMany`, etc.) and never will.

### Load on the server

- Reads go to a secondary when there is one. The command waits up to 5 s for a
  replica set's secondaries to answer before it falls back to the primary.
- `--timeout` covers the whole command. MongoDB gets it as `maxTimeMS`, so a query
  ends on the server even if `mongoquery` is killed or loses its connection.
- On Ctrl-C, `SIGTERM`, `SIGHUP` or a timeout, `mongoquery` also ends the query on
  the server right away.
- Before a query runs, its plan is checked. A full scan of a collection over 1 GB
  (uncompressed) is refused, and so is a `$lookup`, `$graphLookup` or `$unionWith`
  into one, unless a full index (not sparse or partial) serves the join.
  `--allow-scan` skips the check. If the plan or the size can't be read, the query
  runs, within its time limit.
- A query that uses an index can still be heavy: a wide range reads a lot.

### Running it for someone else

When a script, an SSH forced command or an AI agent's tool runner calls
`mongoquery`, set limits in its environment. Flags can't lift them, and a value
that can't be read is an error.

| Variable | Effect |
| --- | --- |
| `MONGOQUERY_MAX_TIMEOUT=60` | lowers any longer `--timeout` to this many seconds |
| `MONGOQUERY_ALLOW_SCAN=false` | refuses `--allow-scan` |
| `MONGOQUERY_EXIT_WITH_PARENT=true` | stops, and ends the query, when the parent process goes away (Linux and macOS) |

The last one is for callers whose disconnect doesn't reach `mongoquery` as a
signal, such as an SSH session without a terminal.

## Development

```sh
make fmt         # go fmt
make vet         # go vet
make test        # go test
make test-mongo  # go test against a throwaway MongoDB in Docker
make vuln        # govulncheck (version managed in go.mod)
make tidy        # go mod tidy
make clean       # remove built binary
```

CI uses the Go version in `go.mod` and runs formatting, vet, race tests (also
against a real MongoDB), builds, and vulnerability scanning. Dependabot checks Go modules (including development
tools) and GitHub Actions weekly.

## Releases

Releases use **CalVer `vYYYY.MM.DD.N`**: a UTC date with a daily sequence starting
at `1`, for example `v2026.11.17.1`, then `v2026.11.17.2`. Month and day use two
digits. Tags with invalid dates or nonpositive/zero-padded sequences are rejected.

1. Merge the release changes to `main` and wait for CI.
2. In GitHub's **Releases → Draft a new release**, create the CalVer tag targeting
   the intended `main` commit, generate release notes, and publish. Or use:

   ```sh
   gh release create v2026.11.17.1 --target main --generate-notes
   ```

3. The **Release** workflow checks out that exact tag, runs tests/vet/vulnerability
   checks, and attaches six archives (Linux/macOS/Windows, amd64/arm64), a
   `checksums.txt` manifest, and the generated Homebrew formula. Each binary embeds
   the release tag; each archive includes the license, README, and sample config.
4. After uploading, the workflow updates `jlimas/homebrew-tap` with platform-specific
   archive URLs and SHA-256 checksums. Users update with `brew update && brew upgrade mongoquery`.

Publishing triggers builds; wait for the workflow to finish before announcing
the release. Publishing a release through the UI or an authenticated `gh` session
triggers Actions; releases created by another workflow's default `GITHUB_TOKEN`
do not. Existing release assets are never overwritten. For a corrected release,
increment the daily sequence rather than moving a published tag.

The tap update uses the `HOMEBREW_TAP_SSH_KEY` Actions secret, a write-enabled
deploy key scoped only to `jlimas/homebrew-tap`. The main repository's token only
gets write access in the asset-upload job. If the tap update fails, fix access
and rerun only that failed job; do not rerun a successful asset upload.

To build release archives locally without publishing anything:

```sh
go run ./internal/release --version v2026.11.17.1 --output dist
```

The output directory must not already exist. Downloaded archives can be checked
with `sha256sum` on Linux or `shasum -a 256` on macOS against `checksums.txt`.
