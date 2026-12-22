# Flowsk

**Flowsk** (`github.com/mindmain/flowsk`) is a local-first, network-capable project, strategic goal, clarification question, and multi-agent task coordination engine written in Go (`CGO_ENABLED=0`). A single static binary (`flowsk`) ships the terminal CLI (including live `flowsk board --watch` and SQLite snapshot backup/restore), the embedded Angular Web UI (`flowsk ui`), the Buf Connect (`ConnectRPC` + SSE) server (`flowsk serve`), and the **Cloudflare Code Mode** Model Context Protocol (`MCP`) server (`flowsk mcp serve`).

- **Self-Contained `~/.flowsk` Memory**: By default (`FLOWSK_SERVER_URL` unset), all state lives in `~/.flowsk/` (`flowsk.db`, `config.yaml`, `local_paths.json`, `snapshots/`, and per-project/per-task Markdown docs). Zero `.flowsk` files are ever created inside your Git repositories, and host filesystem paths are never transmitted over the network.
- **SQLite FTS5 + BM25 & PostgreSQL Dual Engine**: Runs zero-setup pure-Go SQLite WAL (`modernc.org/sqlite`) with FTS5 full-text indexing & BM25 relevance ranking across tasks and comments out of the box, or switches seamlessly via `--db-driver postgres` (`jackc/pgx/v5` + GIN full-text indexes) for shared team deployments.
- **Cloudflare Code Mode for AI Agents**: Instead of exposing dozens of chatty CRUD tools or a custom DSL, Flowsk's MCP server embeds a hermetic pure-Go ES6 JavaScript sandbox (`dop251/goja`) so agents inspect composed Markdown blueprints, raise/answer clarification questions, manage SQLite snapshots, and mutate projects, goals, DAG dependencies, external tracker IDs (`externalId`), and exclusive `ClaimLease` locks inside **one atomic ACID transaction**.

---

## Installation

### Option A — Local CLI Binary (Recommended for Solo / Local-First)

Install the single static `flowsk` binary (`CGO_ENABLED=0`) on macOS, Linux, or Windows:

```sh
# 1. Single-command binary install from GitHub Releases (macOS/Linux; verifies SHA-256)
curl -fsSL https://raw.githubusercontent.com/mindmain/flowsk/main/scripts/install.sh | sh

# Optional: pin a release version or target directory
# curl -fsSL https://raw.githubusercontent.com/mindmain/flowsk/main/scripts/install.sh | FLOWSK_VERSION=v1.0.0 FLOWSK_INSTALL_DIR=/usr/local/bin sh

# 2. OR install via Go toolchain (requires Go 1.26+, works even before the first GitHub Release tag)
go install github.com/mindmain/flowsk/cmd/flowsk@latest

# 3. OR build & install from a local clone using Task
git clone https://github.com/mindmain/flowsk.git && cd flowsk
task install   # installs into GOBIN / GOPATH/bin (or 'task build' -> ./bin/flowsk)

# 4. OR download a prebuilt archive manually from GitHub Releases (linux/darwin/windows x amd64/arm64)
```

> **Note:** Prebuilt GitHub Release archives (for `scripts/install.sh`) and `ghcr.io/mindmain/flowsk` container tags are published automatically when a `v*` release tag is pushed. Before the first tagged release, install from source with `go install` or `task install`.

Then register the 3 embedded AI operational skills (`flowsk-plan`, `flowsk-dev`, `flowsk-review`) and the `flowsk` stdio MCP server (defaults to Universal `~/.agents`):

```sh
# Installs embedded AI skills + stdio MCP configuration (separate from Docker provisioning below)
flowsk install
```

### Option B — Automated Docker Provisioning (`ghcr.io/mindmain/flowsk`) or Local Compose

