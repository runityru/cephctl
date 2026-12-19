# cephctl — Specification

## 1. Overview

`cephctl` is a small CLI utility that manages a Ceph cluster's configuration
**declaratively**: the operator describes the desired end state in a YAML file,
and the tool reconciles the running cluster toward it, applying changes
**only when needed** (idempotent).

Its defining architectural choice is that it does **not** talk to the Ceph API
directly (no librados, no `ceph mgr` gRPC, no direct monitor connections).
Instead, every read and write operation is expressed as a **native Ceph CLI
invocation** (`ceph config set`, `ceph config rm`, `ceph osd set-*`, `ceph
report`, `ceph status`, `ceph device ls`, `ceph config dump`). This places
cephctl in the "operator tooling" layer rather than the "SDK / library" layer:

- **No daemon, no long-running state.** cephctl is a batch command executed on
  demand (`apply`, `diff`, `dump`, `healthcheck`, `version`).
- **Zero coupling to Ceph release internals.** Because it shells out to the
  `ceph` binary, it inherits whatever protocol/auth (cephx, caps) and version
  compatibility that binary provides.
- **Portable execution location.** The only hard dependency is a reachable,
  configured `ceph` binary — local, in a container (drop-in `cephadm shell`
  image), or on a remote host reached over SSH (same interface in all cases).

Value proposition over raw `ceph` commands:

1. a human-readable, version-controllable declarative spec;
2. `apply`-only-what-changed semantics (idempotent convergence via diffing);
3. a healthcheck that surfaces non-obvious issues (metadata-size spillover,
   muted checks, mixed daemon versions, IP collisions, device wear-out).

### Language and scope of this document

`SPEC.md` is written in English. It defines the functional requirements, the
declarative formats, the architecture, the testing strategy, the security
model, and the compatibility matrix. Operational conventions for contributors
and AI agents live in `AGENTS.md`.

## 2. Functional Requirements and CLI

### 2.1 Stack

Go 1.27.5; `cobra` (CLI); `gopkg.in/yaml.v3` (declarative specs);
`sirupsen/logrus` (logging); `fatih/color` (colored output);
`r3labs/diff/v3` (configuration diffing); `creasty/defaults` (defaults for
CephOSDConfig); `pkg/errors` (error wrapping); `testify` (tests).

### 2.2 Global flags (persistent)

| Flag            | Shorthand | Default         | Env var               | Meaning                                                                 |
| --------------- | --------- | --------------- | --------------------- | ----------------------------------------------------------------------- |
| `--ceph-binary` | `-b`      | `/usr/bin/ceph` | `CEPHCTL_CEPH_BINARY` | Path (or shell command) used to invoke Ceph, e.g. `ssh user@mon01 ceph` |
| `--debug`       | `-d`      | `false`         | `CEPHCTL_DEBUG`       | Enable debug logging (logrus `DebugLevel`)                              |
| `--trace`       | `-t`      | `false`         | `CEPHCTL_TRACE`       | Enable trace logging (logrus `TraceLevel`, "debug on steroids")         |
| `--color`       | `-c`      | `true`          | `CEPHCTL_COLOR`       | Colorize diff/healthcheck output                                        |

**Env-variable semantics:** each env variable is applied as the **default**
value for its flag. If the user sets the flag explicitly (`f.Changed`), the env
value is ignored — i.e. _env = default, explicit flag wins_. Boolean env values
are truthy for `1`, `true`, `yes`, `on` (case/space-insensitive); anything else
is falsy.

Logging: with `--trace` or `--debug` the formatter switches to
`TextFormatter{FullTimestamp: true}`. Subprocess stderr is streamed to logrus
at debug level. In trace mode every executed command and its stdout payload are
logged (see §8 for the security implications).

### 2.3 Commands

| Command              | Args      | Description                                                                   |
| -------------------- | --------- | ----------------------------------------------------------------------------- |
| `apply <filename>`   | exactly 1 | Apply the declarative spec(s) in the file, idempotently (only changed values) |
| `diff <filename>`    | exactly 1 | Show the difference between the running and the desired configuration         |
| `dump cephconfig`    | 0         | Dump the running `ceph config` as a `CephConfig` spec                         |
| `dump cephosdconfig` | 0         | Dump OSD operational params as a `CephOSDConfig` spec                         |
| `healthcheck`        | 0         | Run all cluster health indicators and print a report                          |
| `version`            | 0         | Print version and build timestamp, then exit                                  |
| `dump`               | 0         | Group command; without a child prints help                                    |

The command layer is thin: each command constructs a `service.Service`
(`service.New(ceph.New(cephBinary), differ.New())`) and, where output is
needed, a `printer.Printer` (`printer.New(colorize)`), then delegates to the
corresponding package in `commands/`.

**`apply`** — parse the spec file into one or more documents (`kind` + `spec`);
dispatch on `kind` (case-insensitive: `cephconfig` / `cephosdconfig`); compute
the diff and push only the differing entries (no-op if the cluster already
matches). `CephConfig` changes: `add`/`change` → `ceph config set <section>
<key> <value>`; `remove` → `ceph config rm <section> <key>`. `CephOSDConfig`
changes: each changed key → the matching `ceph osd set-*` command. Unknown
`kind` → error `unexpected specification kind: \`<kind>\``.

