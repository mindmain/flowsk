# Flowsk Technology Stack & Directory Map (`STACK.md`)

Single source of truth mapping every language, execution topology, upper transport protocol, pure core domain package, external dependency adapter, contract generator, and verification tool in `module github.com/mindmain/flowsk`.

## 1. Runtime, Usage Modes & Entrypoint

| Component | Technology / Package | Exact Path |
| :--- | :--- | :--- |
| Language & Module | Go `1.26.0` (`toolchain go1.26.12`, `GOTOOLCHAIN=go1.26.12`, `CGO_ENABLED=0` static pure-Go build) | `go.mod`, `Taskfile.yml` |
| Unified Binary Entrypoint | `flowsk` CLI (local embedded `~/.flowsk/flowsk.db` default + multi-profile remote ConnectRPC client), `flowsk install` & `flowsk uninstall` (Lip Gloss + Bubble Tea 3-stage Skill + MCP wizard defaulting to Universal `~/.agents`), `flowsk doctor`, `flowsk update` (`--check`, offline `--only-skill`, `--docker`), `flowsk docker` (`images`, `install`, `status`, `start`, `stop`, `remove`), `flowsk sync` (`status`, `diff`, `import`), `flowsk ui` / `flowsk web` (embedded Angular SPA on `127.0.0.1:1616` default + `/api/ui-auth` HMAC session cookie + loopback `/api/ui-profiles` dynamic switcher + `/api/ui-update`), `flowsk serve` (`--ui`), `flowsk mcp serve` (Cloudflare Code Mode MCP) | `cmd/flowsk/main.go`, `internal/app/`, `internal/app/{sync,ui_profiles}.go`, `internal/version/` |
| Embedded Minimalist Web UI | Angular `21.1.x` (standalone `OnPush` + strict templates, `inlineCritical: false` for strict `script-src 'self'` CSP) + Tailwind CSS `v4.1` (`@tailwindcss/postcss`, `@custom-variant dark`) + `@ngrx/signals` (`21.0.x` SignalStore) + `@angular/cdk/drag-drop` (`21.1.x`) + TypeScript `~5.9.2`, real-time SSE `EventSource` stream (`FlowskStreamService`), Topbar `Instance` profile switcher / read-only instance badge + dismissible update pill & upgrade command popover (`/api/ui-update`), 10m pulsing green agent-signal glow on active tasks (`Todo`/`In Progress`/`In Review`), zero-XSS GFM Markdown renderer (`MarkdownViewerComponent` with `Preview` / `Edit Raw` toggle for task `.md` specs, project `.md` charters, and question answers), structured **Goals & Roadmap** view (`GoalsViewComponent`) with closed (`achieved`/`dropped`) phases hidden by default across board/strip/selectors, and dedicated **Questions** inbox (`QuestionsViewComponent`, `QuestionCardComponent`, Sidebar badge, `New Question` dialog, `TaskDrawer` Questions tab), built via `pnpm@12.21.0` into tracked `embed.FS` | `web/`, `internal/adapter/webui/dist/` |
| Embedded AI Agent Skills (`flowsk-plan` + `flowsk-dev` + `flowsk-review`) & MCP Installer | `//go:embed embed/flowsk-{plan,dev,review}/SKILL.md` extensible `Catalog()` + SHA-256 catalog digest, legacy `flowsk/SKILL.md` migration cleanup, absolute executable path resolution (`ResolveMCPCommand`), & non-destructive JSON/TOML Skill + MCP install/uninstall (`agents` `~/.agents/mcp.json`, `claude`, `codex`, `antigravity` `~/.gemini/config/{skills,mcp_config.json}` + isolated T3 Code `~/.t3/userdata/providers/antigravity/*/config/mcp_config.json` secondary sync & drift check with legacy `~/.gemini/antigravity` cleanup, `gemini`, `cursor`) | `internal/skill/`, `internal/skill/embed/flowsk-{plan,dev,review}/SKILL.md` |
| Typed Runtime Configuration & Multi-Profile Registry | `github.com/spf13/viper` (`v1.21.0`) + `go.yaml.in/yaml/v3` multi-profile store (`ProfileStore`, `ProfileConfig`, `DockerProfileMeta` for `local`/`docker`/`remote` profiles with legacy flat key fallback, `0700`/`0600` atomic writes, `FLOWSK_*` env + `--profile`, DSN/token redaction) | `internal/config/`, `internal/config/profiles.go` |
| Container & Multi-Profile Compose | 3-stage `node:22-alpine` + `golang:1.26-alpine` + non-root `alpine:3.21` (`10001:10001`, `/data/flowsk` volume, `/healthz` healthcheck, `${FLOWSK_IMAGE:-flowsk:local}`) + optional `postgres:17-alpine` profile + automated client compose stacks under `~/.flowsk/docker/<profile>/` | `Dockerfile`, `.dockerignore`, `docker-compose.yml`, `.env.example`, `scripts/e2e-postgres.sh` |