Once the `flowsk` CLI binary is installed, `flowsk docker install` handles full automated Docker setup in one command: it discovers the latest `ghcr.io/mindmain/flowsk` image tag, writes a hardened `docker-compose.yml` + `.env` under `~/.flowsk/docker/<profile>/`, pulls and boots the container stack, waits for `/healthz`, captures `instance_id`, and registers the `docker` profile in `~/.flowsk/config.yaml`:

```sh
# Inspect published GHCR image tags & verify container status
flowsk docker images

# Provision an isolated SQLite container (http://127.0.0.1:8080, profile "docker")
flowsk docker install

# Or provision a Docker Compose stack backed by PostgreSQL 17 and switch CLI default to it
flowsk docker install docker --db-driver postgres --port 8080 --use

# Optionally register the 3 embedded AI skills + MCP server for your AI agents
flowsk install

# Manage lifecycle (start | stop | remove) or upgrade container image later
flowsk docker status
flowsk update --docker docker
```

Or run directly from a local source checkout with Docker Compose (`Dockerfile`, `docker-compose.yml`, optional `FLOWSK_IMAGE=ghcr.io/mindmain/flowsk:latest`):

```sh
git clone https://github.com/mindmain/flowsk.git && cd flowsk
cp .env.example .env   # set FLOWSK_AUTH_TOKEN when exposing beyond localhost

# Standalone SQLite WAL persisted in the 'flowsk_data' volume (/data/flowsk)
docker compose up -d --build

# OR PostgreSQL 17 profile for multi-node / team deployments
FLOWSK_DB_DRIVER=postgres \
FLOWSK_DB_DSN="postgres://flowsk:flowsk@postgres:5432/flowsk?sslmode=disable" \
docker compose --profile postgres up -d --build
```

Verify container readiness via `GET /healthz` (`http://localhost:8080/healthz`) and access the Web UI at `http://localhost:8080`.

---

## Quickstart

```sh
# Bind the current Git repository/worktree to a logical project in ~/.flowsk
flowsk init CORE --name "Core Platform"

# Inspect status, watch the live TTY board (SIGWINCH + lease countdowns), or open the Web UI (http://127.0.0.1:1616)
flowsk status
flowsk board --watch
flowsk ui

# Compose full Goal or Project Markdown blueprints (charter, criteria, DAG, task .md specs, and questions)
flowsk goal bundle <goal-slug>
flowsk project bundle

# Create, verify, and restore online SQLite WAL snapshots (~/.flowsk/snapshots)
flowsk db snapshot create --label pre-release
flowsk db snapshot list

# Verify ~/.flowsk storage, DB migrations, instance_id, orphan .md hygiene, MCP config, and skill SHA-256 hashes
flowsk doctor

# Check or apply self-updates (`--check`, `--only-skill` offline skill sync, `--docker <profile>`)
flowsk update --check
flowsk update
```

---

## Embedded Real-Time Web UI (`flowsk ui` / `flowsk serve --ui`)