**`diff`** — parses the same spec file, computes the diff for each document,
and prints a colored changelog without applying anything. `CephConfig`: `+`
green adds, `~` yellow changes (`old -> new`), `-` red removals.
`CephOSDConfig`: `~` yellow per changed key. Multi-document files print a
`kind:` header before a block that has changes. Colorization honors `--color`.

**`dump`** — emits the running configuration back in the same declarative YAML
shape (`kind:` + `spec:`), suitable for re-applying or migrating to another
cluster. `dump cephconfig` sources from `ceph config dump --format=json`;
`dump cephosdconfig` derives OSD fields from the cluster report.

**`healthcheck`** — runs a fixed set of 13 health checks and prints one line
per indicator in the form `[<STATUS>] <INDICATOR> = <value>`, where status is
`GOOD` (green), `AT_RISK` (yellow), `DANGEROUS` (red), or `UNKNOWN` (red by
default). See §6 for the full indicator table.

**`version`** — prints `cephctl v<appVersion> / built at <buildTimestamp>`.
`appVersion`/`buildTimestamp` are compile-time injected via ldflags (see
`.goreleaser.yaml`); defaults `n/a (dev build)` / `undefined`.

## 3. Declarative Configuration Format

A spec file is a YAML stream that may contain **one or more documents separated
by `---`** (`yaml.Decoder` reads until `io.EOF`). Each document has exactly two
mandatory top-level fields:

- `kind` — selects the configuration type. Matching is **case-insensitive**
  (`CephConfig` / `CephOSDConfig`).
- `spec` — the configuration payload.

### 3.1 `kind: CephConfig`

**Type:** `map[string]map[string]string` — a nested map of _section → key →
value_, where all values are strings.

| Element   | Type             | Description                                                                                      |
| --------- | ---------------- | ------------------------------------------------------------------------------------------------ |
| `section` | string (map key) | Any valid Ceph config section: `global`, `mon`, `osd`, `osd.<id>`, `mgr`, `client.radosgw`, etc. |
| `key`     | string (map key) | Any valid Ceph configuration parameter in that section                                           |
| `value`   | string           | The value as a string (YAML strings, quoted or unquoted; numbers coerced to strings)             |

```yaml
kind: CephConfig
spec:
  global:
    rbd_cache: "true"
    osd_pool_default_size: "3"
  client.radosgw:
    rgw_cache_lru_size: "100"
  osd:
    rocksdb_perf: "true"
```

Maps to `ceph config set <section> <key> <value>` (add/change) and
`ceph config rm <section> <key>` (remove). Internally the nested map is
flattened with a `:::` separator (`section:::key`) and diffed with
`r3labs/diff`; the diff produces three change kinds — `add`, `change`,
`remove`.

> **Note on the config store vs `ceph.conf`.** `ceph config set` writes to the
> monitor config store (runtime-applicable for most parameters) and does
> **not** touch `ceph.conf` on disk. Diff/apply is therefore a reconciliation
> of the config _store_, not a full file reconciliation. Also, `ceph config
dump` returns _effective_ values, so a value set at multiple levels
> (mon/global/daemon) can show literal-diff noise; `ceph config rm` resets to
> the inherited/compiled default rather than "removing" in the file sense.

### 3.2 `kind: CephOSDConfig`

**Type:** a struct of 5 fields with defaults applied by `creasty/defaults`
before YAML unmarshalling (fields omitted from the spec keep their defaults).

| Field (`yaml` / `diff`)     | Go type   | Default  | Maps to `ceph` command                              |
| --------------------------- | --------- | -------- | --------------------------------------------------- |
| `allow_crimson`             | `bool`    | `false`  | `ceph osd set-allow-crimson --yes-i-really-mean-it` |
| `backfillfull_ratio`        | `float32` | `0.9`    | `ceph osd set-backfillfull-ratio <v>`               |
| `full_ratio`                | `float32` | `0.95`   | `ceph osd set-full-ratio <v>`                       |
| `nearfull_ratio`            | `float32` | `0.85`   | `ceph osd set-nearfull-ratio <v>`                   |
| `require_min_compat_client` | `string`  | `"reef"` | `ceph osd set-require-min-compat-client <v>`        |

Allowed values for `require_min_compat_client`: `luminous`, `nautilus`,
`octopus`, `pacific`, `quincy`, `reef`, `squid`.

```yaml
kind: CephOSDConfig
spec:
  allow_crimson: false
  backfillfull_ratio: 0.9
  full_ratio: 0.95
  nearfull_ratio: 0.85
  require_min_compat_client: reef
```

Unlike `CephConfig`, `CephOSDConfig` has **no removal concept** — every changed
field is applied via its `set-*` command; only `update` diffs are supported (an
unknown diff operation returns `ErrUnexpectedOperationType`). Any field name
that is not one of the five returns `unexpected key: \`<key>\``.

