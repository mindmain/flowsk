# Protobuf & ConnectRPC Contracts Governance (`proto/AGENTS.md`)

## 1. Scope & Stack Reference
Owns all Protobuf v3 service and message schemas in `proto/flowsk/{workspace,project,objective,task,question,language,audit,sync,tracker,webhook}/v1/*.proto`, governed by `buf.yaml`, `buf.gen.yaml`, and generated into `gen/go/flowsk/*/v1/`. See [STACK.md](../STACK.md) for Buf v2 plugins, `protovalidate`, and ConnectRPC versions.

## 2. Architecture & Style Invariants
- **Pure Wire Contracts for Network Sharing**: Schemas define Buf Connect (`ConnectRPC`) DTOs, enums (always prefixed with `*_UNSPECIFIED = 0`), dedicated `<RpcName>Request`/`<RpcName>Response` pairs, and cursor pagination tokens enabling remote workstations, containers, and servers to share a `flowsk serve` instance over the network; never leak SQL column internals or server storage details into `.proto` files, and keep Personal API Tokens strictly write-only inside `tracker.v1` request messages (`UpsertConnectionRequest`, `TestConnectionRequest`) so response messages (`TrackerConnection`) return only `has_api_token` and masked `api_token_hint`.
- **No Host Filesystem Paths on the Wire**: Never add `local_path`, `host_dir`, or client filesystem fields to any Protobuf message (`project.v1`, `workspace.v1`, `language.v1`, etc.); local folder bindings remain strictly client-local (`internal/adapter/localpath`).
- **Direct Mandate — Comprehensive English Proto Comments & Validation**: Every `.proto` file MUST include an English package header comment and clear English doc-comments on every `service`, `rpc` method (behavior, auth, error conditions), `message`, `enum`, enum value, and `field`, enforced by `buf.yaml` (`STANDARD` + `COMMENTS`), alongside declarative `buf.validate` constraints (`buf.build/bufbuild/protovalidate`).
- **Backward Compatibility & Clean Codegen**: Never reuse field numbers or change wire types; regenerate `gen/go/` exclusively via `task proto:gen` and never manually edit generated `.pb.go` or `.connect.go` files. `objective.v1`, `task.v1` (including `ListTasksResponse.relations` for active page-scoped task relations), `question.v1`, `language.v1`, and `sync.v1` carry logical `git_branch` / `clear_git_branch` / `git_branch_filter` / `default_git_branch` fields (never host paths) for feature-branch scoping and peer mirroring; `question.v1` carries `QUESTION_STATUS_SUBMITTED = 4` (`submitted_at`, `submitted_note`, `SubmitQuestion` RPC), `QuestionExternalReply` & external comment thread fields (`external_provider`, `external_task_id`, `external_comment_id`, `external_comment_url`, `external_replies`, `external_last_synced_at`), structured `QuestionAnswerMode` (`text`/`single_select`/`multi_select`), `QuestionOption`, multi-task `task_ids`, `allow_custom_answer`, `selected_option_ids`, and `force` dedup override; `tracker.v1` carries `TrackerBindingScope` (`list` vs `folder`), `auto_archive_upstream`, `TrackerSyncRunSummary.archived`, `TrackerExternalList.archived`, optional `connection_id` / `create_new` for multi-account connections, `question_replies_synced` on `TrackerSyncRunSummary`, plus `PublishQuestionComment` and `SyncQuestionReplies` RPCs (12 total RPCs); `sync.v1` mirrors `submitted_at`/`submitted_note`, question external thread columns, and `question_tasks` alongside the 12 other core relational tables; `objective.v1` adds `CompletePlan` (`plan.completed` trigger); `webhook.v1` defines the 10th bounded-context `WebhookService` (10 RPCs) returning each project's shared internal `signing_token` intentionally in clear text on `ProjectWebhookConfig` for internal automation listener setup.

## 3. Flowsk Operational Plans & MCP Lifecycle
- Track contract design specs, tasks, and cross-layer dependencies in `~/.flowsk/` via the `flowsk` MCP tools (`flowsk_digest`, `flowsk_search`, `flowsk_execute`) without creating plan files inside `proto/`.

## 4. Executive Orders & Verification Commands
1. **Ordine Esecutivo 1: Aggiorna sempre `AGENTS.md` e `STACK.md` ad ogni modifica rilevante di stack, architettura, adapter, comandi o struttura prima di concludere il task.**
2. **Direct English Commenting Mandate**: Document every `.proto` service, RPC, message, enum, enum constant, and field strictly in English; zero uncommented declarations are permitted.
3. Run Buf linting, compatibility checks, and stub generation after every `.proto` edit:
   ```sh
   task proto:lint
   task proto:breaking
   task proto:gen
   ```
