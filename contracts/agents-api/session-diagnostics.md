---
title: "Session diagnostics"
---

Administrators read why a Session or Turn failed through two Core-key routes that report failure categories and Item receipt timing.

These read-only routes require the Core key. The Project ID selects the target Project and does not authenticate. Both return `Cache-Control: no-store`:

- `GET /core/v1/projects/{project_id}/sessions/{session_id}/diagnostics`
- `GET /core/v1/projects/{project_id}/sessions/{session_id}/turns/{turn_id}/diagnostics`

Missing, malformed, foreign and deleted resources follow the Session and Turn not-found rules. A Subagent Turn is not a root Turn and returns 404. Reads never contact an executor, provision an Environment, repair history or change execution.

## Session snapshot

The object is `core.session_diagnostics`, with `session_id`, the official Session `status`, nullable `failure` and `initialization_steps`. Each Session or Turn read uses one repeatable-read database snapshot and the public status projection, within a five-second budget that an earlier caller deadline shortens. The transaction is closed after the read, including on cancellation. `failure` is null unless the projection says `failed`. Its fields are:

| Field | Value |
| --- | --- |
| `source` | `turn`, `environment` or `environment_input` |
| `turn_id` | Present only for `source: turn` |
| `code` | Fixed category from [the diagnostics catalog](./core-errors.md#diagnostic-failure-categories) |
| `params` | An object of fixed safe values; `{}` for categories without parameters |
| `failed_at` | RFC 3339 timestamp, or null when the time is unknown |

A hosted provisioning failure takes precedence over input activity, and input activity over the latest root Turn; the public Session response uses the same precedence. Private outcome text, native messages, provider bodies, command text, paths and credentials are never included. Unknown outcome codes become `internal_error`; no prefix matching or reason-text parsing is used.

Provisioning parameters come from the confirmed structured receipt, persisted in the failure transaction that settles the Environment and its input and records the events. `step` is `setup`, `python`, `npm`, `file`, `skill` or null. `index` is a nonnegative JSON-safe integer for setup only, otherwise null. `exit_code` is 1 to 255 for script steps, otherwise null. Details that were not recorded remain null. These private fields do not change the public failure reason or SSE.

`category` is set only when `step` is null, for a failure whose public reason is the generic `initialization did not complete`, and is otherwise null:

| `category` | Cause |
| --- | --- |
| `timeout` | The initialization budget or a transfer budget expired |
| `runtime_disconnected` | The Runtime connection closed, changed or was not registered |
| `unconfirmed` | An operation's effect is unknown, or its receipt is missing or invalid |
| `rejected` | The Runtime refused an operation before applying it |
| `operation_failed` | The Runtime confirmed a failed operation that has no public step label, such as a Plugin or snapshot finalization |
| `core_error` | Core failed to read, validate or record initialization state |
| `core_restart` | Core lost ownership of the initialization, by restart or lease loss |
| `compute_released` | The sandbox was released or never created before initialization completed; never set for an Environment whose initialization completed |

`initialization_steps` lists the operations the Environment's initialization ran, in order, from the same snapshot and for any Session status. Each entry has `step` (`file`, `skill`, `plugin`, `configure`, `npm`, `python`, `setup` or `finalize`), `index` (the setup command position for `setup`, otherwise null) and `duration_ms`, the Runtime-measured application time from the [Core–Runtime protocol](../../docs/runtime-protocol.md). Only operations whose result the Runtime reported with a `completed` or `failed` outcome appear, so a preparation-cache hit lists only `finalize`, and an unconfirmed operation is absent. Core also writes one `Environment initialization step` log line per entry with the Session, Environment, `step`, `index` and `duration_ms`. Core stores the list when the initialization ends, successfully or not, and logs each step as it finishes. The list is empty before any operation ran.

## Turn snapshot and Item receipt timing

The object is `core.turn_diagnostics`, with `session_id`, `turn_id`, the official root Turn `status`, nullable `failure`, `items` and `items_truncated`. A Turn failure has `code`, `params` and nullable `failed_at`, without a source or Turn ID. Only failed Turns have failure details; cancelled and completed Turns never inherit a classification from a private outcome.

`items` contains at most 1000 root Items, ordered by `(created_at, position, id)` ascending like the public Items list. Storage reads at most 1001 rows to detect truncation. Each entry has `item_id`, `started_at`, nullable `completed_at`, and nullable integer `observed_duration_ms`.

- `started_at` is Core's first persisted input or event receipt of the Item.
- `completed_at` is the first terminal input or event receipt. An Item first observed terminal settles at that same receipt, with zero observed duration.
- An Item still in progress when its root Turn terminates settles with one database `clock_timestamp()` sampled after the Session lock and the terminal projection, shared by all such Items of that transaction. It uses neither the transaction-start `now()` nor the native Turn completion time.
- Repeated terminal projections keep the first settlement. Terminal Items stored without a settlement keep null; Core does not backfill or estimate them.
- `observed_duration_ms` is the integer millisecond difference when both receipts are known, otherwise null. It is not native execution time: journal batching (the event journal flushes about every 100 ms), transport, persistence and database clock behavior all affect it. Values are not clamped.

The public completion time of a successful Turn may come from the native executor and is unchanged by these reads.

## Client

`AdminClient.retrieveSessionDiagnostics(projectId, sessionId, options)` and `AdminClient.retrieveTurnDiagnostics(projectId, sessionId, turnId, options)` in `packages/agents-client` support request cancellation and validate scope, categories, nullability and safe parameter values.

## Project diagnostics extension

Applications use a Project API key and `OpenAI-Beta: agents=v1` with `GET /v1/agents/sessions/{session_id}/diagnostics` or `GET /v1/agents/sessions/{session_id}/turns/{turn_id}/diagnostics`. These two read-only routes are OpenAgentCore extensions, not official OpenAI Agents API operations. The generated public OpenAPI marks them `x-agents-core-extension: true`. Existing official Session and Turn responses and their error enums do not change.

The objects are `agent.session_diagnostics` and `agent.turn_diagnostics`. Both return `session_id`, `status` and nullable `diagnostic`; Turn diagnostics also return `turn_id`. Session diagnostics include `turn_id` only when the failure source is a Turn. `diagnostic` contains only `code`, `source` and nullable RFC 3339 `failed_at`. The fixed categories and snapshot precedence above apply; the catch-all `internal_error` is exposed as `unknown`. No `params`, native text, timing Items, device identities or credential data are exposed. `diagnostic` is null for nonfailed status. Authentication and resource isolation use the requesting Project, including for deleted or foreign resources. Administrator keys are rejected.

The reads share the administrator snapshot and five-second budget and return `Cache-Control: no-store`. A storage or timeout error is an HTTP error, not a failed execution snapshot; callers must distinguish diagnostic unavailability from an execution with an unknown cause. Reads do not change execution or counters and do not authorize automatic retry.

Session diagnostics also expose optional `input_available` and, when false, `input_unavailable_reason` (`busy`, `requires_action`, `environment_unavailable`, or `configuration_required`). This is an advisory snapshot for an explicit new message, not a reservation or a promise of execution. An active Turn, pending input, required action, unavailable Environment or missing model provider blocks that suggestion; a failed Turn by itself does not. Clients must invalidate the suggestion when state changes and reread authoritative state. Missing capability data is not permission to resume a failed Session. Submission retains every transactional admission and idempotency check. A new user message uses a new idempotency key and Turn; historical failures remain unchanged, and no diagnostic read resends work.