- **Real-Time SSE Board & Grid**: Drag-and-drop Kanban/Grid synchronized over `GET /api/events` (relaying in-process RPCs as well as cross-process CLI and `stdio` MCP SQLite WAL commits), with optional `HttpOnly; SameSite=Strict` cookie session unlock (`/api/ui-auth`) when `FLOWSK_AUTH_TOKEN` is set.
- **Topbar Instance Profile Switcher & Release Update Pill**: In loopback `flowsk ui`, the Topbar `Instance` selector (`/api/ui-profiles`, `/api/ui-profiles/select`) lets you switch live between `local`, `docker`, and `remote` profiles registered in `~/.flowsk/config.yaml` with server-side Bearer injection and clean SSE reconnection (inside Docker/headless `flowsk serve --ui`, it renders as a read-only instance badge and strictly rejects switching with `403`). Every UI server also checks GitHub Releases on startup and hourly (`GET /api/ui-update`) and surfaces a dismissible Topbar update pill with exact CLI/Docker upgrade commands.
- **Live Agent Signal Glow & Pulsing Open Questions**: Tracks nullable `last_signal_at` across agent/CLI/MCP interactions and highlights active `Todo` / `In Progress` / `In Review` tasks with a 10-minute pulsing green glow (`is:glowing` filter), extinguishing immediately when tasks move to `Backlog`, `Blocked`, `Done`, `Canceled`, or `Archived`. Unresolved (`open` / `submitted`) questions trigger a pulsing amber/yellow glow across Goals, Objectives Strip, Kanban cards, Task Grid rows, Task Drawer, and Sidebar (`is:questions` filter), propagating co-dependent questions across active `BLOCKS`/`BLOCKED_BY`, parent/subtask, and 1-hop `RELATES_TO`/`DUPLICATES` links with explicit clickable Task and Goal references.
- **Goals & Roadmap + Clarification Questions Inbox**: Dedicated **Goals & Roadmap** view (`achieved`/`dropped` closed phases hidden by default across the board/strip/selectors) and **Questions** inbox (`QuestionService`, Sidebar badge, `New Question` modal, and contextual `TaskDrawer` Questions tab).
- **Zero-XSS Markdown Viewer**: Built-in **Preview / Edit Raw** GFM Markdown renderer for task `.md` specs, project charters, and question answers.

---

## MCP Server & Cloudflare Code Mode Examples

### 1. Register the MCP Server & Operational Skills

Run `flowsk install` to interactively install the embedded 3-skill workflow catalog (`flowsk-plan`, `flowsk-dev`, `flowsk-review`, automatically migrating away legacy single `flowsk` installs) and register the `flowsk` MCP server — defaulting to Universal `~/.agents` (`~/.agents/skills/flowsk-{plan,dev,review}/SKILL.md` and `~/.agents/mcp.json`) while supporting Claude, Codex, Gemini CLI, Cursor, and Antigravity (`~/.gemini/config/` plus isolated T3 Code Antigravity profile sync). Or run `flowsk mcp guide` to print copy-paste snippets:

```json
{
  "mcpServers": {
    "flowsk": {
      "command": "flowsk",
      "args": ["mcp", "serve", "--transport", "stdio", "--workspace", "default", "--actor", "ai-agent"]
    }
  }
}
```

Flowsk exposes **four token-frugal MCP tools** and one read-only Markdown specification resource (`flowsk://language/guide`):

| MCP Tool | Purpose |
| :--- | :--- |
| `flowsk_digest` | Low-token snapshot of task counts, active goals, `open_questions`, live peer leases, ready queue, and blockers |
| `flowsk_search` | GitHub/Linear-style + FTS5/BM25 search across tasks (`ext:`, `is:md`), goals, or `flowsk.*` JS SDK signatures (`scope: "sdk"`) |
| `flowsk_execute` | Evaluates ES6 JavaScript against the global `flowsk` SDK (`tasks`, `goals`, `projects`, `questions`, `integrations`, `snapshots`) in **one outer ACID transaction** |
| `flowsk_language_guide` | Returns the TypeScript `.d.ts` SDK declaration and runnable JavaScript recipes on demand |

### 2. Poll State & Search (`flowsk_digest` & `flowsk_search`)

```json
// Tool: flowsk_digest
{
  "project_id": "CORE",
  "include_blocked": true,
  "limit": 20
}
```

```json
// Tool: flowsk_search — filter unclaimed ready tasks, external IDs, or FTS5-ranked keywords
{
  "project_id": "CORE",
  "query": "state:ready is:unclaimed #backend webhook",
  "scope": "tasks"
}
```

```json
// Tool: flowsk_search — progressive SDK discovery for JavaScript methods
{
  "query": "snapshots",
  "scope": "sdk"
}
```

### 3. Atomic Multi-Step JavaScript Execution (`flowsk_execute`)

All `flowsk.*` calls inside `flowsk_execute` (or `flowsk code -e '...'` in the CLI) run inside a single database transaction — if any statement throws or violates a domain invariant, every prior write rolls back automatically (`dry_run: true` simulates without committing):