> **Note — two distinct stores.** `CephConfig` = the monitor **config store**
> (`ceph config set/rm`, per-section, mostly runtime-applicable);
> `CephOSDConfig` = **osdmap** operational flags/ratios (`ceph osd set-*`,
> cluster-wide, mostly require care). They are different stores and must never
> be conflated.

### 3.3 Multi-document example

```yaml
---
kind: CephConfig
spec:
  global:
    rbd_cache: "true"
  client.radosgw:
    rgw_cache_lru_size: "100"
---
kind: CephOSDConfig
spec:
  allow_crimson: false
  backfillfull_ratio: 0.9
  full_ratio: 0.95
  nearfull_ratio: 0.85
  require_min_compat_client: reef
```

## 4. Command Execution Model

All Ceph interactions run the configured `ceph-binary` through a shell wrapper
(`sh -c` on Linux/Darwin/FreeBSD, `cmd.exe /C` on Windows) via
`exec.CommandContext` (context-aware, so commands are cancelled with the parent
context). Arguments are shell-escaped (backslashes and single quotes escaped,
then each arg single-quoted) and joined after the binary path. Subprocess
stderr is piped to logrus at debug level.

The underlying `ceph` commands used:

| Purpose              | Command                                                                                                                         |
| -------------------- | ------------------------------------------------------------------------------------------------------------------------------- |
| Apply config option  | `ceph config set <section> <key> <value>`                                                                                       |
| Remove config option | `ceph config rm <section> <key>`                                                                                                |
| Dump config          | `ceph config dump --format=json`                                                                                                |
| Cluster report       | `ceph report --format=json`                                                                                                     |
| Cluster status       | `ceph status --format=json`                                                                                                     |
| List devices         | `ceph device ls --format=json`                                                                                                  |
| OSD set-*            | `ceph osd set-allow-crimson`, `set-backfillfull-ratio`, `set-full-ratio`, `set-nearfull-ratio`, `set-require-min-compat-client` |

## 5. Architecture and Design

### 5.1 Layers and data flow

The codebase is organized as a strict dependency hierarchy of Go packages under
module `github.com/runityru/cephctl`. Each layer depends only on layers below
it; `cmd/cephctl` (the CLI composition root) is the only package that imports
from all others.

```text
cmd/cephctl            ── cobra CLI: flag/env parsing, wires the object graph
   │
commands/{apply,diff,dump,healthcheck}
   │                     ── thin, testable command handlers; parse spec, orchestrate
   ▼
service                ── application service layer: orchestrates ceph + differ
   │                     ── service/cluster_health: health-check functions
   ▼
differ  ────────────►   ── pure diff computation (r3labs/diff) → change list
   ▼
ceph                   ── adapter: wraps the `ceph` CLI via exec, JSON in/out
   │                     ── ceph/models: DTO structs mirroring `ceph report` JSON
   │                     ── ceph/config/spec: YAML spec decoding
   ▼
models                 ── shared domain models (no dependencies)
```

- **`models`** — bottom layer; pure data types (no imports from other cephctl
  packages): `CephConfig`, `CephOSDConfig`, `ClusterReport`, `ClusterStatus`,
  `ClusterHealthIndicator`, `Device`, `CephConfigDifference`,
  `CephOSDConfigDifference`.
- **`ceph`** — transport/adapter layer; depends on `models`. Exposes the
  `ceph.Ceph` interface (`ApplyCephConfigOption`, `ApplyCephOSDConfigOption`,
  `ClusterReport`, `ClusterStatus`, `DumpConfig`, `ListDevices`,
  `RemoveCephConfigOption`). The **only** layer that shells out to the OS.
  `ceph/models` holds DTO structs mirroring raw `ceph report`/`ceph status`
  JSON with `ToSvc()` conversions into `models` (explicit **DTO ↔ domain-model
  separation**). `ceph/config/spec` decodes the declarative YAML.
- **`differ`** — pure computation layer; `differ.Differ` interface
  (`DiffCephConfig`, `DiffCephOSDConfig`). No I/O — fully unit-testable.
- **`service`** — application/orchestration layer; `service.Service` interface
  (`ApplyCephConfig`, `ApplyCephOSDConfig`, `DiffCephConfig`,
  `DiffCephOSDConfig`, `CheckClusterHealth`, `DumpConfig`, `DumpOSDConfig`).
  Composes `ceph.Ceph` and `differ.Differ`, implements the **diff-then-apply**
  convergence loop, aggregates cluster data for healthchecks.
  `service/cluster_health` defines the `ClusterHealthCheck` function type and
  the check implementations.
- **`printer`** — presentation layer; `printer.Printer` interface
  (`Green/Red/Yellow/HiRed/Printf/Println`) wrapping `fatih/color`.
- **`commands/*`** — command handlers; each takes an explicit config struct of
  injected dependencies plus a `context.Context`. No direct Ceph/OS interaction.