## 2. Contracts, Migrations & Generated Stubs

| Component | Technology / Package | Exact Path |
| :--- | :--- | :--- |
| RPC & Validation Contracts | Protobuf v3 + `buf.build/bufbuild/protovalidate` + `buf.build/go/protovalidate` `v1.4.1` (100% English `STANDARD` + `COMMENTS` lint enforced) | `proto/flowsk/{workspace,project,objective,task,question,language,audit,sync}/v1/*.proto` |
| Buf Workspace & Codegen Config | Buf v2 (`protoc-gen-go`, `protoc-gen-connect-go`) | `buf.yaml`, `buf.gen.yaml`, `buf.lock` |
| Generated Go Proto & Connect Stubs | `google.golang.org/protobuf` (`v1.36.12`), `connectrpc.com/connect` (`v1.21.1`) | `gen/go/flowsk/{workspace,project,objective,task,question,language,audit,sync}/v1/` |
| Reversible Embedded DDL Schemas | Goose v3 (`github.com/pressly/goose/v3` `v3.30.1`, `//go:embed` in `db/embed.go`): initial schema + `project_bindings` DAG + `has_markdown_doc` & archived workflow support + project-unique `tasks.external_id` + nullable `tasks.last_signal_at` (`DEFAULT NULL`) + `questions` table + SQLite FTS5 `task_search_fts` / `task_search_fts_map` triggers & PostgreSQL GIN full-text indexes + `instance_metadata` singleton | `db/embed.go`, `db/migrations/{sqlite,postgres}/{20261115190000_initial_schema,20261125130757_project_bindings,20261125150000_archived_and_markdown_docs,20261125155201_task_external_id,20261126110000_task_last_signal_at,20261216160000_questions,20261216170000_task_full_text_search,20261217110000_instance_metadata}.sql` |
| Parameterized SQL Queries | SQLC v2 (`sqlc.yaml` dual-engine `sqlite` + `postgresql`: `workspaces`, `actors`, `projects`, `objectives`, `tasks`, `questions`, `audit_logs`, `dsl_batches`, `instance_metadata`) | `db/queries/{sqlite,postgres}/*.sql` |

## 3. Upper Transport Layer (Strictly Isolated from Domain)

