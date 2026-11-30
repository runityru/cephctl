# AGENTS.md

Guidance for human contributors and AI coding agents (e.g. opencode) working in
this repository. Assumes access to a Go language server (LSP) and the
`agent-lsp` toolset. The goal is safe, minimal, verifiable changes to a tool
that **mutates live Ceph cluster configuration**.

## Project overview

`cephctl` is a small CLI that manages a Ceph cluster's configuration
declaratively: the desired state is a YAML spec, and the tool reconciles the
live cluster toward it via the native `ceph` CLI, applying changes only when
needed. It is a **high-privilege admin tool** — a mistake in `apply` or command
construction can change production cluster configuration. See `SPEC.md` for the
full functional and architectural spec.

## Guiding principles

cephctl is developed following **TDD, DDD, and SOLID**. There is no formal
style guide beyond these rules, but they are the contract for all contributors
and AI agents. Prefer small, focused, single-responsibility functions; keep each
abstraction layer isolated; and never break the test-isolation guarantees
below.

## Repository layout at a glance

- `cmd/cephctl` — cobra CLI entry point (`root.go`, `main.go`, `version.go`).
  Flags + env binding (`CEPHCTL_*`) live here.
- `commands/{apply,diff,dump,healthcheck}` — thin command adapters. Each takes
  a config struct holding **interfaces** (e.g. `service.Service`,
  `printer.Printer`), never concrete types.
- `service` — `Service` interface + implementation. `service/cluster_health` —
  one file per health check function.
- `ceph` — `Ceph` interface + implementation that shells out to the `ceph`
  binary. `ceph/config/spec/*` — YAML spec parsing/validation. `ceph/models` —
  DTO layer with `ToSvc()` conversion to `models` (business layer).
- `differ` — `Differ` interface; computes config diffs.
- `printer` — `Printer` interface; colored output.
- `models` — shared business models.

**Architecture rule** (from README "Split layers of abstraction"): each layer
is isolated — transport DTOs (`ceph/models`) from business models (`models`),
commands from services from the shell adapter. Preserve this layering when
adding features. The command layer is a thin orchestrator that wires a
`Service` + `Printer` and dispatches on `kind` — it contains no Ceph-execution
or diffing logic.

## Split layers of abstraction

- **Transport / command-execution layer** (`ceph/`) from the
  **business/domain layer** (`service/`, `models/`).
- **DTO models** (raw Ceph JSON in `ceph/models/`) from **business-logic
  models** (`models/`). Raw Ceph types are converted via `ToSvc()`; never leak
  raw DTOs into business logic.

## Write unit tests

There are many packages; each has a corresponding `*_test.go`. Do not skip
tests for new code. Tests use `testify` (`require` for assertions,
`suite`/`mock` where appropriate). Every major collaborator interface is backed
by a hand-written `mock.go` in its own package (e.g. `service/mock.go`,
`ceph/mock.go`, `differ/mock.go`, `printer/mock.go`) using `testify/mock` with
a compile-time `var _ Interface = (*Mock)(nil)` assertion — add a mock
alongside any new interface.

## Isolate tests (hard requirement)

Tests must be **fully isolated and reproducible** on a fresh machine with only
the Go compiler — no live cluster, no system Ceph binary, no system-wide config
files, no network. Specifically:

- **Any code that runs commands** (the `ceph` package) is tested against
  **emulation scripts** that fake the expected `ceph` CLI behavior. These live
  in package `testdata/` (e.g. `ceph/ceph_test.go` uses
  `New("testdata/ceph_mock_ClusterReport")`). Never point tests at a real
  `ceph` binary.
- **Command output payloads** (report/status/config-dump JSON, device lists)
  are captured **from real installations** and stored as fixtures, so the
  parsing tests exercise realistic data (see `ceph/models/status_test.go`,
  `report_test.go`, and the large expected `ClusterReport` in `ceph_test.go`).
  Do **not** fabricate payloads that don't reflect real Ceph output.
- Command stderr is wired to logrus at debug level, and tests set
  `log.SetLevel(log.TraceLevel)` in `init()`.

If you add a command or a parser, follow the same pattern: emulate the external
binary and use realistic payloads. When adding a health check or a new shell
command, add its mock stub + fixture and the corresponding `*_test.go`.

### Mocks: real implementation vs boundary mocks

Two distinct isolation mechanisms — do not over-mock or under-mock:

- **Real implementation (no mocks)** for pure logic, in-memory domain rules,
  and parsing (`differ`, `service/cluster_health/*`, `ceph/models`, spec
  parsing, spec-file parsing in `commands/*`).
- **Real exec + emulated CLI** at the process-execution boundary (the `ceph`
  package): bash scripts in `ceph/testdata/` — some **assert the exact expected
  argv** (exit non-zero on mismatch, e.g. `ceph_mock_ApplyCephOSDConfigOption`),
  others **emit real payloads** (e.g. `ceph_mock_ClusterReport`).
- **Testify mocks** at cross-package boundaries (`ceph.Mock`, `differ.Mock`,
  `service.Mock`, `printer.Mock`), used only to substitute the _next layer
  down_, never the code under test.

Rule of thumb: _real implementation for pure logic/parsing; mock only the
boundary._

## Build / test / lint / vet / format workflow

Use the `Makefile` targets; the CI (`.github/workflows/verify.yml`) runs the
same checks. Run the full suite before finishing any change:

| Target           | Command                                                   | Purpose                                                 |
| ---------------- | --------------------------------------------------------- | ------------------------------------------------------- |
| `make build`     | `goreleaser build --snapshot --clean`                     | Build binaries for all supported platforms (goreleaser) |
| `make test`      | `go test ./...`                                           | Run all tests                                           |
| `make vet`       | `go vet ./...`                                            | Static vetting                                          |
| `make lint`      | `golangci-lint run ./...`                                 | Lint                                                    |
| `make fmt`       | `gofmt -w $(find . -name '*.go' -not -path './vendor/*')` | Format all Go source                                    |
| `make fmt-check` | `gofmt -l ...` (fails if non-empty)                       | Verify formatting (must pass in CI)                     |
| `make run`       | `go run ./cmd/cephctl`                                    | Dev run from source                                     |
| `make clean`     | `rm -rf dist bin`                                         | Remove build artifacts                                  |

### What CI runs

`.github/workflows/verify.yml` runs **5 independent jobs** on `ubuntu-latest`
(triggered on push to `master` and on PR events): `hadolint` (Dockerfile),
`markdownlint`, `unittests` (Go `1.26.x` + `make test`), `lint`
(golangci-lint **v2.15.0** + `make lint`), and `build` (goreleaser ~> v2,
all platforms).

> Note: CI runs `make test`, `make lint`, and `make build`. It does **not**
> currently run `make vet` or `make fmt-check` — these are part of the local
> gate (below).

### Minimum local gate before commit / MR

```shell
make test        # isolated unit tests — must pass
make lint        # golangci-lint v2.15.0 — must pass
make vet         # go vet — must pass (not enforced in CI, run locally)
make fmt-check   # formatting gate — must pass (not enforced in CI, run locally)
make build       # goreleaser snapshot build across all platforms
```

Keep Go at `1.26.x` locally to match CI, and pin `golangci-lint` to `v2.15.0`
(CI installs it explicitly) so the local lint result matches CI.

## Go style

- **Errors:** wrap errors with `github.com/pkg/errors` (`errors.Wrap`,
  `errors.Errorf`) to preserve context; define sentinel errors (`var Err... =
errors.New(...)`) for expected failures.
- **Pointers:** use `github.com/teran/go-ptr` (`ptr.String(...)`) for optional
  fields (e.g. `OldValue`/`Value *string` in `CephConfigDifference`).
- **Logging:** use `logrus`, with structured fields
  (`log.WithFields(log.Fields{...}).Tracef(...)`); use `Tracef`/`Debugf` for
  verbosity, never `fmt.Println` for diagnostics.
- **Interfaces:** define small consumer-side interfaces at the point of use
  and return concrete types / interface values via constructor funcs
  (`New(...)`) that hide the implementation struct.
- **Typed constants:** use defined string types for enums
  (`CephConfigDifferenceKind`, `ClusterHealthIndicatorStatus`,
  `ClusterHealthIndicatorType`) rather than raw strings.
- **Context:** thread `context.Context` as the first parameter through all
  functions that perform IO or execute commands.
- **Imports:** stdlib first, then third-party, then the project module —
  grouped by blank lines (gofmt/goimports ordering). Aliases used to
  disambiguate packages (e.g. `applyCmd`, `clusterHealth`, `cephModels`).

## Mandatory change-safety workflow (do this for every edit)

Run these in order for **any** file you edit. This prevents silent breakage of
a tool that applies real cluster changes.