- **`cmd/cephctl`** — composition root; cobra command tree, persistent flags,
  env-variable fallbacks, and wiring
  (`service.New(ceph.New(cephBinary), differ.New())`,
  `printer.New(colorize)`).

### 5.2 Domain model

Two distinct concerns: **declarative configuration** and **cluster health**.

- **`CephConfig`** — `map[string]map[string]string`; each entry maps 1:1 to
  `ceph config set <section> <key> <value>` (or `ceph config rm`). Differences
  are `CephConfigDifference{Kind, Section, Key, OldValue, Value}` with
  `Kind ∈ {add, change, remove}`.
- **`CephOSDConfig`** — a fixed struct of OSD-level operational parameters
  (see §3.2); differences are `CephOSDConfigDifference{Key, OldValue, Value}`
  (UPDATE-only).

Health is modeled as a list of **indicators**, each produced by an independent
check function:

- **`ClusterHealthIndicator`** — `{Indicator ClusterHealthIndicatorType,
CurrentValue string, CurrentValueStatus ClusterHealthIndicatorStatus}`.
- **`ClusterHealthIndicatorType`** — enumerated identifiers: `ALLOW_CRIMSON`,
  `CLUSTER_STATUS`, `INACTIVE_PGS`, `IP_COLLISION`, `MON_DOWN`,
  `MUTES_AMOUNT`, `OSD_DOWN`, `OSD_METADATA_SIZE`,
  `OSD_NUM_DAEMON_VERSIONS`, `OSD_OUT`, `QUORUM`, `DOWN_PGS`,
  `UNCLEAN_PGS`, `DEVICE_HEALTH_WEAROUT`. Each documents its GOOD /
  AT_RISK / DANGEROUS thresholds and rationale.
- **`ClusterHealthIndicatorStatus`** — the four-valued verdict enum: `GOOD`
  (healthy), `AT_RISK` (degraded but not immediately dangerous), `DANGEROUS`
  (serious), `UNKNOWN` (unclassifiable value; default fallback).

The checks run against a **`ClusterReport`** — a rich aggregated snapshot
derived from the raw `ceph report` JSON and the device list (`ceph device ls`).
A complementary **`ClusterStatus`** model (from `ceph status`) provides health
severity and down-component counts. The mapping from raw `ceph report` DTOs
(`ceph/models`) to business models happens once in `Report.ToSvc()`.

### 5.3 Design principles

The architecture encodes the project's stated guidelines — **TDD, DDD, and
SOLID** — concretely:

- **Separation of layers / dependency inversion (SOLID-D).** Every boundary is
  an interface (`ceph.Ceph`, `differ.Differ`, `service.Service`,
  `printer.Printer`); command handlers are pure functions over injected
  dependencies (no globals, no package-level state). This keeps layers
  trivially testable and re-usable as a library (cephctl uses no internal
  packages by design).
- **Single responsibility (SOLID-S).** `ceph` owns process execution and JSON
  decoding; `differ` owns diff computation; `service` owns orchestration and
  the convergence loop; `printer` owns presentation; `commands` own CLI
  semantics.
- **Open/closed & strategy pattern for healthchecks.** The `ClusterHealthCheck`
  function type makes the healthcheck list **open for extension** (add a check
  function, register it in `commands/healthcheck`) while
  `CheckClusterHealth` stays **closed for modification**.
- **DTO / domain-model separation (DDD).** Raw Ceph JSON shapes live in
  `ceph/models`; clean business aggregates in `models`; a single explicit
  mapping point (`Report.ToSvc()`) decouples the domain from Ceph's wire format.
- **Isolated, deterministic tests (TDD).** Tests never depend on a live
  cluster, system binaries, or system-wide config (see §7).
- **Explicit error propagation.** `github.com/pkg/errors` wrapping throughout;
  `context.Context` threaded through every operation (enables cancellation and
  termination of hung subprocesses via `exec.CommandContext`).

### 5.4 Non-functional requirements

- **Extensibility (new config kinds & healthchecks).** The pipeline is keyed on
  the YAML `kind` string. Adding a new kind requires: (a) a spec decoder under
  `ceph/config/spec/<kind>`, (b) `Apply`/`Diff`/`Dump` methods on the
  `service.Service` and `ceph.Ceph` interfaces, and (c) a dispatch case in the
  `apply`/`diff` commands plus a `dump <kind>` subcommand. Healthchecks are
  purely additive (implement `ClusterHealthCheck`, then list it in
  `commands/healthcheck`).
- **Cross-platform portability.** Builds for FreeBSD, Linux, macOS, Windows
  (amd64v1/v2/v3 + arm64) via goreleaser. The command-execution seam is
  isolated in `ceph/cmd*.go` with build-tagged `shellCommand`/`shellArg`
  constants (`sh -c` vs `cmd.exe /C`); arg escaping centralized in `handleArg`.
- **Remote-cluster access (SSH).** `ceph-binary` is a configurable string, so
  operators point at a remote cluster by passing an SSH-prefixed command
  (`cephctl --ceph-binary='ssh user@mon01 ceph' healthcheck`). All SSH/auth
  concerns are delegated to `ssh` + Ceph's own `ceph.conf`/cephx setup.