| Protocol / Surface | Technology / Package | Exact Path |
| :--- | :--- | :--- |
| ConnectRPC & Real-Time SSE Stream (`HTTP/1.1`, `h2c` `HTTP/2`, gRPC-compatible) | `connectrpc.com/connect` (`v1.21.1`), `NewOriginAndHostGuard`, `AuthContextInterceptor`, live `NewProtoValidator()` + `NewValidationInterceptor`, sanitized `MapDomainError`, Go-channel `EventBroker` + cross-process audit relay (`GET /api/events`), `/healthz`, `/api/ui-{config,auth,update,profiles}`, and 8 bounded-context handlers | `internal/transport/connectrpc/`, `internal/transport/connectrpc/{workspace,project,objective,task,question,language,audit,sync}handler/` |
| Model Context Protocol (`stdio`, Streamable `HTTP`) | Pure-Go JSON-RPC 2.0 Cloudflare Code Mode MCP server (`flowsk_search`, `flowsk_execute` ES6 JS, `flowsk_language_guide`, `flowsk_digest` with `open_questions` summary, `flowsk://language/guide`) with `Bearer` token, `Origin`/`Host`, and `application/json` HTTP guards | `internal/transport/mcp/` |
| Command-Line Interface (`CLI`) | `github.com/spf13/cobra` (`v1.10.2`) + `github.com/spf13/viper` (`v1.21.0`, read-only config resolution with `--profile` / `FLOWSK_PROFILE` precedence) + `github.com/charmbracelet/lipgloss` (`v1.1.0`) + `github.com/charmbracelet/bubbletea` (`v1.3.10`): `init`, `install`, `uninstall`, `doctor`, `update` (`--check`, `--only-skill`, `--docker [profile]`), `docker` (`images`, `install`, `status`, `start`, `stop`, `remove`), `sync` (`status`, `diff`, `import`), `board`/`status` (`--all`, `--watch`/`-w` `--interval` live ANSI dashboard with `SIGWINCH` redraw & lease timers, yellow orphan warning), `ui`/`web` (loopback profile switcher), `prune`, `search`/`find`/`s`, `code`/`exec` (`-e`/`-c`/`-f`/positional), `serve` (`--ui`), `mcp` (`serve`/`tools`/`guide`), `workspace`/`ws` (`actor`), `project` (`link`/`unlink`/`where`/`bind`/`unbind`/`bindings`/`state`/`label`/`doc`/`bundle` `--no-questions`), `objective`/`goal` (`--slug`, `--success-criteria`, `bundle`/`doc`/`dossier` `--no-questions`), `task`/`issue` (`--external-id`, `done`/`close`/`complete`, `next`/`digest`/`claim`/`release`/`move`/`block`/`unblock`/`comment`/`archive`/`purge-archived`/`doc`), `question`/`q` (`ask`/`create`, `list`, `get`, `update`, `answer`, `reopen`, `dismiss`, `delete`), `audit`, `db` (`migrate`, `ping`, `snapshot` `create`/`list`/`verify`/`restore`/`prune`), `config` (`init`, `show`, `add`, `set`, `use`, `list`, `remove`), with `show`/`view` aliases on `get` and strict non-zero unknown-subcommand rejection | `internal/cli/` |

## 4. Pure Core Domain & Search / SDK Catalog (Zero Transport / Driver Imports)

| Package | Responsibility | Exact Path |
| :--- | :--- | :--- |
| Domain Errors | Canonical transport-agnostic error sentinels, violation descriptors & safe wrappers | `internal/domain/errs/` |
| Workspace Auth Context | Typed caller `Identity`, `RequireWorkspaceOwnership`, and Web UI/internal `WithSuppressTaskSignal` context guards (`github.com/google/uuid` `v1.6.0`) | `internal/domain/authctx/` |
| Transaction Abstraction | ACID unit-of-work contract (`WithTransaction` / `WithNoAuditTransaction`) & atomic `AuditRecorder` decoupled from SQL drivers | `internal/domain/tx/` |
| Workspace Domain | Multi-tenant workspace & actor membership entities, `ToProto()`, `Service`, local `Repository` | `internal/domain/workspace/` |
| Project Domain | Logical project lifecycle, Markdown doc port & acyclic `project_bindings` sub-project DAG (zero host paths), `ToProto()`, `Service`, local `Repository` | `internal/domain/project/` |
| Objective Domain | Strategic goal, milestone, and cycle state machine, `ToProto()`, `Service`, local `Repository` | `internal/domain/objective/` |
| Task Domain | Hierarchical task execution, project-unique `ExternalID`, nullable `LastSignalAt` (`10m` active glow window up to `in_review`), DAG dependencies, `ClaimLease` locks, orphan hygiene & digests, `ToProto()`, `Service`, local `Repository` | `internal/domain/task/` |
| Question Domain | Project-scoped clarification questions (`PREFIX-Q<N>`) optionally linked to Objectives/Tasks (`open`/`answered`/`dismissed` lifecycle), `ToProto()`, `Service`, local `Repository` | `internal/domain/question/` |
| Audit Domain | Append-only atomic mutation audit log, `ToProto()`, `Service`, local `Repository` | `internal/domain/audit/` |
| Sync Domain | Deterministic canonical UTC-ms + sorted-key JSON SHA-256 snapshot fingerprinting, full/workspace-scoped diff calculation, atomic FK-safe mirror replacement (`ToProto()`, `Service`, `Repository`, `MarkdownSyncStore`) | `internal/domain/sync/` |
| Search Parser & Code Mode SDK Catalog | GitHub/Linear structured search parser (`ParseSearchQuery`), `flowsk.*` TypeScript `.d.ts` specification (`CodeModeTypeScriptSpec`), progressive SDK method catalog (`SearchCodeModeSDK`), and `GuideProvider` ES6 recipes | `internal/language/` |

