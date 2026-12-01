# Security Review Agent

This read-only agent reviews application security in a pull request, a single file or a whole repository. DevOps Chat and other agents can discover and invoke all three public capabilities. The GitHub PR reviewer also uses the PR scan during coordinated reviews and owns GitHub publication. The specialist runs the framework's managed `AIOrchestrator`, loads the required `security/source-security-review` skill, and discovers source-reading capabilities from `github-repository-tool`.

## Table of Contents

- [How to Run This Example](#how-to-run-this-example)
  - [Prerequisites](#prerequisites)
  - [Quick Start (Recommended)](#quick-start-recommended)
  - [Step-by-Step Deployment](#step-by-step-deployment)
- [Required Tools and Agents](#required-tools-and-agents)
- [Architecture](#architecture)
- [API Reference](#api-reference)
- [Configuration and Publication](#configuration-and-publication)
- [Telemetry](#telemetry)
- [Troubleshooting](#troubleshooting)

---

## How to Run This Example

### Prerequisites

Follow the [Getting Started guide](../../GETTING_STARTED.md) to prepare the
checkout and shared infrastructure.

| Requirement | Purpose |
| --- | --- |
| Docker or Podman, Kind, kubectl, Bash, curl and jq | Local deployment and checks |
| Go 1.27.4 or newer | Local builds |
| AI provider key in this agent's `.env` | Planning and synthesis |
| Configured repository tool | Read access to the target repository |

### Quick Start (Recommended)

This quick start assumes the repository tool and shared infrastructure are
running. For a fresh cluster, use [Step-by-Step Deployment](#step-by-step-deployment)
below. From the repository root:

```bash
cd examples/security-review-agent
if [ ! -f .env ]; then cp .env.example .env; fi
```

**Edit `.env` before deploying.** Set `OPENAI_API_KEY` for native OpenAI and leave
unused credentials blank. To configure OpenAI first and OpenRouter
as fallback, set both keys and
`TRUVAG3_SECURITY_REVIEW_PROVIDER_CHAIN=openai,openai.openrouter`. The agent
passes these ordered aliases to the framework's chain client. Plan and synthesis
models use the configured framework aliases. The template selects `default` for planning and `smart` for
synthesis. A review deadline bounds the whole provider chain.

Then run from `examples/security-review-agent`:

```bash
./setup.sh deploy
./setup.sh skills-check
./setup.sh status
```

Use `rebuild` after source changes and `rollout` after configuration changes.
Use `./setup.sh clean` to remove this agent and its configuration. Shared
infrastructure, saved scan state and published skills are retained.
Setup publishes the required skill.
Use `skills-sync` and then `skills-check` to repair or verify it.
The service is cluster-local on port 8397.

### Step-by-Step Deployment

Configure the [repository tool's credential and profile](../github-repository-tool/README.md#quick-start-recommended)
and this agent's `.env` first. From the repository root:

```bash
(cd examples/github-repository-tool && TRUVAG3_BUILD_MODE=workspace ./setup.sh full-deploy)
# On an existing cluster, use deploy in the preceding command instead.
(cd examples/security-review-agent && ./setup.sh deploy)
(cd examples/security-review-agent && ./setup.sh skills-check)
(cd examples/security-review-agent && ./setup.sh status)
```

This agent's `full-deploy` creates shared infrastructure and this agent, not the
repository tool. Both services must share the discovery namespace and Redis
configuration. No PR reviewer or chat agent is needed for direct scans.

In a separate terminal, run `./setup.sh forward` from this example directory and
leave it running. Then check the service from another terminal:

```bash
curl -fsS http://localhost:8397/ready | jq .
curl -fsS http://localhost:8397/api/capabilities/review_pull_request_security/schema | jq .
```

Readiness checks the orchestrator, a healthy repository read registration in the
same namespace and the repository tool's health endpoint. The probe has a
two-second deadline. This service has no `*.localhost` ingress; direct calls
below use the port forward.

A successful [PR review call](#scan-a-pull-request) includes the execution ID,
findings and coverage. Its coverage values mean:

| Coverage | Meaning |
| --- | --- |
| Complete | Applicable changed files were read at both revisions, and supporting searches/listings finished. A static PR review can meet this condition. |
| Partial | Work remains, in-scope source was skipped, or a specific security question about a changed file is unresolved. |

Verified exclusions, such as binaries outside source-review scope, do not make
coverage partial by themselves. Partial reviews can still contain verified findings.

---

## Required Tools and Agents

| Component | When needed | Documentation |
| --- | --- | --- |
| GitHub Repository Tool | Every source review | [README](../github-repository-tool/README.md) |
| Dependency Advisory Tool | Legacy combined or dependency-only repository scans | [README](../dependency-advisory-tool/README.md) |
| GitHub PR Review Agent | Coordinated review and GitHub publication | [README](../github-pr-review-agent/README.md) |
| DevOps Chat Agent | Optional chat entry point | [README](../devops-chat-agent/README.md) |

---

## Architecture

The agent admits an authorized repository and pins its source revision.
AIOrchestrator plans source reads and investigation using the bound
`security/source-security-review` skill. Evidence checks validate the cited
source before returning findings and coverage to the caller. Whole-repository
passes retain progress in Redis so another invocation can continue the scan.

---

## API Reference

### Scan a pull request

Call `POST /api/capabilities/review_pull_request_security` with the repository and PR number. The specialist selects the configured profile and retrieves the changed files, head and merge-base commits. Supply `profile_id` when multiple profiles match.

With the port forward above running, replace the repository and PR number with
your configured target:

```bash
curl -fsS http://localhost:8397/api/capabilities/review_pull_request_security \
  -H 'Content-Type: application/json' \
  -d '{"owner":"your-org","repo":"your-repository","pull_number":12}' \
  -o /tmp/pr-security-review.json
jq '{success, error, review:.data}' /tmp/pr-security-review.json
```

This uses model credits and reads GitHub without posting comments. Expect
`success: true`, `data.request_id`, `data.findings` and `data.coverage`. Use the
request ID in Registry Viewer at `http://registry.localhost` to inspect planning,
source reads and model calls. Inspect coverage gaps even when findings are empty.

Callers that already hold a pinned review context can supply the profile ID and version, both commit SHAs and the complete bounded change inventory together. The GitHub PR reviewer uses this form to keep its specialist scan on the same revisions. Both forms return findings and coverage synchronously.

### Review a file at a branch or commit

Call `POST /api/capabilities/review_repository_file_security` with a repository-relative path. Omit `branch` to review the repository's current default branch. To share an immutable revision with another check, supply the full lowercase `source_commit_sha` and omit `branch`. The specialist validates the commit with the repository tool and uses it for every source read. Supply `profile_id` if several configured profiles match the repository.

With the same port forward, replace the repository, branch and file path:

```bash
curl -fsS http://localhost:8397/api/capabilities/review_repository_file_security \
  -H 'Content-Type: application/json' \
  -d '{"owner":"your-org","repo":"your-repository","branch":"main","path":"src/your-file"}' \
  -o /tmp/file-security-review.json
jq '{success, error, review:.data}' /tmp/file-security-review.json
```

The agent resolves the branch once, reviews existing code and follows relevant supporting reads at that commit. The result includes `source_commit_sha`, the target path, verified one-based finding lines, coverage and any gaps. The boolean `target_file_complete` confirms verified reads from the first through the last line of the target. Overall `coverage` can still be `partial` if supporting evidence is missing. This capability returns its assessment to the caller without publishing to GitHub.

### Review a repository

Ask DevOps Chat to review the security of a GitHub repository URL. Direct callers use
`POST /api/capabilities/review_repository_security` with `owner` and `repo`.
Use `scope: "source"` for new source reviews. Dependency assessments belong to the
independent dependency reviewer. The legacy combined default and dependency-only
scope remain available for existing callers. The
tool must have an authorized profile for that exact repository. The agent resolves
the current default branch once and checks evidence at the resulting commit.

```bash
curl -fsS http://localhost:8397/api/capabilities/review_repository_security \
  -H 'Content-Type: application/json' \
  -d '{"owner":"your-org","repo":"your-repository","scope":"source"}' \
  -o /tmp/repository-security-review.json
jq '{success, error, report:.data}' /tmp/repository-security-review.json
```

Each synchronous pass returns counts of reviewed, pending, partial and skipped
items, plus verified findings and advisory results.

To continue, say **continue** in the same chat or send only the previous `resume_id`.
Save that ID to resume from another request. Do not modify it or share it outside
the configured repository access scope.

When the report contains `data.resume_id`, wait until `data.retry_at` if present,
then run another pass using only the ID:

```bash
jq -e '{resume_id:(.data.resume_id | select(type == "string" and length > 0))}' \
  /tmp/repository-security-review.json \
  | curl -fsS http://localhost:8397/api/capabilities/review_repository_security \
      -H 'Content-Type: application/json' --data-binary @- \
      -o /tmp/repository-security-review-next.json
jq '.data' /tmp/repository-security-review-next.json
```

After a successful resume, make its response the input for the next pass:

```bash
jq -e '.success == true' /tmp/repository-security-review-next.json >/dev/null \
  && cp /tmp/repository-security-review-next.json /tmp/repository-security-review.json
```

Stop when no resume ID remains and
inspect `status`, `coverage` and `gaps`; a finished pass need not cover the whole
repository. Continuation here applies to repository scans, not PR or file reviews.

| Saved scan rule | Behavior |
| --- | --- |
| Access | Checked against the deployment namespace and current repository profile. Callers sharing a profile share its repository access. |
| Retention | `TRUVAG3_SECURITY_SCAN_TTL` after the last save; default seven days. |
| Resume | Continues the saved scan rather than starting a new one. |

Each active pass enters AIOrchestrator after repository admission and revision
pinning. The model plans inventory, file reads, advisory checks and source
investigation through discovered capabilities. The execution record includes
those tool steps, planning and synthesis calls. The input guard supplies the
exact verified manifest bytes to each advisory check.

Each pass returns its own managed execution ID. Previously verified findings
keep their originating execution IDs. A resume continues saved line ranges and
navigation cursors. During a reported cooldown it returns the current checkpoint
and retry time after checking the repository profile. Maven advisory receipts
include the source of resolved versions when available.

The tool and work budgets bound each pass. A provider listing limit or a
restricted profile can leave inventory coverage incomplete. A response with
many paths or findings includes totals and truncation indicators. Source coverage
describes inspected evidence. Advisory checks describe known package advisories
and report unresolved and transitive coverage separately.

---

## Configuration and Publication

The PR reviewer independently checks the specialist's cited path, revision and physical line. For a credential finding the specialist returns a location and a line digest. The parent compares the digest with its pinned read and publishes the location and remediation. The private excerpt and digest stay out of the GitHub summary and inline comment. Follow-up replies to a sensitive inline finding also keep the source private.

### PR input and time limits

| Limit | Value |
| --- | --- |
| Changed-file entries | 100 |
| Request body | 256 KiB |
| Attached diff text | 4 KiB per file; 16 KiB total |
| Full source read | 32 KiB |
| Range read | At most 120 requested lines; larger results become coverage gaps |
| `TRUVAG3_SECURITY_REVIEW_TIMEOUT` in the example | `4m` for input, discovery, model calls and reads |
| HTTP write timeout in the example | `5m` |

A parent may attach a UTF-8 unified diff using `patch_base64` and `patch_complete`.
The planner sees decoded lines and verifies findings against reads at the pinned
commits.

An earlier caller deadline takes precedence. Keep the review timeout below the
HTTP write timeout. `TRUVAG3_ORCHESTRATION_TIMEOUT` limits each outbound HTTP call.

An expired review returns HTTP 504. Failed synthesis or invalid output returns HTTP 502 with the managed execution ID when available. A fatal initial catalog failure terminates the process so Kubernetes can restart it. During rollout the agent cancels active reviews and joins their handlers before shutting down the orchestrator and its stores.

The PR parent admits security delegation for relevant changes and instructs its planner to call the specialist. Set `review_focus: "security"` on the parent review operation to request the specialist explicitly. Dependency advisory checks and GitHub publication use the parent workflow. A missing specialist assessment appears as a coverage gap.

### Repository reports and pass limits

| Report field | Meaning |
| --- | --- |
| `report_revision`, `status` | Report version and scan progress. Each pass replaces the cumulative report for that scan. |
| Findings | Retained even when coverage is partial. Earlier read references alone do not prove that assessment finished. |
| Security questions | Resolved only with verified source evidence. Questions needing unavailable artifacts or runtime information remain blockers. |
| `security_severity`, `severity_rationale` | Security impact, separate from the PR's blocking/warning/info priority. |

Configure work per pass with the full setting names:

| Setting | Controls |
| --- | --- |
| `TRUVAG3_SECURITY_SCAN_PAGES_PER_PASS` | Inventory pages |
| `TRUVAG3_SECURITY_SCAN_SOURCE_FILES_PER_PASS` | Source files |
| `TRUVAG3_SECURITY_SCAN_MANIFESTS_PER_PASS` | Dependency manifests |
| `TRUVAG3_SECURITY_SCAN_NO_PROGRESS_PASSES` | Passes without progress before automatic continuation stops |
| `TRUVAG3_SECURITY_SCAN_MAX_INVENTORY_FILES` | Total inventory limit |

---

## Telemetry

The example enables execution recording and LLM debug storage:

| Store | Used for |
| --- | --- |
| Execution records | Steps and delegation in Registry Viewer |
| LLM debug records | Planning nodes and LLM Calls cards |

Both stores can contain reviewed source. To stop future prompt/response capture:

```dotenv
TRUVAG3_LLM_DEBUG_ENABLED=false
```

This does not delete existing captures or remove tool results from execution
storage. The bundled Collector retains operational fields in Jaeger, including
AI attempt status and skill projection counts, and removes prompt previews and
free-text errors. Standalone reviewers suppress event attributes by default.
See [collector configuration](../k8-deployment/OBSERVABILITY.md#otel-collector-config).

The saved retail PR #45 run includes a completed security child under the PR
reviewer. That verifies delegation for the reviewed revision. Source-review
findings and the security specialist assessment are recorded separately.

---

## Troubleshooting

- A repository access error requires a matching profile and credential in the
  repository tool. Provider keys belong in this agent's configuration.
- A missing skill requires `skills-sync` and a successful `skills-check`.
- Partial coverage can include valid findings. Read `gaps`, pending counts and
  the returned `resume_id` before deciding whether another repository pass is useful.
- A throttled scan exposes its retry time. Resume after that time with the
  original identifier to retain verified progress.
- An empty LLM Calls tab requires checking execution and LLM debug capture on
  this agent and opening its returned request ID in Registry Viewer.

Source is sent to the configured AI provider. Dependency queries in legacy
combined scans also send package versions to the advisory service. The agent
uses pinned repository evidence; its findings do not establish runtime
exploitability or prove that tests ran.