```js
// Example A — Plan a goal with task .md specs, DAG blockers, and clarification questions:
const goal = flowsk.goals.create({
  title: "Ship Webhook Security v1",
  slug: "webhook-security-v1",
  priority: "urgent",
  targetDate: "2026-12-31"
});

const t1 = flowsk.tasks.create({
  title: "Implement HMAC-SHA256 signature middleware",
  objective: goal.slug,
  priority: "urgent",
  tags: ["security", "api"],
  markdown: "# HMAC Middleware\n\n## Acceptance\n- Constant-time signature verification"
});

const t2 = flowsk.tasks.create({
  title: "Add replay-window integration tests",
  objective: goal.slug,
  priority: "high",
  dependsOn: [t1.key],
  tags: ["security", "test"]
});

flowsk.questions.ask({
  title: "Confirm replay timestamp skew window",
  objective: goal.slug,
  task: t1.key,
  priority: "high"
});

return flowsk.goals.bundle(goal.slug).markdown;
```

```js
// Example B — Sync an external tracker ticket (ClickUp / Linear / Jira / GitHub) via project-unique externalId:
const parent = flowsk.tasks.upsertExternal({
  externalId: "CU-869abc",
  title: "Audit multi-tenant query isolation",
  priority: "high",
  tags: ["db", "security"]
});

flowsk.tasks.comment(parent.key, "All SQLC queries verified with workspace_id guards", "progress");
flowsk.tasks.done(parent.key, "Verified with task verify");

// Atomically snapshot SQLite (zero host path exposure) and claim the next unblocked ready task:
const snap = flowsk.snapshots.create("post-audit");
const next = flowsk.tasks.next({ claim: true, ttlSeconds: 1800 });
return { snapshotId: snap.id, nextTask: next };
```

---

## Shared Network Server, Docker & Coexisting with Local CLI (`Dockerfile`, `docker-compose.yml`)

Flowsk ships a hardened 3-stage non-root [Dockerfile](./Dockerfile) (with [.dockerignore](./.dockerignore)) and [docker-compose.yml](./docker-compose.yml) exposing `/healthz`, ConnectRPC, SSE (`/api/events`), and the embedded Angular Web UI on `:8080`. Set `FLOWSK_AUTH_TOKEN` in `.env` when exposing Flowsk beyond trusted localhost networks (enforced across ConnectRPC, HTTP MCP, SSE, and `/api/ui-auth`).

### How Flowsk Distinguishes Local CLI vs Docker / Remote Instances

If you have **both** the local CLI installed on your machine (`~/.flowsk/flowsk.db`, `flowsk ui` on `:1616`) **and** Docker/remote servers running (`:8080`), each instance generates its own permanent immutable `instance_id` (`instance_metadata`) and remains completely independent.

`~/.flowsk/config.yaml` natively supports multiple named profiles (`local`, `docker`, `remote`) with full backward compatibility for flat top-level keys. Every `flowsk` invocation resolves its target backend in strict precedence order:

1. **Explicit CLI flags** (`--db-path`, `--server-url`, `--profile`)
2. **`FLOWSK_*` environment variables** (`FLOWSK_PROFILE`, `FLOWSK_SERVER_URL`, `FLOWSK_AUTH_TOKEN`, ...)
3. **Selected profile in `~/.flowsk/config.yaml`** (`--profile` / `FLOWSK_PROFILE` / `active-profile`)
4. **Top-level legacy YAML keys** (`server-url`, `db-path`, etc.)
5. **Built-in Local Embedded defaults** (`~/.flowsk/flowsk.db`, zero daemon needed)

Manage profiles and verify active instance identity at any time:

```sh
flowsk config list                        # list all profiles and active indicator
flowsk config add office --remote http://office.internal:8080 --auth-token "$TOK"
flowsk config use docker                  # switch default CLI profile (or 'flowsk --profile local status')
flowsk config show                        # prints resolved mode, profile, live instance_id, and endpoint
flowsk doctor                             # validates local SQLite or remote ConnectRPC endpoint + instance_id
```