## 5. External Dependency Adapters

| Adapter | Technology / Underlying Dependency | Exact Path |
| :--- | :--- | :--- |
| Shared DB Port & Metadata Codec | `DatabaseAdapter` port, lossless domain-to-SQL metadata envelopes, workflow state seeds & SQL driver error mapper | `internal/adapter/db/` |
| SQLite Persistence (Local Default & Shared Volume) | Pure-Go `modernc.org/sqlite` (`v1.63.0`), WAL, Goose v3 runner, SQLC, FTS5 full-text index & BM25 ranking (`TaskFullTextSearcher` in `fts.go`) (`~/.flowsk/flowsk.db` or `/data/flowsk/flowsk.db`) | `internal/adapter/db/sqlite/`, `internal/adapter/db/sqlite/sqlcgen/` |
| PostgreSQL Persistence (Network / Office Swap) | `github.com/jackc/pgx/v5` (`v5.12.0` `pgxpool`), Goose v3 runner, SQLC, GIN full-text indexes | `internal/adapter/db/postgres/`, `internal/adapter/db/postgres/sqlcgen/` |
| Code Mode JS Sandbox (`flowsk_execute` / `flowsk code`) | Pure-Go `github.com/dop251/goja` (`CGO_ENABLED=0` ES6 VM, `ValidateSyntax`, zero host/net globals, watchdog timeout, single-tx ACID `Engine`, staged `DryRun`-safe `.md` attachment writes, FTS5/BM25 search ranking, and zero-host-path `flowsk.snapshots.*`) | `internal/adapter/codemode/` |
| Shared Volume Coordination | Cross-platform advisory file locks (`unix.Flock` on `!windows` & `windows.LockFileEx` on `windows` via `golang.org/x/sys` `v0.50.0`) & online SQLite `VACUUM INTO` snapshot create, list, SHA-256/`PRAGMA integrity_check` verify, and atomic WAL-safe restore (`~/.flowsk` / `/data/flowsk`) | `internal/adapter/volume/` |
| Global Markdown Resource Store | Atomic (`0700`/`0600`) tenant-isolated `.md` store (`~/.flowsk/{projects,tasks}/<workspace_id>/<id>.md`) + orphan scanner | `internal/adapter/mdstore/` |
| Embedded Web UI Static & Bootstrap Adapter | `//go:embed all:dist` Angular SPA handler (`NewSPAHandler`) + `/api/ui-config` (`NewBootstrapHandler`) | `internal/adapter/webui/` |
| Client-Only Local Path Registry | Host JSON store (`~/.flowsk/local_paths.json`, Git `.git`/worktree/subpath commit inspection, zero repo/server footprint) | `internal/adapter/localpath/` |
| Terminal & Low-Token Formatters | Domain formatters (workspaces, actors, projects, objectives, tasks, questions, queues, digests, boards, audit) across `human` (TTY tables, goal progress bars, `BoardView`) + `compact`, `tsv`, `jsonl`, `json`, `markdown`/`md` with line-safe `MaxTokens` budgets | `internal/adapter/formatter/` |
| Remote ConnectRPC Client | Typed HTTP/Connect client provider (`Workspace`, `Project`, `Objective`, `Task`, `Question`, `Language`, `Audit`, `Sync`) when `--server-url` / `FLOWSK_SERVER_URL` or remote profile is configured | `internal/adapter/client/` |
| GHCR & Release Registry Client | GitHub Releases metadata/checksums + anonymous GHCR (`ghcr.io/mindmain/flowsk`) OCI tag/manifest discovery client | `internal/adapter/registry/` |
| Docker Compose Provisioner | Hardened container stack provisioning (`~/.flowsk/docker/<profile>/`, SQLite & PostgreSQL 17 compose generation, lifecycle ops, auto-registration into `config.yaml`) | `internal/adapter/dockerctl/` |
| Web UI Release Auto-Checker | Background startup + hourly release poll serving `/api/ui-update` (`local` vs `docker` upgrade guidance) | `internal/adapter/updatecheck/` |
| Self-Updating Binary Engine | SHA-256 checksum verification, safe archive extraction, atomic binary swap, container guard & `--only-skill` re-exec | `internal/adapter/selfupdate/` |

