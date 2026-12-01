# Dependency Review Agent

An independent synchronous AIOrchestrator agent on port 8398. It discovers the
GitHub repository and dependency advisory tools at runtime, pins the requested
repository revisions, and returns verified advisory results (receipts) with
coverage details. It can be called directly, by the PR reviewer, or by another agent.

## Table of Contents

- [How to Run This Example](#how-to-run-this-example)
  - [Prerequisites](#prerequisites)
  - [Quick Start (Recommended)](#quick-start-recommended)
  - [Step-by-Step Deployment](#step-by-step-deployment)
- [Required Tools and Agents](#required-tools-and-agents)
- [Architecture](#architecture)
- [API Reference](#api-reference)
- [Evidence and Coverage](#evidence-and-coverage)
- [Configuration](#configuration)
- [Telemetry](#telemetry)
- [Verification and Troubleshooting](#verification-and-troubleshooting)

---

## How to Run This Example

### Prerequisites

Follow the [Getting Started guide](../../GETTING_STARTED.md) for installation,
cloning and shared Kind infrastructure.

| Requirement | Purpose |
| --- | --- |
| Docker or Podman, Kind, kubectl, Bash, curl and jq | Local deployment and checks |
| Go 1.27.4 or newer | Local builds |
| AI provider key in this agent's `.env` | Planning and synthesis |
| Repository and advisory tools | Pinned source and upstream advisory evidence |

Configure the repository tool's GitHub access and target profile before scanning.

### Quick Start (Recommended)

This quick start assumes both tools and shared infrastructure are running. For
a fresh cluster, use [Step-by-Step Deployment](#step-by-step-deployment) below.
From the repository root:

```bash
cd examples/dependency-review-agent
if [ ! -f .env ]; then cp .env.example .env; fi
```

**Edit `.env` before deploying.** Set `OPENAI_API_KEY` for native OpenAI, or
configure another supported provider. Leave unused credentials blank.

For OpenAI first and OpenRouter as fallback, provide both credentials and set:

```dotenv
TRUVAG3_DEPENDENCY_REVIEW_PROVIDER_CHAIN=openai,openai.openrouter
```

The agent passes this order to the framework's provider chain. Configure model
aliases separately in `.env`.

Then run from `examples/dependency-review-agent`:

```bash
./setup.sh help
./setup.sh deploy
./setup.sh skills-check
./setup.sh status
```

Use `rebuild` after code changes and `rollout` after configuration changes.
Use `./setup.sh clean` to remove this agent and its configuration. Shared
infrastructure, saved scan state and published skills are retained.
Setup publishes the required
`dependencies/dependency-review` skill through the shared management API. The
agent only binds and reads it. No webhook receiver is included.

### Step-by-Step Deployment

Configure the [repository tool's credential and profile](../github-repository-tool/README.md#quick-start-recommended)
and this agent's `.env` first. From the repository root:

```bash
(cd examples/github-repository-tool && TRUVAG3_BUILD_MODE=workspace ./setup.sh full-deploy)
# On an existing cluster, use deploy in the preceding command instead.
(cd examples/dependency-advisory-tool && ./setup.sh deploy)
(cd examples/dependency-review-agent && ./setup.sh deploy)
(cd examples/dependency-review-agent && ./setup.sh skills-check)
(cd examples/dependency-review-agent && ./setup.sh status)
```

The advisory setup creates `.env` from its template when missing and requires no
API key. Configure its private-package exclusions before scanning private packages.
Continue with [First scan and continuation](#first-scan-and-continuation).

All three services must share the discovery namespace and reachable Redis configuration.
This agent's `full-deploy` creates shared infrastructure and this agent, not its
tools. Deploy both tools first. No PR reviewer or chat agent is required for the
direct calls below.

---

## Required Tools and Agents

| Component | Purpose | Documentation |
| --- | --- | --- |
| GitHub Repository Tool | Authorized reads at pinned revisions | [README](../github-repository-tool/README.md) |
| Dependency Advisory Tool | Package version and manifest advisory checks | [README](../dependency-advisory-tool/README.md) |
| GitHub PR Review Agent | Optional coordinating caller and GitHub publisher | [README](../github-pr-review-agent/README.md) |
| DevOps Chat Agent | Optional chat entry point | [README](../devops-chat-agent/README.md) |

---

## Architecture

AIOrchestrator plans inventory, reads and advisory calls using the required
`dependencies/dependency-review` skill. The agent checks tool receipts against
the pinned files and builds a cumulative report with findings, coverage and
continuation state. Redis retains the scan independently of the invoking chat.
The model writes the explanatory summary from the verified report.

---

## API Reference

| Public capability | New request |
| --- | --- |
| `review_repository_dependencies` | `owner`, `repo`; optional branch, source commit and profile |
| `review_manifest_dependencies` | `owner`, `repo`, `path`; optional revision and profile |
| `review_pull_request_dependencies` | `owner`, `repo`, `pull_number`; optional expected head and merge base |
| `compare_dependency_revisions` | `owner`, `repo`, `head_sha`, `merge_base_sha` |

Each call finishes one limited pass and returns its result. It never returns a
running task receipt. To continue a scan, send its `resume_id` by itself to the
same operation.

| Field | Meaning |
| --- | --- |
| `status` | `more_work`, `complete` or `blocked` |
| `coverage` | How complete the evidence is |
| `report_revision` | Increases across passes; keep the latest cumulative report for the same scan and pinned repository |
| `retry_at` | Earliest time to start another pass |
| `report_reused: true` | A resume during cooldown returned the saved report, summary and producing request ID after rechecking profile access |
| `resume_id` | Omitted when no automatic work remains or the no-progress limit is reached |

Progress is stored in Redis independently of chat sessions. By default it expires
seven days after the last save. Each active pass holds a lease for the review
timeout plus ten seconds; normal completion releases it.

### First scan and continuation

Local ingress is `http://dependency-review-agent.localhost`. Replace the owner
and repository with a target authorized by your repository-tool profile:

```bash
curl -fsS http://dependency-review-agent.localhost/ready | jq .
curl -fsS http://dependency-review-agent.localhost/api/capabilities/review_repository_dependencies \
  -H 'Content-Type: application/json' \
  -d '{"owner":"your-org","repo":"your-repository"}' \
  -o /tmp/dependency-review.json
jq '{success, error, report:.data}' /tmp/dependency-review.json
```

The scan uses model credits and public advisory APIs, but makes no GitHub write.
Expect `success: true` and a report with `request_id`, pinned
`source_commit_sha`, `status`, `coverage`, `findings` and `gaps`. A completed
pass can report `more_work`; it does not automatically scan the rest of a large
repository in that HTTP call.

If `data.resume_id` is present, wait until `data.retry_at` when supplied, then
continue the same operation with only that ID:

```bash
jq -e '{resume_id:(.data.resume_id | select(type == "string" and length > 0))}' \
  /tmp/dependency-review.json \
  | curl -fsS http://dependency-review-agent.localhost/api/capabilities/review_repository_dependencies \
      -H 'Content-Type: application/json' --data-binary @- \
      -o /tmp/dependency-review-next.json
jq '.data' /tmp/dependency-review-next.json
```

After a successful resume, make its response the input for the next pass:

```bash
jq -e '.success == true' /tmp/dependency-review-next.json >/dev/null \
  && cp /tmp/dependency-review-next.json /tmp/dependency-review.json
```

Stop when no resume ID remains;
inspect `gaps` if blocked. To compare a PR instead, call
`/api/capabilities/review_pull_request_dependencies` with
`{"owner":"your-org","repo":"your-repository","pull_number":12}`.
Use the same PR capability for its resumes. Inspect executions at
`http://registry.localhost` using the returned `request_id`.

If the ingress name does not resolve, follow
[Getting Started](../../GETTING_STARTED.md#verify-your-setup), or run
`./setup.sh forward` from this example in a separate terminal and replace
`http://dependency-review-agent.localhost` with `http://localhost:8398`.

---

## Evidence and Coverage

The reviewer checks full manifest contents at the pinned commits. The advisory
tool's result records the evidence type and content digest.

| Evidence | What it establishes |
| --- | --- |
| Maven parent POMs and BOMs | Can resolve declared versions |
| Resolved lockfile or CycloneDX SBOM | Dependency graph recorded in that artifact |
| Checked `go.mod` with Go 1.17 or newer | Can complete a review of listed module requirements; the report names that scope |
| Older or missing Go directive | May omit transitive module requirements |

The dependencies of a specific binary require build evidence. Repository scripts
and build plugins are never executed. Advisory matches describe package versions;
they do not establish whether vulnerable code is reachable at runtime.

### Companion lockfiles and SBOMs

For a file such as `package.json` that only declares dependencies, coverage
requires a compatible lockfile or CycloneDX Software Bill of Materials (SBOM).
The companion must meet all of these conditions:

- It is in the same directory and at the same commit as the declaration.
- Its check is complete, and its result matches the regular-file blob in the inventory.
- It is not pending, skipped, incomplete or truncated.
- For a Maven POM, its project group, artifact and version match the effective POM.

This proves coverage of the graph recorded in the companion. It does not prove
when the SBOM was generated or that it matches a production build. That requires
independent build evidence. An SBOM does not remove failed or incomplete checks
of other artifacts.

### npm verification

PR and two-commit reviews check each affected module's `package.json` at both
pinned revisions, wherever it exists. A changed declaration or effective lockfile
triggers this check.

| Rule | Behavior |
| --- | --- |
| Lockfile selection | `npm-shrinkwrap.json` takes precedence over `package-lock.json` in the same directory. |
| Lockfile v2/v3 | Compare root declaration groups with `package.json`; check resolved registry versions against the advisory result. |
| Supported selectors | Exact versions, or caret/tilde ranges with a full semantic version. |
| Other formats/selectors | Keep companion results and report the coverage limitation. |
| Inventory counts | Count verified declaration reads separately. |

PR comparisons distinguish pre-existing, introduced and resolved matches. A
failed baseline is `comparison_incomplete`. A manifest can be considered absent
only after an unfiltered inventory of that exact revision proves its absence.
Renamed manifests are paired using pinned PR metadata or a unique unchanged Git
blob. Comparisons expose the previous path as `base_path`, with receipts in
`head` and `base`. Possible moves without a verified pairing remain
`comparison_incomplete`, with partial coverage, rather than reporting a
vulnerability as newly introduced or resolved.

### Scope and counts

PR reviews check changed dependency artifacts and verified companions in affected
module directories. An incomplete PR inventory leaves omitted paths unassessed.
Two-revision comparisons search for dependency artifacts throughout both
repository revisions, rather than only in changed modules.

A component's advisory change can be verified even when the full transitive graph
is incomplete. Read the comparison and graph coverage separately:

| Field | Meaning |
| --- | --- |
| Comparison `changes` and `counts` | Changes established by results from the pinned revisions |
| Top-level counts | Inventory paths across scanned revisions |
| `outside_artifact_scope` | Paths outside the selected dependency artifacts |
| `skipped` | In-scope artifacts left unchecked |
| Per-manifest `components_skipped` | Packages not checked in that manifest |

Older results may lack the checked-component records needed to classify a match
as introduced or resolved.

The response includes `summary_status` and model-written `summary` when
available. Use the structured findings, coverage, and resume information
when the summary is unavailable.

---

## Configuration

| Setting | Controls |
| --- | --- |
| `TRUVAG3_DEPENDENCY_REVIEW_TIMEOUT` | Time per pass; must exceed the two-second completion reserve and remain below the HTTP write timeout |
| `TRUVAG3_DEPENDENCY_SCAN_TTL` | Saved progress retention |
| `TRUVAG3_DEPENDENCY_SCAN_PAGES_PER_PASS` | Inventory pages per pass |
| `TRUVAG3_DEPENDENCY_SCAN_MANIFESTS_PER_PASS` | Manifests per pass |
| `TRUVAG3_DEPENDENCY_SCAN_NO_PROGRESS_PASSES` | Passes without verified progress before stopping |
| `TRUVAG3_DEPENDENCY_SCAN_MAX_INVENTORY_FILES` | Total inventory limit |

Framework settings control model context, iterative phases and downstream
deadlines. A new request ID alone does not count as progress. Large reports
include totals and truncation flags when their arrays do not fit in one response.

`TRUVAG3_DEPENDENCY_SCAN_MAX_MANIFEST_BYTES` optionally sets the decoded
manifest-read limit, up to 4 MiB. The read uses the repository tool's default
when the setting is absent. An explicit value is sent as `max_bytes` and must
fit the tool's `REPOSITORY_TOOL_MAX_RANGE_SOURCE_BYTES` ceiling. JSON envelopes
have separate byte limits. A resume retains the manifest limit from scan creation.

---

## Telemetry

Execution and LLM debug storage are enabled in the example configuration. They
can contain reviewed repository content and require appropriate access controls.
Investigation and model diagnostics send operational metadata to process logs, including at debug level. The example collector filters dependency-review span attributes, event fields and status descriptions before export. Request completion emits
framework request counters and duration histograms. Health, readiness, catalog
and schema probes are excluded from tracing. See
[Verification and Troubleshooting](#verification-and-troubleshooting) for checks.

---

## Verification and Troubleshooting

Run `GOWORK=off go test ./...` for the local fixture suite. Use
`./setup.sh status` for deployment health and `skills-check` for the bound skill.
A direct review request makes real model and upstream API calls.

Recorded npm checks include a complete synchronized-lockfile control and a
partial PR review where the effective shrinkwrap omitted a declared dependency.
The latter also exposed a failed summary call despite usable advisory receipts;
the specialist execution therefore remained unsuccessful despite those receipts.

- Repository access errors belong to the repository tool's credential/profile.
  Match the exact owner/name, including when using a fork.
- Missing tools require healthy registrations in the same discovery namespace.
- `status: blocked` means automatic progress has stopped. Inspect `gaps` for
  missing artifacts or declarations that disagree with a checked lockfile.
- `status: more_work` with `resume_id` allows the next bounded pass. Respect
  `retry_at` when present.
- Large files require compatible limits on the repository reader, this agent and
  the advisory tool. Raising only one limit may still leave a read or request gap.
- `summary_status: unavailable` leaves structured receipts usable. Inspect
  `summary_error` and the recorded execution to diagnose the synthesis failure.

Manifest text is sent to the configured model provider during investigation.
The advisory tool sends package names and versions to OSV. Configure private
package exclusions in that tool before reviewing private dependency names.