### Peer-to-Peer Snapshot Sync (`flowsk sync`) & Updates (`flowsk update`)

Because local SQLite (`~/.flowsk/flowsk.db`), Docker containers, and remote team servers are isolated instances, Flowsk provides explicit, one-shot peer synchronization comparing canonical cross-dialect SHA-256 fingerprints across SQLite and PostgreSQL:

```sh
flowsk sync status --from local --to docker   # compare canonical SHA-256 fingerprints (IDENTICAL | DRIFTED)
flowsk sync diff   --from local --to docker   # preview entity & .md doc creates/updates/deletes
flowsk sync import --from local --to docker   # atomic mirror across all 12 core tables + mdstore .md files
```

- **Local state preserved**: `sync import` automatically creates a `pre-sync` backup snapshot on existing SQLite targets and never overwrites `instance_id`, `audit_logs`, `dsl_execution_batches`, `~/.flowsk/local_paths.json`, or `~/.flowsk/config.yaml`. Pass `--workspace <slug>` to mirror one workspace without touching other tenants.
- **Updates (`flowsk update`)**: Bare `flowsk update` downloads the latest GitHub Release archive, verifies its SHA-256 checksum, atomically replaces the `flowsk` binary, and re-execs `flowsk update --only-skill` to refresh installed provider skills offline; `flowsk update --check` performs a read-only check, and `flowsk update --docker [profile]` upgrades managed Docker stacks.
- **MCP servers & private bindings**: By default `flowsk install` registers local stdio MCP targeting `~/.flowsk/flowsk.db` (pass `--profile <name>` or `--server-url` / `FLOWSK_SERVER_URL` to target Docker/remote), while `~/.flowsk/local_paths.json` stays 100% client-local in every mode. To snapshot SQLite inside a container volume manually:

```sh
docker compose exec flowsk flowsk db snapshot create --label pre-upgrade
```

---

## Git Branch-Scoped Views & Worktree Isolation

When working in Git feature branches or linked worktrees, Flowsk automatically scopes Goals, Tasks, and Questions to your active logical branch name (`git_branch`) — without storing any host filesystem paths:

- **Base Branches Show All**: On `main`, `master`, `dev`, `develop`, detached `HEAD`, or unassigned directories, Flowsk shows every item in the project and creates new items with `git_branch = ""` (unassigned).
- **Feature Branches Isolate by Default**: On any other branch (e.g. `feat/payments`), CLI commands, MCP tools (including live stdio CWD detection), Code Mode scripts (`flowsk.branch()`), and the embedded Web UI (when launched from that worktree via `/api/ui-config` `gitBranch`) automatically filter to `feat/payments` and auto-tag newly created items with `feat/payments`.
- **N:1 Goals & Inheritance**: Multiple Goals may share one branch (never 1:1). Unassigned Goals stay hidden on feature branches until assigned. Tasks inherit their parent Goal's branch unless explicitly overridden; Questions match when tagged with the branch or linked to a Goal/Task resolving to that branch.
- **Escape Hatches & Unassigned Items**: Pass `--all-branches` (CLI) / `all_branches: true` (MCP) / `{ allBranches: true }` (Code Mode) / `branch:all` or `branch:*` (search) to inspect everything across the project. Use `branch:none` or `is:unbranched` to view unassigned items, `--no-branch` to create an unassigned item while on a feature branch, and `--clear-branch` on updates to unassign an item. Point lookups (`get`, `goals.bundle(slug)`) and Search-Before-Ask question deduplication always span the full project.

```sh
# Inspect only items on the current feature worktree branch (automatic)
flowsk board
flowsk task list
flowsk search "auth"

# Override branch scope or inspect everything across the project
flowsk board --all-branches
flowsk task list --branch feat/payments
flowsk search "branch:none"
flowsk task create --title "Shared chore" --no-branch
flowsk task update CORE-12 --clear-branch
```