## 6. Build, Codegen & Verification Tooling

| Tool | Purpose | Canonical Command (`Taskfile.yml`) |
| :--- | :--- | :--- |
| Task v3 (`Taskfile.yml`) | Unified Web UI + Go build, codegen, migration, and CI verification runner | `task --list` / `task verify` |
| Node.js 22 + `pnpm@12.21.0` (`web/`) | Angular `21.1` + Tailwind CSS `v4.1` + SignalStore SPA build into `internal/adapter/webui/dist/` | `task ui:install`, `task ui:build` |
| Buf CLI (`buf`) | Protobuf v3 linting (`STANDARD` + `COMMENTS`), breaking-change detection, Go/Connect stub generation | `task proto:lint`, `task proto:breaking`, `task proto:gen` |
| SQLC v2 (`sqlc`) | Compile-time SQL verification & dual-engine Go repository generation | `task sqlc:compile`, `task sqlc:gen` |
| Goose v3 (`goose`) | Reversible SQLite and PostgreSQL schema migrations | `task db:migrate:sqlite`, `task db:migrate:postgres` |
| Go Toolchain (`Go 1.26.0` / `go1.26.12`) | Static binary compilation (`CGO_ENABLED=0`), installation (`GOBIN`), and race-enabled testing | `task build`, `task install`, `task test` |
| `golangci-lint` | Static analysis, style, and defensive security linting | `task lint` |
| `govulncheck` | Call-graph vulnerability scanning against the Go vulnerability database | `task vuln` |
| Docker, Compose & Postgres E2E | Hardened multi-stage container build, `.dockerignore`, SQLite / PostgreSQL 17 multi-profile stack, and live ConnectRPC/SSE/WebUI/MCP E2E (`scripts/e2e-postgres.sh`, `internal/app/e2e_postgres_test.go`) | `docker compose up -d` / `task test:e2e:postgres` |
| CI & Multi-Arch Release | GitHub Actions verification & Postgres E2E workflows + GoReleaser v2 static `CGO_ENABLED=0` binaries (`linux`/`darwin`/`windows` x `amd64`/`arm64`) + multi-arch `linux/amd64,linux/arm64` GHCR container images (`ghcr.io/mindmain/flowsk`) | `.github/workflows/{ci,release}.yml`, `.goreleaser.yaml` |

## 7. Governance & Operational Task Memory

| Artifact | Purpose | Exact Path |
| :--- | :--- | :--- |
| Subsystem Agent Rules | Scoped architectural invariants, mandatory English commenting mandate & executive directives (explicitly unignored in `.gitignore` via `!AGENTS.md`) | `AGENTS.md`, `{proto,db,internal}/AGENTS.md`, `internal/{domain,adapter,language,transport,cli}/AGENTS.md` |
| Flowsk Operational Memory | External local-first goals, hierarchical tasks, `ClaimLease` locks & Markdown specs managed via `flowsk` MCP (`flowsk_digest`, `flowsk_search`, `flowsk_execute`) | `~/.flowsk/` (`$FLOWSK_HOME`, outside Git repository) |
