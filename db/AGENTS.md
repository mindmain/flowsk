# Database Migrations & SQLC Governance (`db/AGENTS.md`)

## 1. Scope & Stack Reference
Owns dual-engine Goose DDL migrations in `db/migrations/{sqlite,postgres}/` and parameterized SQLC queries in `db/queries/{sqlite,postgres}/*.sql`, configured via `sqlc.yaml` and generating into `internal/adapter/db/{sqlite,postgres}/sqlcgen/`. See [STACK.md](../STACK.md) for Goose v3, SQLC v2, `modernc.org/sqlite`, and `jackc/pgx/v5` mappings.

## 2. Architecture & Style Invariants
- **Dual-Engine Parity (Local SQLite Primary + Optional PostgreSQL)**: Keep `db/migrations/sqlite` and `db/migrations/postgres` (and matching `db/queries/{sqlite,postgres}/*.sql` query signatures) functionally symmetrical so Flowsk runs locally out-of-the-box on SQLite WAL and switches seamlessly to PostgreSQL for multi-server network deployments without domain changes.
- **Reversible DDL & Zero Server-Side Local Paths**: Every Goose migration (`20261115190000_initial_schema.sql`, `20261125130757_project_bindings.sql`, `20261125150000_archived_and_markdown_docs.sql`, `20261125155201_task_external_id.sql`, `20261126110000_task_last_signal_at.sql`, `20261216160000_questions.sql`, `20261216170000_task_full_text_search.sql`, `20261217110000_instance_metadata.sql`, `20261217150000_external_tracker_integrations.sql`, `20261220200000_questions_v2_modes_tasks_fts.sql`, `20261221100000_question_submitted_status.sql`, `20261221160000_clickup_multi_connection_and_question_threads.sql`, `20261222100000_project_webhooks.sql`, `20261223100000_git_branch_scoping.sql`, etc.) must define both `-- +goose Up` and `-- +goose Down` blocks with explicit foreign keys and composite/partial indexes (such as `UNIQUE (project_id, external_id) WHERE external_id IS NOT NULL AND deleted_at IS NULL`, monotonic `questions` `UNIQUE (project_id, sequence_number)`, `status IN ('open','submitted','answered','dismissed')` plus `submitted_at`/`submitted_note` and external thread columns (`external_provider`, `external_task_id`, `external_comment_id`, `external_comment_url`, `external_replies`, `external_last_synced_at`), `question_tasks` multi-task join table, `git_branch TEXT NOT NULL DEFAULT ''` plus partial branch indexes on `objectives`, `tasks`, and `questions`, FTS5 `task_search_fts` / `question_search_fts` + `VACUUM`-safe `*_map` triggers in SQLite paired with GIN `to_tsvector` indexes in PostgreSQL incl. `idx_questions_fts_gin`, permanent immutable singleton `instance_metadata`, external sync columns on `tasks` plus multi-account `tracker_connections` (unique `(workspace_id, provider, display_name)`) / `tracker_project_bindings`, and per-project outbound webhook tables `project_webhook_configs`, `project_webhooks`, `webhook_deliveries`); SQLite and PostgreSQL sync repositories (`internal/adapter/db/{sqlite,postgres}/sync_repo.go`) must maintain exact cross-dialect parity when exporting and atomically replacing the 13 core relational tables (including `question_tasks`, `git_branch`, and non-secret external task/question comment thread columns while strictly excluding `tracker_connections`, `tracker_project_bindings`, `project_webhook_configs`, `project_webhooks`, and `webhook_deliveries` so tokens/endpoints stay local and preserving target `instance_id` and active bindings via upsert on `projects`). Never store host filesystem paths in any database table (`project_bindings.scope_subpath` stores only relative subpaths, and `has_markdown_doc` stores only a boolean flag).
- **Mandatory Ownership & Soft-Delete Filters**: Every tenant-scoped `SELECT`, `UPDATE`, and soft-delete query in `db/queries/{sqlite,postgres}/*.sql` must filter by `workspace_id` and guard active rows with `deleted_at IS NULL`.
- **Direct Mandate — English SQL Comments & Parameterized Queries**: Every `.sql` migration and SQLC query file MUST have an English header comment and clear English `--` comments documenting tables, indexes, and each `-- name:` query; use strict SQLC named/positional parameters (zero dynamic SQL concatenation) and regenerate code exclusively via `task sqlc:gen`.

## 3. Flowsk Operational Plans & MCP Lifecycle
- Track schema migrations, SQLC tasks, and persistence plans in `~/.flowsk/` via the `flowsk` MCP tools (`flowsk_digest`, `flowsk_search`, `flowsk_execute`) without creating plan files inside `db/`.

## 4. Executive Orders & Verification Commands
1. **Ordine Esecutivo 1: Aggiorna sempre `AGENTS.md` e `STACK.md` ad ogni modifica rilevante di stack, architettura, adapter, comandi o struttura prima di concludere il task.**
2. **Direct English Commenting Mandate**: Write all SQL identifiers, schema notes, and `-- name:` query documentation comments strictly in English.
3. Verify schema parity, SQLC compilation, generated Go code, and reversible migrations before completing any database change:
   ```sh
   task sqlc:compile
   task sqlc:gen
   task db:migrate:sqlite
   # When PostgreSQL profile is running:
   task db:migrate:postgres
   ```