---

## External Tracker Integrations & Support Status

Flowsk separates human project-management trackers from agent-owned engineering execution: imported tickets retain their upstream link (`externalId`, `externalProvider`, `externalUrl`, `externalStatus`) without overwriting local Flowsk descriptions or extended `.md` specifications edited by your agents.

| Provider | Status | Capabilities & Notes |
| :--- | :--- | :--- |
| **ClickUp (API v2)** | **Supported** | Write-only Personal API Token (`pk_...`, Workspace Member compatible — zero admin/OAuth setup needed), 1-way initial import preserving local agent descriptions & `.md` specs, SHA-256 `external_content_hash` upstream drift detection, optional 2-way workflow status push (`two_way_status` vs `pull_only`), manual/dry-run sync + optional `>=60s` background poller, Web UI **Settings -> Integrations -> ClickUp**, `flowsk integration clickup` CLI, and `flowsk.integrations.{status,sync}` Code Mode SDK |
| **Linear** | **Planned** | Provider-agnostic `internal/domain/tracker` contracts ready; manual `externalId` / `flowsk.tasks.upsertExternal` linking (`ext:<id>`) supported today |
| **GitHub Issues** | **Planned** | Provider-agnostic `internal/domain/tracker` contracts ready; manual `externalId` / `flowsk.tasks.upsertExternal` linking (`ext:<id>`) supported today |
| **Jira** | **Planned** | Provider-agnostic `internal/domain/tracker` contracts ready; manual `externalId` / `flowsk.tasks.upsertExternal` linking (`ext:<id>`) supported today |

### Web UI Workflow (**Settings -> Integrations -> ClickUp**)

1. Open **Settings → ClickUp** from the Web UI sidebar (`flowsk ui` or `flowsk serve --ui`), generate a Personal API Token (`pk_...`) from **ClickUp → Personal Avatar (top-right) → Settings → Apps → API Token** *(not the Workspace menu on the top-left, which is for OAuth apps)*, set an optional polling interval (`0` = manual only, or `>= 60` seconds), and click **Create Connection** / **Test Connection**.
2. Click **Discover Lists** to browse ClickUp **Workspaces / Spaces / Folders / Lists** — Guest or limited-access accounts automatically surface shared Folders and Lists under **`Shared with me`** (`GET /v2/team/{team_id}/shared`). Select a Sprint Folder and keep **`All Lists & Sprints in Folder (Auto-track)`** selected to automatically discover current and future Sprints/Lists inside that folder (with **`Auto-archive tasks when archived on ClickUp`** enabled by default so archived Sprint lists and archived tasks auto-archive in Flowsk without touching local-only or leased tasks). If needed, pick a single List or use the manual **ClickUp List ID or URL** input (pasting `/v/li/<id>` or `/6-<id>-...` extracts the List ID automatically). Bind each Flowsk project with `Pull Only` or `Two-Way Status`, optional `--mine` / `include closed` filters, and custom pull/push status mapping.
3. Run **Dry Run** or **Sync Now** directly from Settings — open Kanban/Grid boards refresh live via SSE, cards link safely to ClickUp (`https://app.clickup.com/...`), and any upstream title/description change surfaces an **Upstream Drifted -> Acknowledge** banner inside `TaskDrawer` without clobbering local agent specs.

### Headless CLI (`flowsk integration clickup`)

```sh
# 1. Save ClickUp Personal API Token via stdin (never echoed back or logged)
printf '%s' "$CLICKUP_TOKEN" | flowsk integration clickup configure --token-stdin --poll-interval 5m

# 2. Verify credentials and inspect accessible ClickUp lists & statuses
flowsk integration clickup test
flowsk integration clickup discover

# 3. Bind a Flowsk project to a ClickUp List (optional 2-way status push)
flowsk integration clickup bind --project CORE --list 90123456 --direction two_way_status \
  --status-map "in dev=in_progress,push:done=complete"

# 4. Inspect redacted status and run a dry-run or live sync
flowsk integration clickup status
flowsk integration clickup sync --project CORE --dry-run
flowsk integration clickup sync --project CORE
```

