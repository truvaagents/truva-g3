# GitHub Repository Tool

Agents discover `github-repository-tool` through the framework registry. It
reads repository files and pull requests at pinned revisions and can publish
reviews, replies and draft PRs when the selected repository profile allows them.
The tool calls GitHub directly using its own credential.

## Table of Contents

- [How to Run This Example](#how-to-run-this-example)
  - [Prerequisites](#prerequisites)
  - [Quick Start (Recommended)](#quick-start-recommended)
  - [Step-by-Step Deployment](#step-by-step-deployment)
- [Related Tools and Agents](#related-tools-and-agents)
- [Architecture](#architecture)
- [API Reference](#api-reference)
- [Configuration](#configuration)
- [Review Publication and Discussion Limits](#review-publication-and-discussion-limits)
- [Telemetry](#telemetry)
- [Verification](#verification)
- [Troubleshooting](#troubleshooting)

---

## How to Run This Example

### Prerequisites

Follow the [Getting Started guide](../../GETTING_STARTED.md) for prerequisites,
cloning and shared Kind infrastructure.

| Requirement | Purpose |
| --- | --- |
| Docker or Podman, Kind, kubectl, Bash, curl and jq | Local deployment and checks |
| Go version from [go.mod](go.mod) | Local builds and tests |
| GitHub App or PAT | Access to the configured repositories |
| Redis and durable journal | Discovery, shared quota and publication records |

The tool needs no AI provider key.

### Quick Start (Recommended)

From the repository root, create the local configuration:

```bash
cd examples/github-repository-tool
./setup.sh init-config
if [ ! -f profiles/repositories.local.json ]; then
  cp profiles/read-only.json profiles/repositories.local.json
fi
```

**Configure `.env` and the profile before deploying.** Choose one authentication
method:

| Method | Settings in `.env` | GitHub author |
| --- | --- | --- |
| GitHub App | `GITHUB_APP_ID`, `GITHUB_APP_INSTALLATION_ID`, `GITHUB_APP_PRIVATE_KEY_FILE` | App bot |
| Personal access token (PAT) | `GITHUB_TOKEN` only | Token owner |

The tool rejects mixed App and PAT credentials. For an App, use an installation
with access to the repositories in your profiles. The private-key setting is a
local RSA PEM file path. Keep the file outside the checkout and quote paths
containing spaces.

In `profiles/repositories.local.json`, replace the sample `repository` with
your `owner/repository`, set its actual base branch and choose a unique `id`.
Keep `read_prefixes: ["."]` to allow reviews across the repository. Set
`allow_pr_review: true` if this tool will publish reviews; leave
`allow_draft_pr: false` and `write_prefixes: []` unless it must create PRs too.
Do not add `repository_id`: the tool resolves it from GitHub at startup.

The examples below use these placeholders consistently:

| Example value | Replace with |
| --- | --- |
| `your-org` | Your GitHub organization or personal account name |
| `your-repository` | Your repository name, without a URL or `.git` suffix |
| `your-profile-id` | A unique local profile ID; use the same ID in direct tool calls |
| `main` | The actual target base branch, if it has a different name |

The profile ID is a local label. The `repository` value is the real GitHub
identity. The PR reviewer's allowlist uses `your-org/your-repository`, **not**
`your-profile-id`.

Select that file and **one** credential method in `.env`:

```dotenv
REPOSITORY_TOOL_PROFILES_FILE=profiles/repositories.local.json
# GitHub App: use your App ID, installation ID and local downloaded key path.
GITHUB_APP_ID=
GITHUB_APP_INSTALLATION_ID=
GITHUB_APP_PRIVATE_KEY_FILE=
# PAT alternative: leave all three App settings blank and set this instead.
GITHUB_TOKEN=
```

The blank credential values are intentional. Fill only the selected method
with your real values; do not paste placeholder text as a credential.

An App must be installed on each configured repository. Use these repository
permissions for either an App or a fine-grained PAT:

| Workflow | Contents | Pull requests |
| --- | --- | --- |
| Read source and PRs | Read | Read |
| Post reviews and replies | Read | Write |
| Create draft PRs with file changes | Write | Write |

An App installation token renews automatically; do not
paste a short-lived installation token into `GITHUB_TOKEN` for ongoing use.
Commit author fields are needed only when `allow_draft_pr` is enabled, not for
posting reviews.

For a new App, use GitHub's
[installation authentication guide](https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/authenticating-as-a-github-app-installation)
to obtain the App ID and installation ID, and its
[private-key guide](https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/managing-private-keys-for-github-apps)
to download the PEM. Set the local PEM path in `.env`; setup mounts the file into
the container. Do not use the App's client ID or client secret for these settings.
Incoming webhook configuration belongs to the PR reviewer and can remain disabled
while testing App-authored on-demand reviews.

`validate` checks local configuration inputs. Startup then validates typed policy
and GitHub access, so a passing `validate` alone does not prove the credential
can read your repository. The read-only template names our demo repository;
new adopters should replace it with a repository their credential can access.

After configuring those files, run from `examples/github-repository-tool`:

```bash
./setup.sh validate
TRUVAG3_BUILD_MODE=workspace ./setup.sh full-deploy
# On an existing cluster, use deploy instead of full-deploy above.
./setup.sh test
```

This command uses framework sources from this checkout. Omit
`TRUVAG3_BUILD_MODE=workspace` to use the published framework dependencies;
see [Build modes](#build-modes).

### Step-by-Step Deployment

1. Configure the credential, repository profiles and permitted operations.
2. Run `./setup.sh validate` to check configuration inputs.
3. Run `TRUVAG3_BUILD_MODE=workspace ./setup.sh full-deploy` for a cold cluster,
   or `TRUVAG3_BUILD_MODE=workspace ./setup.sh deploy` on an existing cluster.
4. Run `./setup.sh test` to verify health, schemas and configured profiles.

On an existing cluster, `deploy` builds the image, deploys the journal and starts
the tool in `truvag3-examples`.

The read-only smoke test at `http://github-repository-tool.localhost` checks:

- Liveness and readiness.
- Registered capabilities and JSON schemas.
- Configured repository profiles.

Readiness checks quota Redis and, for profiles that allow writes, the journal's
persistence policy.

| Task | Command |
| --- | --- |
| Deploy source code changes from this checkout | `TRUVAG3_BUILD_MODE=workspace ./setup.sh rebuild` |
| Apply profile or credential changes | `./setup.sh rollout` |
| List build, log, forwarding and cleanup commands | `./setup.sh help` |

---

## Related Tools and Agents

| Caller | Purpose | Documentation |
| --- | --- | --- |
| GitHub PR Review Agent | Source investigation, grouped reviews and follow-up replies | [README](../github-pr-review-agent/README.md) |
| Security Review Agent | Pinned source reads and searches | [README](../security-review-agent/README.md) |
| Dependency Review Agent | Dependency inventory and full manifest reads | [README](../dependency-review-agent/README.md) |

The tool can also serve direct HTTP callers within its configured access policy.

---

## Architecture

Agents discover this tool's public capabilities through Redis. The tool
validates the configured repository and scope, then sends authenticated GitHub
requests. Reads identify immutable commits and file evidence. Writes retain
intent and confirmed receipts in a separate durable journal for retries and
reconciliation. GitHub App tokens are renewed by the tool.

---

## API Reference

All capability endpoints accept JSON at `/api/capabilities/<name>`. Read the
input schema at the same path with `/schema` appended. Responses use the
framework `success`, `data` and `error` envelope.

| Operation | Capabilities |
| --- | --- |
| Select repository and revision | `list_repository_profiles`, `resolve_repository_revision` |
| Discover and read source | `list_repository_files`, `find_repository_files`, `read_repository_file`, `read_repository_file_range`, `search_repository_text` |
| Read PR evidence | `list_open_pull_requests`, `get_pull_request_changes`, `list_pull_request_comments` |
| Publish a review | `create_pull_request_review` |
| Read and reply to discussion | `get_pull_request_comment_context`, `reply_to_pull_request_comment`, `reconcile_pull_request_comment_reply` |
| Create and recover a draft PR | `create_draft_pull_request`, `reconcile_repository_publication`, `get_repository_publication_inputs` |

For example, inspect authorized profiles before choosing a target:

```bash
curl -fsS http://github-repository-tool.localhost/api/capabilities/list_repository_profiles \
  -H 'Content-Type: application/json' -d '{}'
```

Use the returned `profile_id` and `profile_version` for the selected repository.
The configuration file accepts owner/name in `repository`; the numeric
`repository_id` comes from GitHub at startup and is returned by the tool.
Complete reads return text and integrity hashes at the requested commit.
Range reads and searches expose coverage information.
Full reads default to 64 KiB. A caller can set `max_bytes` up to
`REPOSITORY_TOOL_MAX_RANGE_SOURCE_BYTES` (4 MiB by default) without changing
the default for other callers.

To check GitHub access end to end, resolve your repository's current default
branch through the tool (replace the profile ID and repository):

```bash
curl -fsS http://github-repository-tool.localhost/api/capabilities/resolve_repository_revision \
  -H 'Content-Type: application/json' \
  -d '{"profile_id":"your-profile-id","repository":"your-org/your-repository","use_default_branch":true}' | jq .
```

Expect `success: true` and `data.source_commit_sha`. Use the `profile_id` returned
by `list_repository_profiles`. This call reads GitHub without creating a PR
or posting a comment.

A minimal review-enabled `profiles/repositories.local.json` looks like this.
Replace the placeholders using the table above:

```json
{
  "profiles": [
    {
      "id": "your-profile-id",
      "repository": "your-org/your-repository",
      "base_branch": "main",
      "read_prefixes": [
        "."
      ],
      "write_prefixes": [],
      "allow_draft_pr": false,
      "allow_pr_review": true
    }
  ]
}
```

Store it in the file named by `REPOSITORY_TOOL_PROFILES_FILE`. Confirm the
repository's base branch and the credential's access before rollout.
For additional repositories, add one object per repository to `profiles`, each
with a unique `id` and its own branch and path policy. The GitHub credential must
have access to every configured target.

---

## Configuration

### Repository permissions

The [.env template](.env.example) selects the [read-only example profile](profiles/read-only.json).
For the retail demo, set `REPOSITORY_TOOL_PROFILES_FILE=profiles/retail-bot.json`
and the commit author fields in `.env` to enable reviews on
`truvaagents/retail-order-service` and draft changes under
`testdata/pr-review-acceptance/`. To configure your own repositories, copy the read-only profile to
`profiles/repositories.local.json`, edit its owner, repository, base branch and
permitted paths, and set `REPOSITORY_TOOL_PROFILES_FILE` in `.env` to that
file. Run `./setup.sh rollout` to load policy changes. Existing installations
keep the profile file selected in their own `.env`.

- For private source, grant the installation Contents read permission.
- To post PR reviews, enable `allow_pr_review` on the target profile and grant
  the token pull request write access. The dedicated Redis journal records
  publication receipts and outgoing comment IDs across restarts.
- Draft PR creation uses `allow_draft_pr`, write prefixes and the configured
  commit author. Grant Contents write and Pull requests write for this path.
  For bot-authored commits, set the commit author name to the bot login and
  its email to `BOT_USER_ID+BOT_LOGIN@users.noreply.github.com`. The [signed publication profile](profiles/repositories.json)
  additionally requires an approval for the exact candidate. Configure the
  signer's reviewer ID and Ed25519 public key for that profile.
- Setup creates the App key Secret and mounts it read-only. The local run uses
  the original file. The tool renews installation tokens in memory. After key
  rotation, run `./setup.sh rollout` with the replacement file. Review-enabled
  installations look up the bot user ID for reply recovery on older threads.
- The setup script stores a configured PAT in the `github-repository-tool-secrets`
  Kubernetes Secret. Optional Redis ACL credentials for discovery and quota
  use the same Secret. Kind defaults to standalone Redis at
  `redis.truvag3-examples:6379`. For another topology, set the framework's
  structured Redis settings to addresses reachable from the pod.
  `REPOSITORY_TOOL_JOURNAL_REDIS_URL` in the local `.env` is for local runs.
  The Kind manifest supplies its dedicated journal address. The service listens
  on port 8394. Normal cleanup preserves the journal and its PVC.

### Build modes

Builds use the published framework versions in [go.mod](go.mod) by default:

```bash
./setup.sh build
./setup.sh docker-build
```

To use a local framework checkout:

```bash
TRUVAG3_BUILD_MODE=workspace ./setup.sh build
TRUVAG3_BUILD_MODE=workspace ./setup.sh docker-build
```

Release images use this directory as their build context. Workspace images use
the framework root. Setup depends only on the shared `examples/k8-deployment`
helper. For a copied release example, set `TRUVAG3_ROOT` to the framework checkout.

### Publishing executable files

Set `file_mode_paths` in a draft publication profile to the exact files that
may change Git mode, for example `["mvnw"]`. Each path must also be within the
profile's read and write scopes. Supply the full file text, its existing blob
SHA (or null for a new file), and `"mode": "100755"` for an executable.
Use `"100644"` for a non-executable file. Omitting `mode` preserves the
existing Git mode. Mode participates in review, replay and duplicate checks.

---

## Review Publication and Discussion Limits

If GitHub has yet to confirm a review, retry with the original `review_key` and identical content. A journal lookup failure leaves the earlier publication outcome unknown. If GitHub confirmed a reply but its local receipt could not be saved, use `reconcile_pull_request_comment_reply` with the original `reply_key` and the confirmed outgoing comment ID.

Failures proven to occur before the HTTP send release the pending write record
when journal cleanup succeeds. An ambiguous transport outcome keeps it for
reconciliation and prevents another POST. This distinction applies to reviews
and replies; a timeout alone does not establish that GitHub received nothing.

| Discussion limit | Environment variable | Default |
| --- | --- | ---: |
| Pages per thread | `REPOSITORY_TOOL_MAX_COMMENT_THREAD_PAGES` | 10 |
| Comments per thread | `REPOSITORY_TOOL_MAX_COMMENT_THREAD_COMMENTS` | 100 |
| Aggregate UTF-8 body bytes | `REPOSITORY_TOOL_MAX_COMMENT_THREAD_BYTES` | 262144 |

The tool reports an incomplete thread when a limit prevents a complete read. Automatic replies require complete context.

---

## Telemetry

Capability logs carry request and trace correlation. Traced GitHub requests
link upstream reads and writes to the calling agent. Request, error and
publication-outcome counters accompany framework tool-call duration metrics.
Health, readiness and discovery probes are excluded from tracing. Use the
calling agent's execution in Registry Viewer to follow the operation into
Jaeger. The publication journal retains write intent and confirmed receipts.

---

## Verification

Run `GOWORK=off go test ./...` for local fixtures and `./setup.sh test` for
deployed health, schema and profile checks. A real publication requires a
write-enabled profile and an explicit review or draft request.

The recorded retail PR #45 check confirmed one review and one inline comment
authored by the configured GitHub App's bot. This confirms visible attribution
for that run. Token renewal and publication recovery require their own checks.

---

## Troubleshooting

| Symptom | What to check |
| --- | --- |
| App configuration rejected | Supply all three App settings and leave `GITHUB_TOKEN` empty. Use a readable RSA PEM path. |
| GitHub denies access | Verify installation repository selection and the operation's required Contents/Pull requests permissions. |
| Posting denied by profile | Enable `allow_pr_review` for comments or configure draft write scope for creating PRs. |
| File exceeds the read budget | Adjust `REPOSITORY_TOOL_MAX_FILE_BYTES` and downstream request budgets together, or use source line ranges. Advisory scans need complete manifest bytes. |
| GitHub throttling | Respect the returned retry delay. The tool shares a cooldown through Redis. |
| Journal readiness failure | Check the dedicated journal and its required persistence configuration before retrying a write. |
| Unknown write outcome | Use the original publication/review/reply key and the supported reconciliation path. |

Keep the journal and its persistent volume when rolling out or cleaning up the
tool. It supplies duplicate protection and the outgoing identities used to
prevent the review agent from answering its own comments.