- **Observability & debuggability.** `--debug`/`--trace` set logrus verbosity;
  the `ceph` layer logs every prepared command and its output at trace level,
  and `differ` logs the generated changelog.
- **Deterministic, dependency-free testing** (§7) and a fixed compatibility
  matrix: **Ceph 18.2 (Reef) and 19.2 (Squid)** only — older releases are
  untested and unsupported.

## 6. Health Check Indicators

`cephctl healthcheck` runs these 13 checks (in this order) and reports each as
`GOOD`, `AT_RISK`, `DANGEROUS`, or `UNKNOWN`. Thresholds below are taken
verbatim from the check implementations.

| Indicator                 | Category         | GOOD               | AT_RISK           | DANGEROUS        | Semantics / value                                                                                                     |
| ------------------------- | ---------------- | ------------------ | ----------------- | ---------------- | --------------------------------------------------------------------------------------------------------------------- |
| `CLUSTER_STATUS`          | overall          | `HEALTH_OK`        | `HEALTH_WARN`     | `HEALTH_ERR`     | Overall cluster health from `ceph report`; anything else → UNKNOWN. Value = the raw health string.                    |
| `QUORUM`                  | monitors         | all mons in quorum | some mons missing | —                | `NumMonsInQuorum < NumMons` → AT_RISK. Value: `"<in_quorum> of <total>"`.                                             |
| `OSD_DOWN`                | OSD              | 0                  | >0                | —                | `NumOSDs - NumOSDsUp`; value `"<down> of <total>"`.                                                                   |
| `OSD_OUT`                 | OSD              | 0                  | >0                | —                | `NumOSDs - NumOSDsIn`; value `"<out> of <total>"`.                                                                    |
| `MUTES_AMOUNT`            | health           | 0                  | >0                | —                | Muted health checks can mask real issues. Value `"<muted> of <checks>"`.                                              |
| `DOWN_PGS`                | placement groups | 0                  | —                 | >0               | PGs stored on down OSDs with no available copy. Value `"<down> of <total>"`.                                          |
| `UNCLEAN_PGS`             | placement groups | 0                  | >0                | —                | PGs not in `clean` state (recovering/backfilling — normal during maintenance). Value `"<unclean> of <total>"`.        |
| `INACTIVE_PGS`            | placement groups | 0                  | —                 | >0               | PGs not in `active` state (cannot serve IO). Value `"<inactive> of <total>"`.                                         |
| `ALLOW_CRIMSON`           | OSD              | disabled (`false`) | enabled (`true`)  | —                | Whether the experimental Crimson OSD flag is set. Value = bool string.                                                |
| `OSD_METADATA_SIZE`       | storage          | 0–7%               | >15%              | >20%             | Metadata (`block.db`) usage as % of total OSD capacity: `100 / capacity * usedMeta`. Value = `"<pct>%"` (2 decimals). |
| `OSD_NUM_DAEMON_VERSIONS` | versions         | 1                  | 2                 | >2               | Distinct OSD daemon versions running. Value = count.                                                                  |
| `IP_COLLISION`            | networking       | no collisions      | —                 | collisions found | Duplicate front or back IP shared by 2+ OSD hosts. Value = human-readable message.                                    |
| `DEVICE_HEALTH_WEAROUT`   | hardware         | no worn devices    | wear >50%         | wear >75%        | Devices with OSD daemons whose wear exceeds 0.5 / 0.75. Value = `">50%: N device(s); >75%: N device(s)"`.             |

Notes:

- `MON_DOWN` is **defined** as an indicator type in `models/clusterhealth.go`
  (mons not up → AT_RISK), but is **not** among the checks currently registered
  in the `healthcheck` command; only the 13 checks above run.
- Each indicator object is `{Indicator, CurrentValue, CurrentValueStatus}`; the
  printer maps status → color (`GOOD` green, `AT_RISK` yellow, `DANGEROUS` red,
  default/`UNKNOWN` hi-red).

### 6.1 Known threshold inconsistency (`OSD_METADATA_SIZE`)

There is a documented inconsistency to resolve: the doc comment
(`clusterhealth.go`) says GOOD `0–7`, AT_RISK `>15`, DANGEROUS `>20`, and the
README table says GOOD `≤7%`, but the **implementation** marks anything `≤15%`
as GOOD, leaving the `7–15` band unspecified, and returns `UNKNOWN` for `0%`
(no metadata reported). The spec should pick one model (e.g. GOOD `0–7`,
AT_RISK `7–15`, DANGEROUS `>15`) and decide whether `0` means "no data"
(UNKNOWN) or "good". Note the metric is a **capacity proxy**
(`TotalOSDUsedMetaKB / TotalOSDCapacityKB`), not a precise `block.db`
utilization figure.

## 7. Testing Strategy

