# Pure Core Domain Governance (`internal/domain/AGENTS.md`)

## 1. Scope & Stack Reference
Owns pure core domain packages in `internal/domain/{errs,authctx,tx,workspace,project,objective,task,question,audit,sync,tracker}/` for `module github.com/mindmain/flowsk`. Refer to [STACK.md](../../STACK.md) for cross-package architecture and adapter bindings.

## 2. Architecture & Style Invariants
- **Zero Transport & Infrastructure Imports**: Domain packages must never import `connectrpc.com/*`, `net/http`, `spf13/{cobra,viper}`, `dop251/goja`, `database/sql`, `modernc.org/sqlite`, `jackc/pgx/v5`, or `internal/adapter/*`.
- **Consumer-Owned Interfaces & Outbound `ToProto()` Mappers**: Each aggregate package (`workspace`, `project`, `objective`, `task`, `question`, `audit`, `sync`, `tracker`) defines its pure Go entities, nil-safe outbound `ToProto()` methods targeting `gen/go/flowsk/*/v1` messages (no `FromProto()` on domain types), its `Service` contract, and minimal local `Repository` (plus provider `Client` / `Registry` on `tracker`) interfaces implemented by `internal/adapter/*`.
- **Mandatory Ownership, ACID Transactions & Atomic Audit**: Extract caller scope via `internal/domain/authctx`, enforce `workspace_id` ownership on every operation, return typed errors from `internal/domain/errs`, and wrap multi-write state transitions plus `audit` entries inside `internal/domain/tx` (`WithTransaction`) with fail-fast rollback.
- **Pure Logical Entities, Cross-Dialect Sync, External Trackers & English Comments**: `project` (including durable `BoardMetadataService` workflow states & labels and acyclic multi-binding `ProjectBinding` sub-project edges with non-destructive parent deletion and cascading soft-delete of owned tasks/objectives/questions), `workspace` (lowercase handle normalization & RBAC member mutation guards), `objective` (goals, milestones, cycles), `task` (including optional project-scoped unique `ExternalID`, `ExternalProvider`, HTTP/HTTPS-validated `ExternalURL`, `ExternalStatus`, `ExternalUpdatedAt`, `LastSyncedAt`, `ExternalContentHash`, `ExternalUpstreamDrifted`, and `AcknowledgeExternalDrift`), `question` (`PREFIX-Q<N>` clarification questions with structured `AnswerMode` [`text`/`single_select`/`multi_select`], `Option` choices, `AllowCustomAnswer`, `SelectedOptionIDs`, multi-task `TaskIDs` mirroring `TaskID`, soft duplicate detection `FindSimilarQuestions` across `open`/`submitted`/`answered` returning `ErrConflict` unless `Force: true`, and `open`/`submitted`/`answered`/`dismissed` lifecycle via `SubmitQuestion` with `SubmittedAt`/`SubmittedNote`), `sync` (deterministic canonical UTC-millisecond + sorted-key JSON SHA-256 fingerprinting, full/workspace-scoped diff computation, and FK-safe atomic full-mirror import across all 13 tables including `question_tasks` and task external links while excluding `tracker_connections`, `tracker_project_bindings`, `audit_logs`, `dsl_execution_batches`, and preserving target `instance_id`), and `tracker` (provider-agnostic `Client`/`Registry`, write-only token redaction `MaskToken`, SHA-256 `ComputeContentHash`, bidirectional `StatusMapping`, 1-way initial import preserving local agent descriptions/`.md` specs + drift detection, optional `two_way_status` push, and `Poller`) models represent logical work graphs only and must never hold host filesystem paths or return secret credentials in summaries/audit payloads; every file header, exported struct/field, interface, and method MUST be documented strictly in English.

## 3. Flowsk Operational Plans & MCP Lifecycle
- Manage domain aggregate tasks, DAG blockers, and Markdown specs in `~/.flowsk/` via the `flowsk` MCP tools (`flowsk_digest`, `flowsk_search`, `flowsk_execute`) without creating plan files inside `internal/domain/`.

## 4. Executive Orders & Verification Commands
1. **Ordine Esecutivo 1: Aggiorna sempre `AGENTS.md` e `STACK.md` ad ogni modifica rilevante di stack, architettura, adapter, comandi o struttura prima di concludere il task.**
2. **Direct English Commenting Mandate**: Keep 100% of Go domain comments, invariants, and error messages strictly in English.
3. Verify zero forbidden imports and full race-tested domain behavior:
   ```sh
   go test -race -count=1 ./internal/domain/...
   task lint
   ```
