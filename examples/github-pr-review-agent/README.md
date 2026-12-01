# GitHub PR Review Agent

An always-on reviewer for configured GitHub repositories. It accepts signed
GitHub webhooks and requests from other agents. Both use the same review workflow:

1. Pin the review to the PR head and merge-base commits so it uses fixed revisions.
2. Use AIOrchestrator and the review skill to investigate the changes.
3. Ask the security and dependency specialists for relevant checks.
4. Return a draft or post a grouped GitHub review, as requested.

Webhooks and asynchronous submissions use a queue. Calls from other agents wait
for the completed review or an explicit error.

## Table of Contents

- [How to Run This Example](#how-to-run-this-example)
  - [Prerequisites](#prerequisites)
  - [Quick Start (Recommended)](#quick-start-recommended)
  - [Step-by-Step Deployment](#step-by-step-deployment)
  - [First Review and Publication](#first-review-and-publication)
  - [Run Through DevOps Chat](#run-through-devops-chat)
- [Required Tools and Agents](#required-tools-and-agents)
- [Architecture](#architecture)
- [API Reference](#api-reference)
- [Configuration](#configuration)
- [GitHub Webhook Workflow](#github-webhook-workflow)
- [Follow-up Discussions and Poster Identity](#follow-up-discussions-and-poster-identity)
- [Agent Skills and Orchestration](#agent-skills-and-orchestration)
- [Telemetry](#telemetry)
- [Verification and Known Limits](#verification-and-known-limits)
- [Troubleshooting](#troubleshooting)

---

## How to Run This Example

### Prerequisites

Start with the [Getting Started guide](../../GETTING_STARTED.md) for
installation and cloning instructions. This review stack uses the same Kind
infrastructure as DevOps Chat. If following the
[DevOps quickstart](../../GETTING_STARTED.md#quick-start-devops-chat-agent),
deploy the review services into that existing cluster.

| Requirement | Purpose |
| --- | --- |
| Docker or Podman, Kind and kubectl | Build images and run the local Kubernetes deployments |
| Bash, curl and jq | Run setup and verification commands |
| Go 1.27.4 or newer | Local builds and checks of the review agents |
| AI provider credential in each agent | Run the PR, security and dependency investigations |
| GitHub credential in the repository tool | Read authorized repositories and publish permitted reviews |

See [Required Tools and Agents](#required-tools-and-agents) for the five
services and the configuration each owns.

### Quick Start (Recommended)

From the repository root, create
each service's configuration without overwriting an existing file:

```bash
for component in github-repository-tool dependency-advisory-tool security-review-agent dependency-review-agent github-pr-review-agent; do
  if [ ! -f "examples/$component/.env" ]; then
    cp "examples/$component/.env.example" "examples/$component/.env"
  fi
done
```

Set a supported provider credential in **each of the three agents'** `.env`
files. For OpenAI, set `OPENAI_API_KEY`. Models and provider ordering are
configured per agent. Set a credential in DevOps Chat too if using it as the
entry point. The advisory tool uses public APIs without an API key.
Optional Redis data-node/Sentinel credentials are passed through Kubernetes
Secrets; they are not required by the default local Redis setup.

Configure the repository tool's GitHub credential and profile using its
[configuration steps](../github-repository-tool/README.md#quick-start-recommended).
Return here before deployment; the commands below deploy the whole stack.
For bot-authored reviews, supply its App ID, installation ID and
local PEM path. Install the App on the target repositories with Contents read
and Pull requests write permission. For a PAT, reviews appear under its owner.

Each target needs a repository-tool profile with the correct owner/name and
base branch, readable source paths, and `allow_pr_review: true` for publication.
Review posting works with `allow_draft_pr: false` and empty `write_prefixes`.
Those settings govern creating new PRs. The template profile starts read-only,
so enable review posting explicitly. GitHub's numeric repository ID is resolved
by the tool at startup.

In the PR reviewer's `.env`, set:

```dotenv
TRUVAG3_PR_REVIEW_ALLOWED_REPOS=your-org/your-repository
TRUVAG3_PR_REVIEW_DRY_RUN=true
TRUVAG3_PR_REVIEW_POSTING_DISABLED=false
TRUVAG3_PR_REVIEW_WEBHOOK_ENABLED=false
```

Replace `your-org/your-repository` with the exact `repository` value from the
repository tool's profile, not its `id`. `your-org` may be a personal account.
Use this same owner and repository in the review request or PR URL.

Start with dry-run mode for the first check. Set it to false when ready to post.
The disabled webhook setting allows on-demand reviews while a public callback
address is being arranged. Configure `GITHUB_WEBHOOK_SECRET` when enabling
webhooks.

### Step-by-Step Deployment

Run these commands from the repository root after configuring the files:

```bash
# Cold start creates Kind and shared infrastructure, then deploys the tool.
(cd examples/github-repository-tool && TRUVAG3_BUILD_MODE=workspace ./setup.sh full-deploy)
# On an existing cluster, use deploy in the preceding command instead.
(cd examples/dependency-advisory-tool && ./setup.sh deploy)
(cd examples/security-review-agent && ./setup.sh deploy)
(cd examples/dependency-review-agent && ./setup.sh deploy)
(cd examples/github-pr-review-agent && ./setup.sh deploy)

(cd examples/github-repository-tool && ./setup.sh test)
(cd examples/dependency-advisory-tool && ./setup.sh test)
(cd examples/security-review-agent && ./setup.sh skills-check)
(cd examples/dependency-review-agent && ./setup.sh skills-check)
(cd examples/github-pr-review-agent && ./setup.sh skills-check)
(cd examples/security-review-agent && ./setup.sh status)
(cd examples/dependency-review-agent && ./setup.sh status)
curl -fsS http://github-pr-review-agent.localhost/ready | jq .
```

These commands use this checkout's framework code. The repository tool needs
the explicit `TRUVAG3_BUILD_MODE=workspace`; the other four setup scripts select
their workspace Dockerfiles in this checkout. Keep the same build mode when
rebuilding the repository tool. Its default release build uses published modules.

The advisory smoke test queries the real upstream service. Agent deployments
publish their checked-in skill packages through the shared management API.
Use `skills-sync` followed by `skills-check` on an agent if synchronization
failed. All services must share the discovery namespace and reachable Redis
configuration. The repository tool also deploys a separate durable journal.

### First Review and Publication

Use an open PR in the repository you configured. Replace the three values below;
the repository must also appear in `TRUVAG3_PR_REVIEW_ALLOWED_REPOS` and in the
repository tool's profiles. The calls use the embedded deployment above.
If you intend to publish this draft later, enable the profile's `allow_pr_review`
before creating it; keep the reviewer's dry-run setting enabled for now.

```bash
review_owner=your-org
review_repo=your-repository
review_pr=12

jq -n --arg owner "$review_owner" --arg repo "$review_repo" \
  --argjson pr "$review_pr" '{owner:$owner, repo:$repo, pull_number:$pr}' \
  | curl -fsS http://github-pr-review-agent.localhost/api/capabilities/review_pull_request \
      -H 'Content-Type: application/json' --data-binary @- \
      -o /tmp/pr-review-draft.json

jq '{success, error, task_id:.data.task_id, status:.data.status, result:.data.result}' \
  /tmp/pr-review-draft.json
```

The request waits for the review and uses model credits. A successful analysis
has `success: true`, `data.status: "completed"` and a non-null result. This draft
call makes no GitHub write. Inspect findings, coverage, specialist results and
the summary; `completed` does not mean every file was covered or that the PR is
free of defects. A dependency-changing PR is needed to exercise dependency
comparison; a source-only PR may legitimately omit that specialist.

To publish the saved draft, confirm its `summary_status` is `ready` and the
profile already allows reviews. A profile policy change invalidates an older
draft; roll out the repository tool and create a fresh draft in that case. Set
`TRUVAG3_PR_REVIEW_DRY_RUN=false` in the reviewer's `.env`, keep
`TRUVAG3_PR_REVIEW_POSTING_DISABLED=false`, then run from the repository root:

```bash
(cd examples/github-pr-review-agent && ./setup.sh rollout)
jq -e '{task_id:(.data.task_id | select(type == "string" and length > 0))}' \
  /tmp/pr-review-draft.json \
  | curl -fsS http://github-pr-review-agent.localhost/api/capabilities/publish_pull_request_review \
      -H 'Content-Type: application/json' --data-binary @- \
      -o /tmp/pr-review-post.json
jq '.data.result' /tmp/pr-review-post.json
```

This call writes to GitHub. Confirm `post_status: "created"` or `"existing"`
and open the returned review URL. A changed PR head requires a fresh review.
For `unknown`, reconcile the same task rather than creating a new publication.
The local JSON files contain review evidence; keep them only as long as needed.

### Run Through DevOps Chat

The five-service stack also works without DevOps. To add chat, first create its
configuration from the repository root:

```bash
if [ ! -f examples/devops-chat-agent/.env ]; then
  cp examples/devops-chat-agent/.env.example examples/devops-chat-agent/.env
fi
```

Set the provider key in `examples/devops-chat-agent/.env`, then run from the
repository root:

```bash
(cd examples/devops-chat-agent && ./setup.sh deploy)
(cd examples/devops-chat-agent && ./setup.sh skills-check)
# Optional browser UI: no arguments builds, loads and deploys on this cluster.
(cd examples/chat-ui && ./setup.sh)
```

Open `http://chat.localhost/devops.html`. Cluster-management tools such as Jira,
Slack and kubectl tools are not required for this PR-review workflow.

A natural request that authorizes publication is:

> Please review https://github.com/your-org/your-repository/pull/12 and post your findings on the PR. Put findings on the relevant changed lines where possible.

For a draft, ask to keep the review in chat. Registry Viewer at
`http://registry.localhost` shows the DevOps root, delegated investigation and
summary executions, and specialist children. Check the returned GitHub URL and
`post_status` to confirm publication.

Without the UI, send the same natural request to the streaming API:

```bash
curl -N -sS http://devops-chat-agent.localhost/chat/stream \
  -H 'Content-Type: application/json' \
  -d '{"message":"Review https://github.com/your-org/your-repository/pull/12 and keep the draft in chat. Do not post to GitHub."}'
```

If a `*.localhost` name does not resolve, follow the
[local hostname instructions](../../GETTING_STARTED.md#verify-your-setup).
Security and advisory services are cluster-local; their own READMEs explain
port forwarding for direct calls.

---

## Required Tools and Agents

A full review uses five separately deployed services. Each discovers its
dependencies through Redis in the same deployment namespace.

| Component | Responsibility | Configuration it needs |
| --- | --- | --- |
| [github-pr-review-agent](README.md) | Reviews the change, coordinates specialists and prepares the GitHub review | AI provider key, allowed repositories and posting policy |
| [security-review-agent](../security-review-agent/README.md) | Investigates security implications in changed source and supporting code | Its own AI provider key and published security skill |
| [dependency-review-agent](../dependency-review-agent/README.md) | Compares dependency evidence at the PR head and merge base when dependency files change | Its own AI provider key and published dependency skill |
| [github-repository-tool](../github-repository-tool/README.md) | Reads GitHub source and discussion, and posts the final review | GitHub App or PAT credentials, repository profiles and durable publication journal |
| [dependency-advisory-tool](../dependency-advisory-tool/README.md) | Checks package versions against OSV and optionally resolves Maven metadata | Outbound HTTPS access to OSV and Maven Central |

[DevOps Chat](../devops-chat-agent/README.md) is an optional caller. The specialists also expose independent
capabilities for targeted work. Each component's README explains its own setup.
The repository tool holds the GitHub credential used to author reviews. The PR
reviewer's webhook secret authenticates incoming deliveries.

---

## Architecture

```mermaid
flowchart TD
    User["User asks for a PR review"] --> Chat["DevOps Chat or another orchestrator"]
    Chat -->|"Synchronous invocation"| PR["GitHub PR Review Agent"]
    GH["GitHub webhook"] -->|"Signed delivery"| Queue["Durable task queue"]
    Queue --> PR
    PR -->|"Pinned source and discussion"| Repo["GitHub Repository Tool"]
    PR -->|"Security investigation"| Sec["Security Review Agent"]
    PR -->|"Dependency changes"| Dep["Dependency Review Agent"]
    Sec --> Repo
    Dep --> Repo
    Dep --> Advisory["Dependency Advisory Tool"]
    Advisory --> OSV["OSV and optional Maven Central"]
    Sec -->|"Findings and coverage"| PR
    Dep -->|"Advisories and coverage"| PR
    PR -->|"Validated review when posting is requested"| Repo
    Repo -->|"Authenticated review and inline comments"| GitHub["GitHub PR"]
```

The reviewer pins the head and merge-base commits, investigates the change,
and combines the specialists' evidence with its own findings. It verifies
source citations before preparing the review. A separate managed execution
writes the final summary. The repository tool checks the current head and
publication policy before sending the review, which is submitted against the
reviewed commit. A changed head detected by those checks rejects publication.

---

## API Reference

Embedded/worker instances advertise these synchronous capabilities to other agents:

| Capability | Purpose |
| --- | --- |
| `review_pull_request` | Draft a review; performs no GitHub write. |
| `review_and_comment_pull_request` | Review and post under configured policy. |
| `publish_pull_request_review` | Publish/reconcile the retained payload by task ID. |
| `respond_to_pull_request_comment` | Draft an answer to an eligible canonical PR comment. |
| `publish_pull_request_comment_response` | Publish/reconcile the exact retained reply by task ID. |

### Request fields

| Field | Meaning |
| --- | --- |
| `owner`, `repo` | Target repository |
| `pull_number` | Positive PR number |
| `profile_id` | Optional repository-tool profile |
| `head_sha` | Optional expected head commit |
| `request_key` | Optional stable key for retrying the same request |

Reusing a request key returns the saved outcome. Reusing it for a different
request is rejected. A retry while the original call is running waits for that
call instead of starting another review. Saved state is checked every 250 ms by
default; configure `TRUVAG3_PR_REVIEW_REPLAY_POLL_INTERVAL` with a positive duration.
Publication takes `task_id` and uses the exact saved review.

### Synchronous results

| Outcome | Response |
| --- | --- |
| Completed analysis | HTTP 200, `success: true`, `data.status: completed`, non-null `data.result` |
| Failure, cancellation or deadline | Non-2xx HTTP status, `success: false` |
| Publication not confirmed | `post_status: unknown`; do not assume comments were posted |

These calls never return an accepted or running task receipt. They use the
earlier of the caller deadline and `TRUVAG3_PR_REVIEW_TASK_TIMEOUT`. Allow enough
time in the caller, HTTP server and ingress for the full request.

A disconnected caller cancels the work. Saving state after cancellation is limited
by the Redis write timeout. Completed analysis alone does not confirm publication.

The model selects the applicable specialists from the admitted PR scope.
The agent validates the repository, profile and both revisions before dispatch.
`TRUVAG3_PR_REVIEW_MAX_DEPENDENCY_PASSES` caps dependency-specialist invocations per task
and defaults to three. A stopped or unavailable specialist leaves explicit
coverage information in the draft.

A separate managed execution writes the final summary from verified findings
and specialist receipts. An unavailable summary leaves the structured draft
available with publication skipped. Partial reviews can post a `COMMENT` when
requested and permitted. The reply and publication paths keep their existing
repository and head checks.

```bash
curl -fsS http://github-pr-review-agent.localhost/api/capabilities/review_pull_request \
  -H 'Content-Type: application/json' \
  -d '{"owner":"your-org","repo":"your-repository","pull_number":12,"request_key":"review-12-head-a"}'
```

### Publication status

Read `data.status` for task completion and `data.result.post_status` for posting:

| `post_status` | Meaning |
| --- | --- |
| `created`, `existing` | Publication is confirmed; the result includes the review ID and URL. |
| `skipped` | The review was not posted. Check the summary and posting policy. |
| `failed` | The publication attempt failed. |
| `unknown` | Publication is not confirmed. Reconcile the original request before retrying. |

### Asynchronous tasks and recovery

`/api/v1/tasks` has separate submit, GET status and cancel routes. Manual
submissions use `type: review_pr` and the same review input. The service's task
timeout applies. Cancelling a queued task uses the task runtime's cancellation rules.

Webhooks acknowledge an event only after its task has been saved for recovery.
Events with the same numeric repository ID, PR number and head SHA return the
same task ID.

| Situation | Behavior |
| --- | --- |
| Worker restarts | Another worker can reclaim an expired attempt. |
| Too many abandoned leases | After `TRUVAG3_PR_REVIEW_WEBHOOK_MAX_ATTEMPTS` (default 3), the task fails with `WEBHOOK_ATTEMPTS_EXHAUSTED`. Any saved draft remains available. |
| Lease released cleanly | Does not consume the abandoned-attempt allowance. |
| Event redelivered | Returns the saved task ID. Look up that task to see its final status. |
| Draft already saved | Reuses the exact publication payload and journal key. |
| Completed task | Retained for seven days; a later submission may trigger pruning. |
| Synchronous request for an unfinished async review | Returns HTTP 409 `ASYNC_REVIEW_IN_PROGRESS`; does not start duplicate work. |

The internal `get_pull_request_review` and `get_pull_request_comment_response`
routes support task inspection. They are excluded from the planner's capability list.

---

## Configuration

### Review policy

For multiple targets, use a comma-separated list in the reviewer's `.env`:

```dotenv
# Replace both owner/repository pairs with targets configured in the tool.
TRUVAG3_PR_REVIEW_ALLOWED_REPOS=your-org/your-repository,your-org/your-second-repository
```

This list controls review admission as well as posting. Every target must map
unambiguously to an actual repository-tool profile. A profile ID may differ from
its repository name.

GitHub App/PAT repository access, repository-tool profiles and this allowlist
must all permit the target. DevOps Chat and the security/dependency specialists
need no additional repository allowlist; they use the repository tool's profiles.
The advisory tool receives package evidence and does not access GitHub repositories.

Posting requires all of:

- `TRUVAG3_PR_REVIEW_DRY_RUN=false` and the posting kill switch disabled.
- Posting intent from `review_and_comment_pull_request`, an explicit retained-draft
  publication, or `TRUVAG3_PR_REVIEW_DEFAULT_POST=true` for webhooks.
- The repository is allowed and its repository-tool profile enables PR reviews.
- The repository tool accepts the reviewed head, profile version and positions.

`REQUEST_CHANGES` is separately enabled and confidence-gated. APPROVE and merging
are outside this agent's scope. Existing chat HITL settings apply to the new write
capabilities when configured; no cross-service approval-proof protocol is added.

The review body and comments are prepared once and saved before posting.
The repository tool records the publication intent and result in its journal.
If the result is unknown, reconcile that saved payload using the original key.

| Finding location | Where it is posted |
| --- | --- |
| Exact defect line is in the diff | Inline comment at that line. |
| Defect is outside the diff, but relates to a changed line | Inline comment only with a verified changed-line quote and an explanation of the relationship. The model assesses that relationship; code verifies the source and diff position. |
| No verified inline anchor | Review body. |

A related-line comment names the actual defect location and explains the link.
At most 30 inline comments are sent. The body contains supported findings and
coverage, but its size limit can make it shorter than the full saved summary.

When the model identifies a pre-existing defect in an unchanged supporting file,
the reviewer can verify the same excerpt with a bounded read at the pinned merge
base. If the base excerpt is unavailable or differs, the origin stays unknown.

A complete review with none of the following produces a clean acknowledgment:

- Source findings or previously reported findings.
- Introduced, pre-existing or uncompared advisory matches.
- Coverage gaps.

Resolved advisory matches alone do not prevent this message:

> Review completed. The reviewed changes look good, with no actionable issues found.

A posting request sends it as a `COMMENT` review. A draft request returns it
without posting. Partial reviews explain what could not be checked.

Previously discussed defects count in `previously_reported_findings`. They prevent
a clean acknowledgment, but their duplicate comments are omitted. Matching covers
the same head and a verified single parent. After a multi-commit push or merge
commit, an older finding can appear again.

Source analysis remains separate from independently verified CI checks.

### Evidence and budgets

A fitting PR uses one analysis partition with exact head and merge-base source.
Larger reviews use source groups and overlapping windows with original line
offsets. Each partition is a managed autonomous AIOrchestrator request. Planning,
continuation, argument resolution and synthesis can add model calls; a fitting PR
is not a promise of one total model call. The orchestrator chooses supporting
README, contract, caller and test reads instead of a fixed four-file/two-search
sequence. Discussion responses also choose their source reads through orchestration.

The dependency specialist reads exact changed manifests and their admitted
companions through the repository tool, then obtains advisory receipts. Its
read and request limits bound large lockfiles independently of the PR source
partition. Results describe known package advisories and graph coverage.
Unavailable reads/checks and forced termination remain explicit coverage gaps.

Configure the selected model's budget. This table lists code defaults; the
shipped `.env.example` overrides the input budget to 512000. Select a model with
enough context for the configured input, output reserve and safety margin.

| Setting | Default |
| --- | ---: |
| `TRUVAG3_PR_REVIEW_MODEL_INPUT_TOKENS` | 128000 |
| `TRUVAG3_PR_REVIEW_OUTPUT_TOKENS` | 4096 |
| `TRUVAG3_PR_REVIEW_TOKEN_SAFETY_MARGIN` | 4096 |
| `TRUVAG3_PR_REVIEW_MAX_WHOLE_PR_TOKENS` | 80000 |
| `TRUVAG3_PR_REVIEW_MAX_SHARD_TOKENS` | 60000 |
| `TRUVAG3_PR_REVIEW_MAX_MODEL_CALLS` | 16 |
| `TRUVAG3_PR_REVIEW_MAX_INVESTIGATION_STEPS` | 32 |
| `TRUVAG3_PR_REVIEW_MAX_EVIDENCE_READ_BYTES` | 16000 |
| `TRUVAG3_PR_REVIEW_MAX_FILES` | 100 |
| `TRUVAG3_PR_REVIEW_MAX_SOURCE_BYTES` | 8388608 |
| `TRUVAG3_PR_REVIEW_WAIT_SECONDS` | 20 |

The investigation step limit accepts 1–200 dispatches and the supporting-file read limit accepts 512–4194304 bytes. The model-call budget accepts 4–64 calls. A minimal investigation and final summary each use one planning call and one synthesis call. Additional steps or partitions may need a larger budget.

The recorded local acceptance deployment used native OpenAI `gpt-6.1-sol` with a 16,384-token
output allowance and `TRUVAG3_AI_REASONING_TOKEN_MULTIPLIER=1` to keep that cap
exact. The code default and template output allowance remain 4,096. To reproduce
that output setting, put these values in the reviewer's `.env` before rollout:

```dotenv
TRUVAG3_PR_REVIEW_OUTPUT_TOKENS=16384
TRUVAG3_AI_REASONING_TOKEN_MULTIPLIER=1
```

Prompt sizing uses a conservative estimate: up to one token per UTF-8 byte,
including instructions, metadata and supporting context. It then reserves output
space and a safety margin. Configure the provider and model to match this limit.

| Review condition | Result |
| --- | --- |
| Oversized lines, limited source windows, partial searches or failed analysis | Explicit coverage gaps |
| Invalid general-review output | Coverage gap |
| Specialist completed, but general review is partial | Parent verifies and keeps specialist findings and their execution ID |
| All general-review groups fail and no specialist assessment is available | Request fails |
| New dependency advisories but no source findings | Advisories still appear in the verdict |

A matching package advisory does not prove that the application can reach the
vulnerable code.

Legacy manifest/merge-model, huge-PR threshold, skip-lockfile and posting-throttle
settings are reserved compatibility inputs; the current pipeline does not use
them. Advisory checks include supported changed manifests even when large lockfile
source is outside the model budget. CI logs/check runs are not fetched in this
release and are not represented as independently verified.

### Deployment modes and readiness

Use Go 1.27.4 or newer for this example's build and vulnerability checks. Both
container build paths use Go 1.27.4. After changing source, use `./setup.sh rebuild`;
a configuration-only change uses `./setup.sh rollout`.

`./setup.sh deploy-split` retains separate API and worker deployments; embedded
mode runs both in one process. Workers use the standard framework HTTP/discovery
host for synchronous agent capabilities and the existing task runtime for queued
work. API-only processes accept webhooks and asynchronous task submissions; they
do not advertise synchronous review capabilities. In split mode, callers discover
the worker service rather than sending synchronous requests to the API service.

The registered reviewer worker bridges lifecycle cancellation into both review
and discussion handlers while preserving the task's trace, caller and conversation
context. Redis queue polls default to 1s (`TRUVAG3_PR_REVIEW_DEQUEUE_TIMEOUT`,
1s–5s). Keep the framework Runnable drain budget long enough for request cleanup
and task settlement; the environment template uses 30s and manifests allow 60s
for pod termination.

`/health` checks process liveness without contacting dependencies. `/ready`
requires initialized discovery and Redis connectivity, plus AI/orchestration in
worker/embedded mode. `TRUVAG3_PR_REVIEW_READINESS_TIMEOUT` bounds the Redis check
to 2s by default (positive, at most 2s), below the manifest's 3s probe timeout.

---

## GitHub Webhook Workflow

Webhook-triggered reviews are off by default (`TRUVAG3_PR_REVIEW_WEBHOOK_ENABLED=false`).
While disabled, the endpoint returns HTTP 503 before reading/admitting an event;
agent-invoked reviews continue to work.

For automatic publication, also set `TRUVAG3_PR_REVIEW_DEFAULT_POST=true`
and satisfy the [posting policy](#review-policy). Set
`TRUVAG3_PR_REVIEW_REVIEW_DRAFTS=true` if draft PR webhook events should run.

To enable GitHub delivery:

1. Provide a public HTTPS URL ending in `/webhook/github` that routes to this
   reviewer's service. The setup script creates local ingress, not a public tunnel.
2. In GitHub, select `application/json` and set the secret to match
   `GITHUB_WEBHOOK_SECRET` in the agent's `.env`.
3. Subscribe to **Pull requests**, **Pull request review comments** and **Issue comments**.
4. Set `TRUVAG3_PR_REVIEW_WEBHOOK_ENABLED=true`, then run `./setup.sh rollout`.

For automatic posting, the reviewer's `.env` needs these values in addition to
the allowed repositories and repository-tool policy configured earlier:

```dotenv
GITHUB_WEBHOOK_SECRET=replace-with-your-shared-secret
TRUVAG3_PR_REVIEW_WEBHOOK_ENABLED=true
TRUVAG3_PR_REVIEW_DEFAULT_POST=true
TRUVAG3_PR_REVIEW_DRY_RUN=false
TRUVAG3_PR_REVIEW_POSTING_DISABLED=false
```

The PR handler accepts `opened`, `reopened`, `synchronize` and `ready_for_review`.
Draft PRs are skipped unless enabled by the draft setting above.

Open or update a test PR and inspect GitHub's webhook delivery response. An
accepted PR event returns HTTP 202 with `task_id`; this confirms queue admission,
not a completed review. Use that ID to inspect progress through the local API:

```bash
curl -sS http://github-pr-review-agent.localhost/api/capabilities/get_pull_request_review \
  -H 'Content-Type: application/json' \
  -d '{"task_id":"replace-with-task-id-from-delivery"}' | jq .
```

When `data.status` is `completed`, inspect `data.result.post_status` and the
GitHub review URL. A skipped event returns its reason instead of creating work.

GitHub sends events automatically but does not automatically retry failed
deliveries. After fixing a failure, use its delivery/redelivery UI.
See [GitHub's redelivery instructions](https://docs.github.com/en/webhooks/testing-and-troubleshooting-webhooks/redelivering-webhooks).
The local address `github-pr-review-agent.localhost` cannot receive Internet deliveries.

---

## Follow-up Discussions and Poster Identity

With webhooks enabled:

| Event | What triggers a reply |
| --- | --- |
| `pull_request_review_comment.created` | A human reply in an inline thread recorded as belonging to this reviewer. |
| `issue_comment.created` | A new PR conversation comment starting with `/pr-review`, followed by a question. Regular issues are excluded. |
| Edited comments or unrelated conversation | No reply. |

The reviewer checks current source and can correct its own finding. It does not
resolve threads or claim that tests or CI ran. A claim about a finding's current
status requires a verified quote from the current head.

For inline discussions, the repository tool checks the original comment against
its journal. Sensitive findings, edited thread roots and older roots without a
recorded disclosure policy receive status and location information without source
excerpts. A reply drafted before this check must be assessed again before posting.

Other agents draft replies with `respond_to_pull_request_comment`:

| Input | Value |
| --- | --- |
| `owner`, `repo`, `pull_number` | Target PR |
| `comment_id` | Comment to answer |
| `comment_kind` | `review_comment` or `issue_comment` |

Use the returned `task_id` to retrieve or publish the saved reply. DevOps publishes
only when asked and permitted by repository policy; it does not write the reply itself.

Webhook replies follow `DEFAULT_POST`, dry-run, the posting kill switch and profile
policy. A signed comment event is acknowledged only after its task can be recovered.
After restart, the worker reuses the saved reply body and publication key. The
repository tool checks its journal before sending another GitHub write.

The logical poster is `github-pr-review-agent`. The repository tool captures the
actual GitHub numeric author identity and outgoing comment IDs in its dedicated
durable journal. It never ignores a human solely because they share the account
used by the agent. A copied marker does not establish ownership; editing an
outgoing comment does not erase its outgoing-ID record. Known GitHub Bot actors
are also ignored. Older reviews without confirmed poster attribution remain
unowned; a marker-based recovery does not grant this attribution.

Before sending a reply, the tool atomically saves a pending record with no expiry.
This blocks the thread so a webhook cannot reach the model before the posting
result is saved.

- The worker waits briefly, up to the configured limit, for an in-flight posting result.
- A missing or uncertain result keeps the thread paused. It never permits another POST.
- For recovery, an operator uses `reconcile_pull_request_comment_reply` with the
  original reply key and an outgoing comment ID from the POST result or audit evidence.
- Recovery verifies the exact body, parent comment and expected author. It repairs
  the saved result without writing to GitHub.

Do not choose a recovery ID by searching for matching text or usernames.

| Discussion limit | Default / allowed range |
| --- | --- |
| Thread pages | 10 |
| Thread comments | 100 |
| Total UTF-8 comment-body bytes | 262144 |
| Reply body: `TRUVAG3_PR_REVIEW_REPLY_BODY_BYTES` | 15000; allowed 512–15000 |
| Exact source excerpts per reply | Up to 8, each 8–1500 bytes |

The tool's thread limits use `REPOSITORY_TOOL_MAX_COMMENT_THREAD_*`. Reaching a
limit stops automatic analysis/publication rather than discarding context. The
tool's review-body limit also applies to replies.

Model, source and output limits still apply. The saved head commit and discussion
fingerprints must still match when the reply is posted.

---

## Agent Skills and Orchestration

`CreateResolvedOrchestrator` constructs the reviewer after discovery becomes
available. The framework-managed worker Runnable starts it before consuming tasks;
shutdown drains workers before stopping the orchestrator and closing its owned
Redis backends. Readiness requires an initialized orchestrator in worker/embedded
mode. API-only instances retain queue/status/publication duties.

The required `code-review/pr-review-investigation` skill lives in
`skills/packages/code-review/pr-review-investigation.json`. Setup prepares it on
all deployment paths; `./setup.sh skills-sync` and `skills-check` repair or verify
publication explicitly. Replicas bind the published revision and never publish
skills at startup. A missing required package prevents model execution.

The agent checks the pinned changes and registered capabilities, then tells the
model which specialist checks are needed:

| Review need | Delegation |
| --- | --- |
| Relevant source changes or explicit security focus | One synchronous `security-review-agent` step. |
| Dependency changes | `dependency-review-agent/review_pull_request_dependencies` at the same head and merge base. |

The model plans follow-up passes within the configured limit (default 3). Only
the first source group coordinates specialists; each specialist can also be
called independently.

The agent's code:

- Checks each call's repository, profile and fixed revisions.
- Keeps the latest cumulative result and postpones retries during cooldown.
- Reports missing assessments and unfinished work as coverage gaps.
- Removes inapplicable specialist steps when safe; rejects other out-of-scope calls.

A retry that switches capabilities must pass a new plan check. Retries of the
same capability and autonomous continuation remain available. Investigation
plans cannot call the reviewer itself or its parent, publish reviews, or recover
poster identity. General source evidence comes from repository-tool reads.

The host validates structured synthesis against exact observed source and original
line offsets, retains the resulting payload once, and applies publication policy
outside orchestration. The existing public analysis endpoints now advertise
CapabilityOrchestrator; typed status/publication RPCs remain available for callers.
Existing aliases are retained for API compatibility, and all are absent from the
reviewer's own catalog. Incoming delegation and validated conversation identity
are retained through the task queue and restored before the managed child execution.

Review evidence is not shortened by source trimming or distillation. Continuation
and argument resolution preserve exact source bytes. The AIClient adapter checks
context, output and call limits without rewriting the recorded prompt. An oversized
prompt fails explicitly. Use line-range reads for large supporting files.

| Setting or result | Meaning |
| --- | --- |
| Model-call limit | Covers all source groups and orchestration phases. Provider HTTP retries keep their own retry limits. |
| `TRUVAG3_PR_REVIEW_SHARD_MODEL` | Model used for all investigation AI phases. |
| `TRUVAG3_PR_REVIEW_OUTPUT_TOKENS` | Output limit for those phases. |
| `orchestration_ids` | Review execution IDs for inspecting steps, skills and traces. |
| `orchestration_id` | Equivalent execution ID for a reply. |

Webhooks remain disabled in the environment template.

---

## Telemetry

Domain telemetry is declared before telemetry initialization. Counters use the
`github_pr_review.*_total` names: `tasks_processed`, `comment_responses`,
`shards_reviewed`, `findings`, `coverage_gaps`, `findings_dropped`,
`provider_errors` and `posts_attempted`. The previous unsuffixed counter names
are replaced because the current emitter inferred them as histograms. Task and
comment duration histograms retain their `_duration_ms` names. Labels are bounded
outcomes/stages, never PR paths, arbitrary errors, correlation or skill IDs.
Publication attempts distinguish the current attempt's outcome from retained
receipt state, including failed reconciliation of a previously confirmed write.

---

## Verification and Known Limits

Offline tests cover exact model-visible source, whole-PR budgeting, invalid model
output, findings outside the diff, task replay, publication-payload replay and
bounded status retrieval. Smoke checks must remain separate from paid model calls
and GitHub writes. `mock-webhook` sends a fixed `acme/payments` fixture with a
random head; the configured repository allowlist normally rejects it. It checks
synthetic webhook handling, not a real end-to-end review. Use an actual open PR
and the documented draft or publication workflow to verify review results.

Planner capability exclusion routes
DevOps through this reviewer; it does not authenticate all possible HTTP callers.
Use existing deployment access controls and repository-tool permissions. Cleanup
must preserve the repository tool's journal and business records.

Recorded live checks include a DevOps-initiated review of retail PR #45 that
published one bot-authored review with an inline regression finding, and a PR #43
dependency review that published an explicit partial-coverage result. PR #43's
dependency child also had a summary failure; the parent's usable published result
does not make that child execution successful. These recorded checks cover
specific PR revisions. Large-PR performance requires separate validation.

---

## Troubleshooting

| Symptom | What to check |
| --- | --- |
| Repository rejected | Match the allowed owner/name to a repository-tool profile and confirm the credential can access it. |
| Review completed but nothing posted | Check `post_status`, dry-run, the posting kill switch, `allow_pr_review`, and whether the request asked for publication. |
| Missing specialist or skill | Check deployment readiness, discovery namespace and the relevant agent's `skills-check`. Setup sync warnings need attention. |
| Changed head rejected | Start a new review of the current commit. The retained draft belongs to its original head. |
| Partial coverage | Read `skipped_files` and specialist reports for coverage limits. `rejected_findings` identifies individual rejected candidates by path, proposed line and side. Accepted `findings` carry `evidence_status: verified`, including when another candidate in the same file was rejected. |
| No webhook review | Check the public route, signature secret, event subscriptions, allowlist and draft policy. A localhost ingress cannot receive GitHub Internet deliveries. |
| Uncertain publication | Reconcile the retained task and original publication key. Preserve the repository tool's journal. |

Execution and LLM debug stores can contain reviewed source. Process logs and
traces provide operational correlation. Keep those stores access-controlled.
The shared collector's export filters apply when using the supplied infrastructure.