cephctl is tested with **fully isolated unit tests**. Tests never talk to a
real Ceph cluster, a system-wide `ceph` binary, `ceph.conf`, or machine-local
state. The only external requirement is a Go compiler (`go test ./...`).

### 7.1 Real implementation vs mocks at boundaries

The split is deliberate and consistent:

- **Real implementation (no mocks)** for all pure logic, in-memory domain
  rules, and parsing: `differ` (against the real `differ.New()` and
  `r3labs/diff` + `flattenMap`); `service/cluster_health/*` (each check is a
  pure function over `models.ClusterReport`); `ceph/models` (`ToSvc()`
  conversions tested with **real JSON fixtures** collected from actual Ceph
  installations); `ceph/config/spec/*` (YAML/JSON spec parsing against real
  sample files); `commands/apply|diff|dump` spec-file **parsing** path (only
  downstream `service`/`printer` mocked).
- **Real exec + emulated CLI (boundary: process execution)** — the `ceph`
  package: `ceph.New(binaryPath)` is pointed at **executable bash scripts**
  under `ceph/testdata/` that emulate the Ceph CLI. Two kinds of scripts:
  - **Argument-asserting** scripts (e.g. `ceph_mock_ApplyCephOSDConfigOption`):
    fail (nonzero) unless the exact expected argv is passed — verifies both
    command construction and argument-escaping.
  - **Payload-emitting** scripts (e.g. `ceph_mock_ClusterReport`,
    `ceph_mock_ClusterStatus`, `ceph_mock_ConfigDumpParse`,
    `ceph_mock_ListDevices`, `ceph_mock_GenerateChanges`): emit real collected
    JSON — exercises the real `exec.CommandContext` + `json.Unmarshal` +
    `ToSvc()` pipeline end-to-end.
  - Command-string building (`mkCommand`/`handleArg`) is unit-tested directly
    in `ceph/cmd_test.go`, including shell-escaping edge cases.
- **Testify mocks (boundary: cross-package collaborators)** — `ceph.Mock`,
  `differ.Mock`, `service.Mock`, `printer.Mock` (all `testify/mock`, with
  compile-time `var _ Interface = (*Mock)(nil)` assertions). Used only to
  substitute the _next layer down_, never the code under test.

### 7.2 Coverage

- `Ceph` interface: all 7 methods — apply/remove config options, apply OSD
  options (incl. the invalid-key error), cluster report/status, config dump,
  device listing.
- `Differ`: CephConfig add/change/remove diffs, empty maps, empty-section/key
  error paths; CephOSDConfig bool/float/string value formatting.
- `Service`: apply (config + OSD with ordering), diff, dump, dump OSD config,
  cluster health.
- All 13 cluster-health checks with GOOD / AT_RISK / DANGEROUS / UNKNOWN
  branches and boundary values.
- Command orchestration, YAML multi-document parsing, and printer output
  mapping.

### 7.3 Layout and how to run

- **Suite-style** (`testify/suite`) for multi-method units:
  `differ/differ_test.go`, `service/service_test.go`.
- **Table-driven + `require`** for single-function units:
  `service/cluster_health/*`, `ceph/models/*`, `ceph/cmd_test.go`.
- **Plain funcs + `require`** for orchestrators: `commands/*/*_test.go`,
  `ceph/ceph_test.go`.
- Mocks live beside their interface: `ceph/mock.go`, `differ/mock.go`,
  `service/mock.go`, `printer/mock.go`. Fixtures live under `<pkg>/testdata/`.

```shell
go test ./...        # run all tests (isolated; only needs the Go toolchain)
make test            # same, via Makefile
```

### 7.4 End-to-end tests against a real cluster (`e2e`)

Beyond the isolated unit tests, the repository ships an **e2e suite** that runs
against a **real Ceph cluster started in a Docker container**. It lives in the
`e2e/` package of the main module (no separate `go.mod`) and is compiled only
under the `e2e` build tag, so `go test ./...` / `make test` never see it and
the unit-test isolation guarantee above is preserved. Run it explicitly with:

```shell
make e2e   # go test -tags e2e -count=1 ./e2e/...
```

**Approach — in-process, not a binary exec.** The tests do **not** exec the
`cephctl` binary. Each test instead builds a `service.Service` over
`ceph.New("docker exec <cid> ceph")` + `differ.New()` (`e2e/e2e_test.go`) and
drives the `service.Service` API directly with typed assertions, plus the
`commands/apply` and `commands/diff` presentation layer (`e2e/apply_test.go`).
The container is a ready single-node `quay.io/benjamin_holmes/ceph-aio`
mon+mgr+osd dev cluster, started and managed through
`github.com/teran/go-docker-testsuite` v1.6.2 (declared in the root `go.mod`).
A local Docker daemon and the `docker` CLI are required; when they are
unavailable the suite skips locally and fails hard when `CI=1` is set.

**Version matrix — centralised.** `e2e/versions.go` is the single source of
truth for the Ceph releases under test: a `versions` slice of
`cephVersion{Release, Version, Image, DivergentRequireMinCompat}`. It currently
contains **Reef 18.2.8** only; extending the matrix is a one-line addition to
the slice (one container is started per entry and the full suite runs against
it sequentially). The image reference is overridable via `CEPHCTL_E2E_IMAGE`.

