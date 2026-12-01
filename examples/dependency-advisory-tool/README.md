# Dependency Advisory Tool

A passive TruvaG3 tool that matches exact dependency versions against the public
[OSV](https://osv.dev) vulnerability database and returns known advisories with
CVE IDs, fixed versions and source links. It reads lockfiles and manifests from
eight package ecosystems.

## Table of Contents

- [How to Run This Example](#how-to-run-this-example)
  - [Prerequisites](#prerequisites)
  - [Quick Start (Recommended)](#quick-start-recommended)
  - [Step-by-Step Deployment](#step-by-step-deployment)
- [Related Tools and Agents](#related-tools-and-agents)
- [Architecture](#architecture)
- [Features and Result Semantics](#features-and-result-semantics)
- [Supported Ecosystems and Files](#supported-ecosystems-and-files)
- [API Reference](#api-reference)
- [Configuration](#configuration)
- [Telemetry](#telemetry)
- [Tests](#tests)
- [Troubleshooting](#troubleshooting)
- [Required Reading for Contributors](#required-reading-for-contributors)

---

## How to Run This Example

### Prerequisites

Follow the [Getting Started guide](../../GETTING_STARTED.md) for installation
and the shared Kind infrastructure.

| Requirement | Purpose |
| --- | --- |
| Docker or Podman, Kind, kubectl, Bash, curl and jq | Deployment and checks |
| Go version from [go.mod](go.mod) | Local builds and tests |
| Outbound HTTPS | OSV queries and optional Maven Central metadata |
| Redis discovery | Registration for calling agents |

The advisory APIs require no API key.

### Quick Start (Recommended)

From the repository root, run the following on an existing cluster:

```bash
# 1. Create local configuration (no advisory API key is needed)
cd examples/dependency-advisory-tool
if [ ! -f .env ]; then cp .env.example .env; fi

# 2. Deploy into the existing kind cluster (assumes cluster + infra are up)
./setup.sh deploy

# 3. Smoke test: health, schemas and real advisory checks
./setup.sh test
```

Run `./setup.sh help` for every command. After a code change use
`./setup.sh rebuild`; after a `.env` change use `./setup.sh rollout`.
All three deployment commands restart the tool and wait for readiness. Optional
Redis credentials are passed through a Secret; no AI or advisory API key is
needed. `./setup.sh clean` removes the tool and its ConfigMap/Secret while leaving
shared infrastructure running.

The service is cluster-local. Run `./setup.sh forward` in a separate terminal
before using the localhost examples below. Use `full-deploy` instead of `deploy`
for a cold cluster. Configure private-package exclusions in `.env` before
checking private dependencies; see [Configuration](#configuration).

### Step-by-Step Deployment

1. Create `.env` and configure limits or private-package exclusions as needed.
2. Run `./setup.sh full-deploy` on a cold cluster, or `./setup.sh deploy` on an existing one.
3. Run `./setup.sh test`. This checks health, schemas and real advisory results.
4. Run `./setup.sh forward` for direct localhost calls. Agents use discovery.

Deploy the tool before agents that need dependency advisory checks.

---

## Related Tools and Agents

| Component | Purpose | Documentation |
| --- | --- | --- |
| GitHub Repository Tool | Supplies pinned manifest bytes for review workflows | [README](../github-repository-tool/README.md) |
| Dependency Review Agent | Investigates and compares repository dependency evidence | [README](../dependency-review-agent/README.md) |

Direct callers can supply file contents or package versions. The tool itself
registers capabilities and waits for requests.

---

## Architecture

A capability validates the supplied artifact, extracts package versions,
queries OSV and returns advisory evidence with coverage and truncation fields.
Optional Maven resolution reads public parent POMs and BOMs before checking
the resulting versions. A calling agent decides how to interpret or act on
the evidence.

---

## Features and Result Semantics

An agent supplies the text of a lockfile or manifest, or a list of package
versions. The tool queries OSV and returns one finding per vulnerability per
component. Records that describe the same vulnerability (a language database
record and a GitHub advisory for one CVE) are reported once.

It exists so that a vulnerability report cites real advisory records. It does
not read repositories, call a model, run a build or package manager, or decide what to fix. When Maven metadata resolution is requested, it reads parent POMs and imported BOMs from Maven Central. Pair it with a capability that reads
repository files: the `content_text` returned by a file read binds directly to
`manifest_text` here.

**What a result means.** Findings are package-level matches. They do not show
whether the affected code is reachable from the application. "No match" means
no advisory was found for that version, not that a component is verified safe.
Every response carries these limits in `limitations`.

`complete` is `true` only when all three hold:

- the file gives the full resolved dependency set (`transitive_included`),
- every component in it was checked (`components_skipped` is empty), and
- every matched advisory record was fetched.

`advisory_checks_complete` describes checks of the supplied components. It
can be true for a file that gives only module requirements. Findings and checked
component lists have separate truncation flags. A completed check can still
have a truncated displayed list; consumers need those flags when comparing results. The graph basis and any root package identity describe
the artifact that supplied the evidence.

---

## Supported Ecosystems and Files

| Language | Ecosystem | `manifest_type` | Resolved set | Marks direct dependencies |
|----------|-----------|-----------------|--------------|---------------------------|
| Go | `Go` | `go.mod` | Module requirements | Yes |
| JavaScript, TypeScript | `npm` | `package-lock.json` (also `npm-shrinkwrap.json`) | Yes | Yes (lockfile version 2 and 3) |
| | | `yarn.lock` (Yarn 1 and Yarn 2+) | Yes | No |
| | | `pnpm-lock.yaml` (lockfile version 5, 6 and 9) | Yes | Yes |
| Python | `PyPI` | `requirements.txt` | Only when generated or fully hashed (see below) | No |
| | | `poetry.lock` | Yes | No |
| | | `uv.lock` | Yes | Yes |
| | | `Pipfile.lock` | Yes | No |
| Java, Kotlin | `Maven` | `pom.xml` | No | All listed are direct |
| | | `gradle.lockfile` | Yes | No |
| | | `libs.versions.toml` (Gradle version catalog) | No | All listed are direct |
| C#, F#, VB | `NuGet` | `packages.lock.json` | Yes | Yes |
| | | `csproj` (`.csproj`, `.fsproj`, `.vbproj`, `Directory.Packages.props`) | No | All listed are direct |
| Rust | `crates.io` | `Cargo.lock` | Yes | Yes |
| PHP | `Packagist` | `composer.lock` | Yes | No |
| Ruby | `RubyGems` | `Gemfile.lock` | Yes | Yes |
| Multiple | Supported package URL ecosystems | `cyclonedx-json` | Only with the required complete graph | No |

`manifest_type` can be omitted when `manifest_path` ends in one of these file
names. Ecosystem names are the advisory source's own; the tool accepts them in
any letter case and reports them in the source's spelling.

**Lockfiles, not range manifests.** The tool checks versions that are already
pinned. It does not resolve ranges, so `package.json`, `pyproject.toml`,
`Cargo.toml`, `composer.json`, `Gemfile` and `build.gradle` are refused with an
error that names the lockfile to supply instead.

**Files that list only declared dependencies.** A POM, version catalog or project
file may omit versions resolved by the build. For these files, the tool:

- Checks versions pinned in the supplied file.
- Returns `transitive_included: false` and `complete: false`.
- Lists versions managed elsewhere in `components_skipped`, for example those
  from a parent POM, imported BOM or central package management.

A Gradle or NuGet lockfile supplies the resolved dependency set. The normal
component-check and advisory-fetch requirements still apply.

**requirements.txt.** Only exact pins (`name==1.2.3`) are checked; ranges,
unpinned names and `-r` includes are listed as skipped. The file counts as the
resolved set when it was generated by `pip-compile` or `uv pip compile`, or
when every requirement carries a `--hash`.

**Entries that are not checked.**

- A dependency from a git repository or a URL has no published version to
  look up. It is listed in `components_skipped`. So is a crate from a registry
  other than crates.io, which `Cargo.lock` records.
- Most lockfiles do not record which registry a package came from. A package
  from a mirror or a private registry is therefore checked under its name as
  if it were public. List private names in the prefix settings (see
  [Configuration](#configuration)) to keep them from being sent.
- A file of the wrong kind is refused, not reported as empty: a
  `pyproject.toml` given as `poetry.lock`, for example.
- A dependency that points at a path in the repository or at a workspace
  package is the project's own code. It is left out without being listed.
- A version the tool cannot parse is never sent to the source. It is listed
  in `components_skipped`. Inspect that field when a declaration cannot be checked.

---

## API Reference

| Name | Description | Required input | Returns |
|------|-------------|----------------|---------|
| `check_manifest_advisories` | Checks every dependency in one lockfile or manifest | `manifest_text` (plus `manifest_type` or `manifest_path` unless the file is a `go.mod`) | `findings[]`, `finding_count`, `severity_counts`, `components_checked`, `components_skipped[]`, `complete`, `transitive_included`, `limitations[]`, file identity |
| `check_package_advisories` | Checks named package versions | `ecosystem`, `packages[]` (`name`, `version`) | Same check fields |
| `get_advisory` | Full record for one advisory ID | `advisory_id` (for example `GHSA-35jh-r3h4-6jhm`) | Description, affected ranges, references |

Each finding has `ecosystem`, `component`, `version`, `kind`, `direct`,
`advisory_ids`, `cve_ids`, `summary`, `severity`, `cvss_vector`,
`fixed_version`, `affected_packages`, `url`, `published` and `modified`.

- `direct` is omitted when the file does not say which dependencies the
  project declares itself.
- `severity` and `cvss_vector` are empty when the source provides none.
- `fixed_version` is the fix for the release line the checked version is on,
  and empty when the record names no fix for it.
- `kind` is `module`, `stdlib` or `toolchain` for Go and `package` elsewhere.

**Large results.** `findings` lists the most severe findings first and stops at
`ADVISORY_TOOL_MAX_FINDINGS` (default 50). `finding_count` and
`severity_counts` always cover every finding, and `findings_truncated` says
when the list was cut.

For `pom.xml`, set `resolve_maven: true` to resolve exact public parent POMs
and imported BOMs from Maven Central. The tool validates the model coordinates,
honors private package exclusions and stops at the resolution budget. The result
still describes declared dependencies. It lists versions that could not be resolved
as skipped.

A Maven Central HTTP 429 returns `MAVEN_METADATA_RATE_LIMITED` with the
remaining wait in the `Retry-After` header and `error.details.retry_after`.
`retry_after_source` identifies an upstream hint or the local one-minute
fallback. The tool keeps the cooldown in the running process and uses a
bounded cache for previously verified public POMs.

Set `manifest_type: "cyclonedx-json"` for CycloneDX JSON 1.4, 1.5 or 1.6.
Paths `bom.json`, `sbom.json` and `*.cdx.json` select this format automatically.
The tool checks supported, exact package URLs and marks unsupported components
as skipped. To report transitive coverage, the tool requires a dependency graph
rooted at the metadata component. Each component must have a graph entry and
a complete composition covering its dependency relationships, including leaves.

Optional input for `check_manifest_advisories`: `include_indirect` (default
`true`). Set it to `false` to check direct dependencies only; it takes effect
for the file types that mark direct dependencies.

Package names for `check_package_advisories`:

| Ecosystem | `name` | `version` |
|-----------|--------|-----------|
| `Go` | Module path, or `stdlib` / `toolchain` | `v1.2.3`; a Go release such as `1.27.2` for `stdlib` and `toolchain` |
| `npm` | `lodash`, `@scope/name` | Full semantic version, `4.17.21` |
| `PyPI` | `django` (any spelling of case and separators) | PEP 440, `4.2.11` |
| `Maven` | `groupId:artifactId` | Exact version starting with a number, `2.17.1` |
| `NuGet` | `Newtonsoft.Json` | Two to four numeric parts, `13.0.3` |
| `crates.io` | `serde` | Full semantic version, `1.0.219` |
| `Packagist` | `vendor/package` | Released version, `7.9.2` or `v6.4.1` |
| `RubyGems` | `nokogiri` | `1.18.9`, without a platform suffix |

### Example calls

```bash
# Named package versions
curl -fsS http://localhost:8405/api/capabilities/check_package_advisories \
  -H 'Content-Type: application/json' \
  -d '{"ecosystem":"npm","packages":[{"name":"lodash","version":"4.17.20"}]}'

# A lockfile from disk
jq -n --rawfile text package-lock.json '{manifest_path:"package-lock.json", manifest_text:$text}' \
  | curl -fsS http://localhost:8405/api/capabilities/check_manifest_advisories \
      -H 'Content-Type: application/json' --data-binary @-
```

Run these after `./setup.sh forward` in another terminal. For the lockfile call,
run from the directory containing `package-lock.json`, or replace that argument
with its local path. A successful check
returns `success: true`, `data.components_checked` and `data.findings`; the
number of advisories can change as OSV updates. Inspect `components_skipped`,
`advisory_checks_complete` and truncation flags before treating the check as
complete. These calls do not review source code or write to GitHub.

---

## Configuration

The tool needs no secret. All settings below are optional.

The match and severity counts include every checked match. The displayed
finding list has its own truncation flag. The size-limited `checked_components`
list records successfully checked versions and their matched advisory IDs. It
has a separate truncation flag. These checks describe the supplied artifact's
dependencies and advisory matches.

| Env var | Purpose | Default |
|---------|---------|---------|
| `PORT` | HTTP server port | `8405` |
| `ADVISORY_TOOL_PRIVATE_MODULE_PREFIXES` | Comma-separated Go module path prefixes never sent to the advisory source | empty |
| `ADVISORY_TOOL_PRIVATE_PACKAGE_PREFIXES` | Comma-separated `Ecosystem:prefix` entries for the other ecosystems, such as `npm:@your-org/,Maven:com.your-org` | empty |
| `ADVISORY_TOOL_OSV_BASE_URL` | Advisory source origin (HTTPS) | `https://api.osv.dev` |
| `ADVISORY_TOOL_MAX_COMPONENTS` | Components per call; sent to the source in groups of 1000 | `5000` |
| `ADVISORY_TOOL_MAX_ADVISORY_DETAILS` | Advisory records fetched per call | `300` |
| `ADVISORY_TOOL_DETAIL_CONCURRENCY` | Advisory records fetched at the same time | `8` |
| `ADVISORY_TOOL_MAX_FINDINGS` | Findings listed per call, most severe first | `50` |
| `ADVISORY_TOOL_MAX_UPSTREAM_REQUESTS` | Calls to the source per invocation | `400` |
| `ADVISORY_TOOL_MAX_MANIFEST_BYTES` | Manifest text ceiling | `4194304` |
| `ADVISORY_TOOL_MAX_REQUEST_BYTES` | Encoded request ceiling | `6291456` |
| `ADVISORY_TOOL_MAX_UPSTREAM_RESPONSE_BYTES` | One source response ceiling | `8388608` |
| `ADVISORY_TOOL_MAX_DETAIL_TEXT_BYTES` | `get_advisory` description ceiling | `8192` |
| `ADVISORY_TOOL_UPSTREAM_TIMEOUT` | One call to the source | `15s` |
| `ADVISORY_TOOL_OPERATION_TIMEOUT` | Whole capability call | `60s` |

An explicit value that is malformed, nonpositive or contradictory stops the tool
at startup. See [`.env.example`](.env.example) for the framework settings
(Redis discovery, logging, telemetry).

**Sizing.** Real lockfiles are large: a JavaScript project commonly locks more
than a thousand packages in a file of several hundred kilobytes. The defaults
allow a 4 MiB file and up to 5000 packages. Parsing and upstream request/time
budgets still apply; these ceilings do not guarantee completion of every input
within them. If raising the limits, review the pod memory limit in
[`k8-deployment.yaml`](k8-deployment.yaml) and the reader's byte limits as well.

**Data leaving the cluster.** Package names and versions are sent to a public
third-party API. List the names of private packages in
`ADVISORY_TOOL_PRIVATE_MODULE_PREFIXES` (Go) and
`ADVISORY_TOOL_PRIVATE_PACKAGE_PREFIXES` (every other ecosystem); matching
packages are reported as skipped instead of checked.

---

## Telemetry

The tool follows the handler checklist of the Tool Development Guide. Every
capability call produces:

- **Logs** (JSON, with `trace_id`): `Processing advisory capability`,
  `Received advisory request` once input is validated, and
  `Advisory capability completed`. Fields: `operation`, `request_id`, `status`,
  `duration_ms`, `api_latency`, `upstream_requests`, and for checks
  `ecosystem`, `manifest_type`, `components_checked`, `components_skipped`,
  `finding_count` and `complete`. Package names are never logged.
- **Trace**: the inbound capability span with one child span per call to the
  advisory source. Internal baggage stays within TruvaG3. The capability span
  includes `advisory.ecosystem`,
  `advisory.manifest_type`, `advisory.components_checked`,
  `advisory.finding_count` and `advisory.complete`.
- **Metrics** use only the labels below. Follow the trace for the calling
  agent or plan phase. For request counts, use `tool.call.total`; it replaces
  the redundant `advisory.requests.total` series.

| Metric | Type | Labels |
|--------|------|--------|
| `advisory.errors.total` | Counter | `capability`, `code` |
| `advisory.checks.total` | Counter | `ecosystem`, `complete` |
| `advisory.findings.total` | Counter | `ecosystem`, `severity` (critical, high, moderate, low, unknown) |
| `advisory.skipped_components.total` | Counter | `ecosystem`, `reason` (short codes such as `not_pinned`, `managed_elsewhere`, `private`) |
| `advisory.check.components` | Histogram | `ecosystem` |
| `advisory.check.findings` | Histogram | `ecosystem` |
| `advisory.api.errors.total` | Counter | `api`, `endpoint`, `error_type` (`invalid_response` only) |

Every label takes one of a small fixed set of values. The framework adds two
more sources: its unified tool-call metrics (`tool_call_total`,
`tool_call_duration_ms`, by capability and status) give call counts and
latency, and the traced HTTP client's `http_client_request_duration_seconds`
gives the advisory source's latency, status codes and transport errors.
`advisory.api.errors.total` covers only what that metric cannot see: a 200
answer whose body is oversized or not the expected JSON.

The names of the custom metrics above follow the telemetry provider's naming
rules for counters and histograms. See the
[metric type mapping](../../telemetry/ARCHITECTURE.md#metric-type-mapping) before
adding instruments; declaration metadata alone does not choose the emitted type.

---

## Tests

```bash
GOWORK=off go test ./...                              # unit tests, no network
ADVISORY_TOOL_LIVE_TEST=1 GOWORK=off go test -run TestLiveAdvisorySource -v ./...   # real advisory source
```

The unit tests use local upstream fixtures and cover manifest parsing,
advisory results, error mapping, Maven resolution and limits. The live test is opt-in because it needs
outbound network access and upstream data changes over time. The lockfile
parsers for the other ecosystems were verified against real project files and
the live source. Repeat the opt-in checks to validate current upstream behavior.

---

## Troubleshooting

**A file is refused with `UNSUPPORTED_MANIFEST_TYPE`.** The file is usually a
manifest that holds version ranges, such as `package.json` or
`pyproject.toml`. The error's `supply_instead` detail names the lockfile to
send instead. For a file name the tool does not recognize, set
`manifest_type` explicitly.

**A file is refused with `INVALID_MANIFEST`.** The text does not parse as the
stated format, or it is a different kind of file under that name (a
`pyproject.toml` sent as `poetry.lock`, for example). Check that
`manifest_text` holds the complete, unmodified file.

**`complete` is `false`.** Check, in order:

- `transitive_included: false` means the artifact did not establish the full
  resolved dependency set. For `go.mod`, all listed requirements can still be
  checked, including indirect ones. A tidy manifest using Go 1.17 or later
  includes modules that supply transitive imports. Use build-specific evidence
  to verify the dependencies of a particular binary.
- `components_skipped`: each entry gives the reason it was not checked.
- `limitations`: says how many matched advisory records could not be fetched
  within the invocation's limits.

**A large lockfile fails with `LIMIT_EXCEEDED`.** Raise
`ADVISORY_TOOL_MAX_MANIFEST_BYTES` (with `ADVISORY_TOOL_MAX_REQUEST_BYTES` at
least as large) or `ADVISORY_TOOL_MAX_COMPONENTS`, as the error's details name.
Raise the pod memory limit and `GOMEMLIMIT` in
[`k8-deployment.yaml`](k8-deployment.yaml) with them.

**An agent cannot pass a lockfile to this tool.** The capability that reads the
file must return it whole. `github-repository-tool` defaults to 64 KiB per full
read. Its `read_repository_file` capability also accepts `max_bytes`, up to
`REPOSITORY_TOOL_MAX_RANGE_SOURCE_BYTES` (4 MiB by default). The dependency
reviewer's `TRUVAG3_DEPENDENCY_SCAN_MAX_MANIFEST_BYTES` supplies this override;
alternatively, adjust the tool's default `REPOSITORY_TOOL_MAX_FILE_BYTES`.
Keep the advisory request limit large enough for the JSON-encoded manifest too.

**A private package appears in the findings.** Its name matches a public
package. Add its prefix to `ADVISORY_TOOL_PRIVATE_MODULE_PREFIXES` (Go) or
`ADVISORY_TOOL_PRIVATE_PACKAGE_PREFIXES` (other ecosystems) so it is skipped
and never sent to the advisory source.

---

## Required Reading for Contributors

- [`docs/building/TOOL_DEVELOPMENT_GUIDE.md`](../../docs/building/TOOL_DEVELOPMENT_GUIDE.md)
- [`docs/building/TOOL_SCHEMA_DISCOVERY_GUIDE.md`](../../docs/building/TOOL_SCHEMA_DISCOVERY_GUIDE.md)
- [`docs/observability/DISTRIBUTED_TRACING_GUIDE.md`](../../docs/observability/DISTRIBUTED_TRACING_GUIDE.md)
- [`docs/observability/LOGGING_IMPLEMENTATION_GUIDE.md`](../../docs/observability/LOGGING_IMPLEMENTATION_GUIDE.md)