- **Strict Credential Hygiene**: Personal API Tokens are strictly write-only (`has_api_token` + masked `api_token_hint` only over RPC/CLI/Code Mode), never stored in browser `localStorage`, never written to `audit_logs`, and never copied between instances by `flowsk sync import` (which mirrors task `externalId` / `externalProvider` / `externalUrl` / `externalStatus` metadata cleanly while excluding `tracker_connections` and `tracker_project_bindings`).

---

## Per-Project Outbound Webhooks & Plan Completion

Flowsk supports per-project outbound HTTP POST webhooks configured inside **Settings -> Webhooks** (modular `ClickUp` | `Webhooks` tabs in the Web UI) or via `flowsk webhook` (aliases: `webhooks`, `wh`).

- **Visible Shared Project Security Token**: Because Flowsk is an internal tool, each project has one shared `signing_token` (`flw_whsec_...`) displayed visibly in **Settings -> Webhooks** and `flowsk webhook token`, copyable in one click, and rotatable via **Regenerate Token** / `flowsk webhook token-rotate`.
- **Outbound HTTP Headers**: Every delivery sends `POST <target_url>` with `Content-Type: application/json`, `X-Flowsk-Token: <project_signing_token>`, `X-Flowsk-Signature-256: sha256=<hmac_sha256_hex>`, `X-Flowsk-Event`, `X-Flowsk-Delivery`, `X-Flowsk-Timestamp`, and `X-Flowsk-Project`.
- **Key Automation Events**:
  - `plan.completed` — emitted by **Mark Plan Ready** in **Goals & Roadmap**, `flowsk goal plan-complete <goal>`, `flowsk.goals.markPlanCompleted(slug)` in Code Mode, and `draft -> active` transitions (also pairs with `goal.achieved`).
  - `question.all_answered` — emitted when answering/resolving a question drops the project's unresolved (`open` + `submitted`) count from `> 0` to `0`.
  - `objective.questions_resolved` — emitted when a Goal/Objective's unresolved questions (direct or linked via tasks) drop to `0`.
  - `question.created`, `question.answered`, `question.external_reply_received`, `task.*`, `goal.*`, `project.*`, and wildcard `*` (all application events).
- **Transactional Outbox & Agent Code Mode CRUD**: Events are enqueued atomically inside the domain transaction via `tx.TxCommitHook`, retried with backoff on network/5xx/408/429 failures, inspectable and manually retryable in Settings or CLI. Webhook configuration and delivery tables are excluded from `flowsk sync`, and Code Mode `flowsk.webhooks.{events,config,list,get,create,update,delete,deliveries}` allows AI agents to create/manage webhooks and read the project's visible `signingToken` atomically (rolling back cleanly under `dryRun: true`) without issuing outbound HTTP requests from the sandbox.

```sh
# Inspect or rotate the active project's visible webhook token
flowsk webhook token
flowsk webhook token-rotate

# List available event triggers and register a webhook subscription
flowsk webhook events
flowsk webhook create --name "Automation" --url "https://n8n.internal/webhook/flowsk" \
  --events "plan.completed,question.all_answered,objective.questions_resolved"

# Test, inspect recent deliveries, retry failures, and trigger plan completion
flowsk webhook test <webhook-id>
flowsk webhook deliveries --limit 25
flowsk webhook retry <delivery-id>
flowsk goal plan-complete <goal-slug> --note "Plan approved and ready for execution"
```

---

## Developer Workflow, CI & Releases (`Taskfile.yml`, GoReleaser v2)