**What the suite covers** (`e2e/apply_test.go`, `e2e/healthcheck_test.go`):

- T1 apply `CephConfig` + idempotency (`set`/`rm`); T6 `dump` round-trip.
- T2 apply `CephOSDConfig` across all five fields.
- T3 `allow_crimson` toggle.
- T4 `require_min_compat_client` read-back, cross-checked against the raw
  `osdmap.require_min_compat_client` from `ceph report`.
- T5 convergence (diff non-empty before apply, empty after) through the
  presentation layer.
- T7 enum validation (an invalid `require_min_compat_client` is rejected).
- T8 healthcheck on a fresh cluster (stable indicators only).

Because they run against a live cluster, the e2e tests catch what unit tests
cannot: the **§11.1 / §11.2 bugs** (T3 and T2/T4 are red-first on the current
code), **version drift** in the Ceph JSON wire format, and genuine
**idempotency / no-drift** behavior after real `ceph` mutations.

A CI job that runs `make e2e` is planned but not yet added; today the suite is
run by a developer (or any runner with a Docker daemon).

## 8. Security Model

cephctl is **not** a sandboxed or privilege-isolating tool — it is a thin
orchestration layer that executes the native `ceph` binary on behalf of the
operator. The security posture is therefore inherited entirely from the
environment it runs in.

### 8.1 Trust model

- **Command execution model:** every operation is built as a single shell
  invocation (`sh -c "<cephBinary> '<arg1>' '<arg2>' ..."`). The `cephBinary`
  string is concatenated **raw and unquoted** into the shell command line. It
  originates from `--ceph-binary` or `CEPHCTL_CEPH_BINARY`.
- **By design**, `cephBinary` is free-form shell so that users can express
  `ssh user@mon01 ceph`. The direct consequence: **anyone who controls the
  `--ceph-binary` flag, the `CEPHCTL_CEPH_BINARY` env var, or the environment
  in which cephctl runs can execute arbitrary shell commands on the host with
  the privileges of the cephctl process.** This is an intentional, documented
  capability and must be treated as a trust-model statement, not a bug.
- **Privilege level required:** cephctl targets cluster-wide, admin-scoped
  operations (`ceph config set/rm`, `ceph osd set-*`). These require credentials
  equivalent to `client.admin`. cephctl itself does not handle credentials —
  authentication is done by the `ceph` client using standard Ceph mechanisms.
  The effective privilege of cephctl **equals the privilege of the `ceph`
  client it drives**.
- **Blast radius:** a wrong `full_ratio`/`nearfull_ratio` or an incompatible
  `require_min_compat_client` can take the whole cluster down. cephctl must be
  treated as a **high-privilege, cluster-wide admin tool**, not a read-mostly
  utility.

### 8.2 Configuration handling

YAML is parsed with `gopkg.in/yaml.v3`; multi-document files are supported.
Config values (section/key/value) are user-controlled YAML and are passed to
the shell **only via `handleArg`**, which backslash- and single-quote-escapes
them — this is the only barrier between YAML content and shell interpretation.
There is no validation that section/key/value are well-formed before being
forwarded; malformed input is rejected by `ceph` itself.

### 8.3 Secrets / credentials

cephctl **does not store, read, or manage any credentials itself** — this
delegation to the `ceph` binary is the correct separation and should be
preserved. However, several code paths log potentially sensitive material:

- `ceph/cmd.go` logs the full command line (including all argument values) at
  **debug** level.
- `ceph/ceph.go` logs the full JSON output of `ceph report`, `ceph status`, and
  `ceph config dump` at **trace** level.
- The `diff` command prints old and new config values in plaintext to stdout
  (the intended function of a diff tool).

**Recommendation:** keep debug/trace off in production, do not place secrets in
ceph config values, and review `diff` output before `apply`.

### 8.4 Recommendations for safe use

1. **Run with the minimum privileges needed** — least-privileged admin
   account/keyring; reserve full admin for `apply`.
2. **Control `--ceph-binary` / `CEPHCTL_CEPH_BINARY` tightly** — treat it as a
   privileged input; if remote, prefer SSH keys restricted to the `ceph`
   command and target hosts (e.g. `command="/usr/bin/ceph"` in
   `authorized_keys`).
3. **Prefer `diff` before `apply`** — there is no dry-run/rollback; `apply` is
   a production-impacting, irreversible-ish action.
4. **Keep debug/trace off in production** and do not place secrets in config
   values.
5. **Scope SSH/remote access** to a dedicated low-privilege user on target
   nodes.

## 9. Compatibility

Tested against **Ceph 18.2 (Reef)** and **19.2 (Squid)**; earlier versions are
untested and not guaranteed. The internal Go package API and the CLI (until
1.0.x) are **not** guaranteed stable between releases; cephctl deliberately
uses no internal packages so it can be consumed as a library.