1. **`blast_radius`** (or `find_references` / `explore_symbol`) before touching
   a symbol. Enumerate all exported symbols in the target file and partition
   their callers into test vs non-test. Understand every production caller
   before changing behavior.
2. **`preview_edit`** (or `safe_apply_edit`) before writing. Verify the edit
   introduces **zero** new diagnostics (net delta == 0) before applying.
3. **`apply_edit`** / `replace_symbol_body` to make the change.
4. **`get_diagnostics`** after the change to confirm nothing broke in the
   edited file — and in every other file the symbol's callers live in.
5. **`run_build`** and **`run_tests`** (or `make test`) at the end for the
   whole workspace.

Rules that follow:

- **Do not change production logic until you understand all callers.** The
  `Service`, `Ceph`, `Differ`, and `Printer` interfaces are exported and
  injected across packages; changing a method signature or behavior ripples
  through `commands/*` and `cmd/cephctl`.
- **Be cautious refactoring exported symbols.** These are the library surface
  (the README explicitly allows using cephctl as a library). Renames must go
  through `rename_symbol` with a dry run, and you must audit cross-package
  callers — don't hand-edit each site.

## Two-independent-agents rule for production logic

Changes to **production** logic (anything outside `*_test.go` and `testdata/`)
that alters behavior — especially `ceph` command construction, `service`
apply/diff flow, `differ` diff semantics — must be reviewed by two independent
agents before being considered done:

- **`developer`** — owns the implementation: writes the change, makes the diff
  minimal, keeps layers separated.
- **`qa`** — independently verifies: writes/updates the isolated unit tests,
  runs `make test` + `make lint`, checks the change preserves test isolation
  and interface contracts.

Reconciliation:

1. `developer` produces the implementation **and** a short written rationale
   (what changed, why, which callers were checked).
2. `qa` reviews that rationale against the actual callers (`find_references`),
   the tests, and `make vet` / `make lint` output.
3. If `qa` disagrees, they return concrete, minimal counter-proposals;
   `developer` revises. Disagreement is resolved **in favor of the reviewer**
   on anything touching live-cluster safety (command construction, shell
   quoting, apply semantics).
4. Only after both agree is the change considered mergeable.

This rule exists because cephctl mutates real clusters — an error in
`ceph/ceph.go` (`mkCommand`, shell quoting) or the apply loop can change
production configuration. (Tests, docs, and configuration may be edited by a
single agent.)

## Using the LSP / code-intelligence tools

- **Navigation:** `find_references` before renaming/deleting any symbol;
  `explore_symbol` for the full picture (type, source, callers, test callers)
  of an unfamiliar symbol; `go_to_definition` / `find_symbol` to locate things;
  `list_symbols` for a file's outline.
- **Verification:** `run_build` (compiles), `run_tests` (isolated unit tests),
  `get_diagnostics` (per-file errors), `make vet` / `make lint` for static
  analysis.
- **Editing:** `preview_edit` / `safe_apply_edit` (apply only if net delta ==
  0), `replace_symbol_body` for whole-function body swaps resolved by symbol
  name (prefer over fragile text matching), `simulate_edit` +
  `evaluate_session` for exploring what-if changes without touching disk.
- **Dead code removal:** `safe_delete_symbol` — deletes a symbol only if it has
  zero references across the workspace. Use it instead of manually deleting
  "unused" code you only _think_ is unused.

The LSP toolset resolves symbols semantically; trust its references over
grep-style text searches.

## Cross-platform

The `ceph` package shells out via `mkCommand`, with per-OS files
(`cmd_linux.go`, `cmd_darwin.go`, `cmd_freebsd.go`, `cmd_windows.go`). Command
arguments are single-quoted and escaped in `handleArg`. When touching command
construction, verify you don't break shell quoting or one of the platform
files. The Windows build is untested against real Ceph — treat its escaping as
a documented caveat.

## What to avoid

- **Do not write manual text/regex edits where a symbol-aware LSP tool exists.**
  For renames use `rename_symbol`; for function-body replacement use
  `replace_symbol_body`; for deletion use `safe_delete_symbol`. Text edits are
  fragile and can silently hit the wrong occurrence.
- **Do not break test isolation.** Never make tests call a real `ceph` binary,
  rely on host config files, or require network. Keep all fixtures under
  `testdata/`.