| Command | Description |
| :--- | :--- |
| `task proto:lint` | Lint Protobuf v3 schemas and mandatory English comments (`buf lint`) |
| `task proto:breaking` | Check Protobuf backward compatibility (`buf breaking`) |
| `task proto:gen` | Regenerate Go Protobuf & ConnectRPC stubs (`gen/go/`) |
| `task sqlc:compile` | Validate SQLite and PostgreSQL queries against Goose schemas |
| `task sqlc:gen` | Regenerate dual-engine SQLC packages (`internal/adapter/db/*/sqlcgen`) |
| `task ui:build` | Compile Angular 21 + Tailwind CSS v4 SPA into `internal/adapter/webui/dist/` |
| `task build` | Compile Web UI assets and static `bin/flowsk` binary (`CGO_ENABLED=0`) |
| `task install` | Compile Web UI assets and install `flowsk` into `GOBIN` / `GOPATH/bin` |
| `task test` | Run race-enabled Go test suite (`go test -race -count=1 ./...`) |
| `task test:e2e:postgres` | Run isolated Docker Compose E2E suite against PostgreSQL 17 (`scripts/e2e-postgres.sh`) |
| `task lint` | Run `golangci-lint` across all packages |
| `task vuln` | Run `govulncheck` vulnerability scan |
| `task verify` | Execute full pre-commit verification pipeline |

- **Continuous Integration & Multi-Arch Releases**: [.github/workflows/ci.yml](./.github/workflows/ci.yml) runs `task verify`, static cross-compilation across `linux`/`darwin`/`windows` (`amd64` + `arm64`), and the live PostgreSQL 17 Docker Compose E2E suite (`scripts/e2e-postgres.sh`); tagging `v*` triggers [.github/workflows/release.yml](./.github/workflows/release.yml) with [.goreleaser.yaml](./.goreleaser.yaml) to publish static binary archives, SHA-256 checksums, and multi-arch `linux/amd64` + `linux/arm64` Docker images to `ghcr.io/mindmain/flowsk`.

---

## Stack & Governance Catalog

- [STACK.md](./STACK.md) — Canonical technology, protocol, domain, adapter, and tooling directory map.
- [AGENTS.md](./AGENTS.md) — Root repository architecture rules, `~/.flowsk` local/network dual mode, English commenting mandate, Flowsk MCP task lifecycle, and executive orders.
- [proto/AGENTS.md](./proto/AGENTS.md) — Protobuf v3, `protovalidate`, mandatory English docstrings, and Buf Connect contract rules.
- [db/AGENTS.md](./db/AGENTS.md) — Goose reversible migrations, English SQL comments, and dual-engine SQLC query rules.
- [internal/AGENTS.md](./internal/AGENTS.md) — Strict 3-layer internal package boundaries, English comment mandate, and dependency direction.
- [internal/domain/AGENTS.md](./internal/domain/AGENTS.md) — Pure domain models, outbound `ToProto()` mappers, `tx`, and `authctx` invariants.
- [internal/language/AGENTS.md](./internal/language/AGENTS.md) — GitHub/Linear search query parser and Cloudflare Code Mode JS SDK catalog/guide invariants.
- [internal/adapter/AGENTS.md](./internal/adapter/AGENTS.md) — SQLite (WAL + FTS5/BM25) / PostgreSQL (GIN), `goja` Code Mode sandbox, `mdstore`, `webui`, `volume`, client-only `localpath`, `formatter`, RPC `client`, `registry`, `dockerctl`, `updatecheck`, `selfupdate`, `clickup`, and `webhookhttp` adapters.
- [internal/transport/AGENTS.md](./internal/transport/AGENTS.md) — ConnectRPC handlers (`workspace`..`webhook`)/interceptors/SSE and Cloudflare Code Mode MCP (`stdio`/`http`) server boundaries.
- [internal/cli/AGENTS.md](./internal/cli/AGENTS.md) — Cobra + Viper + Charm TUI dual-mode CLI tree, profile management (`config`), `docker`, `sync`, `integration`, `update`, `status`/`board --watch`/`search`/`code`/`question`/`db snapshot`, and client-local path bindings.