The e2e version matrix — the concrete Ceph releases actually exercised against
a live cluster — is maintained centrally in `e2e/versions.go` and extended by
adding a single entry to the `versions` slice (one container per entry; the
full e2e suite runs against it). The matrix currently starts at **Reef 18.2.8**.

- The one compat-sensitive command is `require_min_compat_client`, which is
  **release-bounded**: on Reef the max is `reef`; on Squid, up to `squid`.
- `allow_crimson` is present in the osdmap across Reef/Squid.

## 10. Roadmap

The roadmap extends the declarative surface to more Ceph subsystems. Each item
lands as a **new config kind** in the existing pipeline, reusing the
apply/diff/dump machinery:

- **v0.3.0 — RGW (Ceph Object Gateway).** Add a `CephRGWConfig` kind mapping to
  `ceph config set client.rgw …`. Note RGW config is _already expressible today_
  through the generic `CephConfig` `client.radosgw` section; a dedicated kind
  would add typed validation/coercion and a focused `dump rgw`. The report
  already parses RGW daemon metadata for future RGW health indicators.
- **v0.4.0 — Pools.** Add a `CephPoolConfig` kind driving `ceph osd pool
create/set`. The report already exposes the full pool model. This is
  **list-shaped** (vs. the map/struct shapes of the current kinds), exercising
  generalization of the differ to ordered collections and adding
  `create`/`delete` change semantics. Critical Ceph nuances to capture:
  `pg_num` is effectively **grow-only** (reducing it triggers async PG merge),
  `pg_num_min/pg_num_max` interplay with the autoscaler, and pool renames /
  application tags are not always idempotent. Recommend a dry-run/diff-first
  model like the existing `ceph config` flow.
- **v0.5.0 — Live PG balancing.** Reconciles the distribution of placement
  groups across OSDs. `ceph report` already exposes `PGUpmap`/`PGUpmapItems`
  and pool read-balance scores — the raw material for computing balance.
  Architecturally fits as a new **service operation** (e.g. `BalancePGs`) plus a
  new command. Because balance drifts over time, it may sit alongside (not
  inside) the idempotent apply/diff pipeline, sharing the same `ceph.Ceph`
  adapter and report models. The supported mechanism is the mgr `balancer`
  module; raw `pg upmap` manipulation is lower-level and can fight the
  autoscaler.

Across all three items the invariant holds: the layered boundaries
(command → service → ceph → CLI → cluster) and the interface-driven,
mock-tested structure remain unchanged.

## 11. Known Issues and Recommendations

Findings from a technical validation pass against real Ceph semantics. These
are documented here so the spec reflects reality and future work is guided;
they are separate from the documentation deliverables.

1. **[bug] `allow_crimson` drops the value.** The real Ceph signature is
   `ceph osd set-allow-crimson <boolean> --yes-i-really-mean-it` — the boolean
   is a **required positional**. The code builds
   `{"osd","set-allow-crimson","--yes-i-really-mean-it"}` and ignores the value,
   so both enabling and disabling fail on the apply path.
2. **[bug] `require_min_compat_client` read back from the wrong field.** In
   `report.go` `ToSvc()`, the value is taken from `r.OSDMap.MinCompatClient`
   (JSON `min_compat_client` — the auto-derived minimum implied by the current
   feature set), **not** `r.OSDMap.RequireMinCompatClient` (JSON
   `require_min_compat_client` — what the operator's
   `osd set-require-min-compat-client` sets). This causes persistent false
   drift / a diff–apply loop (e.g. set `reef`, dump reports `luminous`).
   **Should be fixed to `RequireMinCompatClient` before the SPEC is finalized.**
3. **[missing guard] no enum/ordering validation.** `require_min_compat_client`
   is not validated against `{luminous, nautilus, octopus, pacific, quincy,
reef, squid}`, and there is no check that `nearfull < backfillfull < full`
   nor that `allow_crimson=false` maps to a disable command.
4. **[threshold inconsistency]** `OSD_METADATA_SIZE` (see §6.1).
5. **[portability]** `handleArg` single-quote escaping is not strictly
   POSIX-portable (backslash has no special meaning inside single quotes) and
   is meaningless on Windows `cmd.exe` (`/C`). Add a real-shell test/fuzz that
   runs `handleArg` output through `sh -c` to prove arguments never escape
   their quoting; document Windows arg-escaping as unsupported or test it.
6. **[supply chain]** The Docker base image uses mutable version tags
   (`ARG CEPH_SOURCE_IMAGE=quay.io/ceph/ceph`, `ARG CEPH_VERSION=19.2.2`) — pin
   by `@sha256` digest. Consider SBOM generation and release artifact signing
   on goreleaser; run `govulncheck` in CI.
7. **[no dry-run]** `apply` computes a diff but applies immediately with no
   `--dry-run` gate. For a cluster-wide admin tool this raises the cost of
   operator error; worth adding.
8. **[compat boundary]** Windows build exists but its remote/SSH and
   argument-escaping behavior is effectively untested against real Ceph (tests
   emulate POSIX-style scripts).