- **Do not add external dependencies unless necessary.** The module is
  deliberately lean (see `go.mod`). Before adding a dependency, confirm the
  standard library or an existing module (e.g. `r3labs/diff`, `cobra`,
  `testify`) can't do the job, and get the two-agent review to agree on the
  cost/benefit. New deps affect the supply chain and the Docker image.
- **Do not bypass the change-safety workflow** or ship production changes
  without the two-agent review.
- **Do not weaken the apply path.** `ApplyCephConfig` /
  `ApplyCephOSDConfig` mutate the cluster based on computed diffs; preserve the
  "apply only if needed" guarantee.

## Where things live (package → purpose)

| Package                                                           | Purpose                                                                                                                                    |
| ----------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------ |
| `cmd/cephctl/`                                                    | Entrypoint: `main.go`, cobra root wiring (`root.go`), `version.go`.                                                                        |
| `commands/apply/`                                                 | `apply` command handler — parses the spec file and applies each document idempotently.                                                     |
| `commands/diff/`                                                  | `diff` command handler — prints the colored changelog.                                                                                     |
| `commands/healthcheck/`                                           | `healthcheck` command handler — runs the fixed indicator set and prints the report.                                                        |
| `commands/dump/cephconfig/`                                       | `dump cephconfig` — emits running `ceph config` as a `CephConfig` YAML spec.                                                               |
| `commands/dump/cephosdconfig/`                                    | `dump cephosdconfig` — emits running OSD params as a `CephOSDConfig` YAML spec.                                                            |
| `service/`                                                        | Application/business-logic service: implements `Service` (Apply/Diff/Dump/CheckClusterHealth), orchestrates `ceph.Ceph` + `differ.Differ`. |
| `service/cluster_health/`                                         | One file per health check; each exports a `ClusterHealthCheck` func.                                                                       |
| `differ/`                                                         | Configuration diffing using `r3labs/diff/v3`; `flatten_map.go` flattens nested `CephConfig`.                                               |
| `ceph/`                                                           | Low-level adapter that executes the `ceph` binary CLI; shell-command construction in `cmd*.go`, argument escaping in `cmd.go`.             |
| `ceph/models/`                                                    | DTOs for raw Ceph JSON (`Report`, `Status`, `Device`, `ConfigOption`) with `ToSvc()` conversions.                                          |
| `ceph/config/spec/`                                               | Spec-file parsing: reads the YAML stream, extracts `kind` + `spec` per document.                                                           |
| `ceph/config/spec/cephconfig/`, `ceph/config/spec/cephosdconfig/` | Construct the corresponding `models` value from a document's raw `spec` (incl. default application for CephOSDConfig).                     |
| `models/`                                                         | Domain/service-layer models: configs, diffs, `ClusterReport`, `ClusterStatus`, `ClusterHealthIndicator`, `Device`, typed enums.            |
| `printer/`                                                        | Output abstraction for colorized printing (via `fatih/color`).                                                                             |
| `examples/`                                                       | `config.yaml` — a runnable multi-document example of both kinds.                                                                           |

**When adding a feature:** decide which layer owns it, add the model in
`models/`, the execution in `ceph/`, the diff logic in `differ/`, the business
logic in `service/` (and, if health-related, a check file in
`service/cluster_health/`), and the thin handler + cobra wiring in `commands/`
and `cmd/cephctl/`. Cover each layer with an isolated unit test using the
package's mock and `testdata/` fixtures, then run the full Makefile gate.

## Definition of done

A change is done only when **all** of the following hold:

- [ ] Change-safety workflow followed: `blast_radius` → `preview_edit` →
      `apply` → `get_diagnostics`, and `run_build` / `run_tests` pass for the
      workspace.
- [ ] `make test` passes and `make vet` / `make lint` are clean (CI parity).
- [ ] Test isolation preserved: no real `ceph` binary, host config, or network
      in tests; fixtures live under `testdata/` and reflect real Ceph output.
- [ ] Interfaces and their handwritten mocks updated together (compile-time
      `var _ X = (*Mock)(nil)` assertion still holds).
- [ ] All production callers of any changed/renamed/deleted exported symbol
      were identified and audited.
- [ ] Production-logic changes reviewed and agreed by **two independent
      agents** (developer + qa); reviewer wins on anything touching live-cluster
      safety.
- [ ] No new external dependencies unless justified and agreed by the
      two-agent review.
- [ ] Formatting clean (`gofmt` / `make fmt-check`); cross-platform
      `cmd_*.go` files unaffected.
