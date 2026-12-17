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
# 1. Install via Go toolchain (requires Go 1.26+)
go install github.com/mindmain/flowsk/cmd/flowsk@latest

# OR build & install from a local clone using Task
git clone https://github.com/mindmain/flowsk.git && cd flowsk
task install   # installs into GOBIN / GOPATH/bin (or 'task build' -> ./bin/flowsk)

# OR download a prebuilt archive from GitHub Releases (linux/darwin/windows x amd64/arm64)
```

Then register the 3 embedded AI operational skills (`flowsk-plan`, `flowsk-dev`, `flowsk-review`) and the `flowsk` stdio MCP server (defaults to Universal `~/.agents`):

```sh
flowsk install
```

### Option B — Docker / Docker Compose (Shared Server or Team Deployment)

Run Flowsk as a hardened non-root container serving ConnectRPC, SSE (`/api/events`), and the embedded Web UI on `:8080`:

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

# Verify ~/.flowsk storage, DB migrations, orphan .md hygiene, MCP config, and skill SHA-256 hashes
flowsk doctor
flowsk update
```

---

## Embedded Real-Time Web UI (`flowsk ui` / `flowsk serve --ui`)

- **Real-Time SSE Board & Grid**: Drag-and-drop Kanban/Grid synchronized over `GET /api/events` (relaying in-process RPCs as well as cross-process CLI and `stdio` MCP SQLite WAL commits), with optional `HttpOnly; SameSite=Strict` cookie session unlock (`/api/ui-auth`) when `FLOWSK_AUTH_TOKEN` is set.
- **Live Agent Signal Glow**: Tracks nullable `last_signal_at` across agent/CLI/MCP interactions and highlights active `Todo` / `In Progress` / `In Review` tasks with a 10-minute pulsing green glow (`is:glowing` filter), extinguishing immediately when tasks move to `Backlog`, `Blocked`, `Done`, `Canceled`, or `Archived`.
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
| `flowsk_execute` | Evaluates ES6 JavaScript against the global `flowsk` SDK (`tasks`, `goals`, `projects`, `questions`, `snapshots`) in **one outer ACID transaction** |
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

### How Flowsk Distinguishes Local CLI vs Docker / Remote Server

If you have **both** the local CLI installed on your machine (`~/.flowsk/flowsk.db`, `flowsk ui` on `:1616`) **and** a Docker/remote server running (`:8080`), they remain **two completely independent stores**. Flowsk never auto-discovers ports or merges local and containerized databases automatically.

Every `flowsk` CLI and `flowsk mcp serve` invocation decides which backend to target using **`server-url`** in strict precedence order:

1. **`--server-url` CLI flag** (highest precedence — pass `--server-url ""` to force Local Mode for a single command)
2. **`FLOWSK_SERVER_URL` environment variable**
3. **`server-url:` in `~/.flowsk/config.yaml`** (or `--config <path>` / `FLOWSK_CONFIG`)
4. **Empty (default)** → **Local Embedded Mode** (`~/.flowsk/flowsk.db`, zero daemon needed)

You can check which mode and backend are active at any time with:

```sh
flowsk config show   # prints Mode: local | remote, DBPath, and ServerURL
flowsk doctor        # verifies the resolved local DB or remote ConnectRPC endpoint
```

### Practical Patterns When Using Both Together

```sh
# 1. Default stays local (~/.flowsk/flowsk.db), opt into Docker per command:
flowsk status
FLOWSK_SERVER_URL="http://127.0.0.1:8080" flowsk status

# 2. Or set server-url in ~/.flowsk/config.yaml for Docker, and override to local when needed:
flowsk --server-url "" status

# 3. Or keep separate client config files (e.g. ~/.flowsk/docker.yaml with server-url: "http://127.0.0.1:8080"):
flowsk --config ~/.flowsk/docker.yaml status
```

- **MCP servers**: By default `flowsk install` registers local stdio MCP (targeting `~/.flowsk/flowsk.db`). To point an AI client at your Docker container instead, add `"--server-url", "http://127.0.0.1:8080"` to `args` (or set `FLOWSK_SERVER_URL` / `FLOWSK_AUTH_TOKEN` in the MCP server `env` block).
- **Host repository bindings stay private**: `~/.flowsk/local_paths.json` is strictly client-local in both modes—your working directory still resolves the logical project key locally without ever sending host paths to Docker.
- **Database admin & snapshots**: `flowsk db migrate|ping|snapshot` operates on local DB files directly; to snapshot or migrate SQLite inside the Docker volume, run inside the container:

```sh
docker compose exec flowsk flowsk db snapshot create --label pre-upgrade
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

- **Continuous Integration & Multi-Arch Releases**: [.github/workflows/ci.yml](./.github/workflows/ci.yml) runs `task verify`, static cross-compilation across `linux`/`darwin`/`windows` (`amd64` + `arm64`), and the live PostgreSQL 17 Docker Compose E2E suite (`scripts/e2e-postgres.sh`); tagging `v*` triggers [.github/workflows/release.yml](./.github/workflows/release.yml) with [.goreleaser.yaml](./.goreleaser.yaml) to publish static archives and SHA-256 checksums.

---

## Stack & Governance Catalog

- [STACK.md](./STACK.md) — Canonical technology, protocol, domain, adapter, and tooling directory map.
- [AGENTS.md](./AGENTS.md) — Root repository architecture rules, `~/.flowsk` local/network dual mode, English commenting mandate, Flowsk MCP task lifecycle, and executive orders.
- [proto/AGENTS.md](./proto/AGENTS.md) — Protobuf v3, `protovalidate`, mandatory English docstrings, and Buf Connect contract rules.
- [db/AGENTS.md](./db/AGENTS.md) — Goose reversible migrations, English SQL comments, and dual-engine SQLC query rules.
- [internal/AGENTS.md](./internal/AGENTS.md) — Strict 3-layer internal package boundaries, English comment mandate, and dependency direction.
- [internal/domain/AGENTS.md](./internal/domain/AGENTS.md) — Pure domain models, outbound `ToProto()` mappers, `tx`, and `authctx` invariants.
- [internal/language/AGENTS.md](./internal/language/AGENTS.md) — GitHub/Linear search query parser and Cloudflare Code Mode JS SDK catalog/guide invariants.
- [internal/adapter/AGENTS.md](./internal/adapter/AGENTS.md) — SQLite (WAL + FTS5/BM25) / PostgreSQL (GIN), `goja` Code Mode sandbox, `mdstore`, `webui`, `volume` (cross-platform advisory locks + snapshot verify/restore), client-only `localpath`, `formatter`, and RPC `client` adapters.
- [internal/transport/AGENTS.md](./internal/transport/AGENTS.md) — ConnectRPC handlers/interceptors/SSE and Cloudflare Code Mode MCP (`stdio`/`http`) server boundaries.
- [internal/cli/AGENTS.md](./internal/cli/AGENTS.md) — Cobra + Viper + Charm TUI dual-mode CLI tree, `status`/`board --watch`/`search`/`code`/`question`/`db snapshot`, and client-local path bindings.
