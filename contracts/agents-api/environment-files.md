---
title: "Environment files and Artifacts"
---

A Session's workspace holds live files that the agent and its tools change. `/agents/environments/{environment_id}/files` lists one workspace directory and creates files in it. The Core extensions `/agents/environments/{environment_id}/files/entries` lists a directory's files and subdirectories, and `/agents/environments/{environment_id}/files/content` reads one file. When a Turn completes, Core copies the files under the workspace's `outputs/` directory into immutable Artifacts, read through `/agents/sessions/{session_id}/artifacts`. Artifacts outlive the Environment; workspace files do not.

The routes follow the SDK pinned in [upstream.json](https://github.com/MiniMax-AI/OpenAgentCore/blob/main/contracts/agents-api/upstream.json): the [Environment files resource](https://github.com/openai/openai-python/blob/9b3458a2ef563493111a0a4265d4e9e7e14fe840/src/openai/resources/beta/agents/environments/files.py), its [list parameters](https://github.com/openai/openai-python/blob/9b3458a2ef563493111a0a4265d4e9e7e14fe840/src/openai/types/beta/agents/environments/file_list_params.py), [EnvironmentFile](https://github.com/openai/openai-python/blob/9b3458a2ef563493111a0a4265d4e9e7e14fe840/src/openai/types/beta/agents/environments/environment_file.py) and [TokenPage](https://github.com/openai/openai-python/blob/9b3458a2ef563493111a0a4265d4e9e7e14fe840/src/openai/pagination.py). They need the `OpenAI-Beta: agents=v1` header.

## Where files work

- Environment files work on `openai_hosted` and `self_hosted` Environments. A `none` Environment returns 503 `execution_unavailable`.
- Public paths start at `/workspace`, which stands for the Environment's workspace directory wherever it is on the machine.
- The Environment is looked up in the caller's Project first; a missing or foreign ID returns 404.
- On a standalone Environment that no Session is attached to, every operation returns 409 `conflict_error`, "Attach a session to this environment before using its files."
- On an `openai_hosted` Environment that is still `pending`, every operation returns 400 `the hosted environment is still provisioning; wait until it is connected before accessing files`. An Environment whose initial input expired before it had a sandbox stays `pending` until [new input arrives](./sandbox-deployment.md#generation-ownership-and-rollout). This check runs after request validation and before any source File lookup. Any other state proceeds, and an unreachable Runtime returns 503.
- File operations wait within their request deadline for Environment initialization to complete; `connected` alone does not imply readiness, and failed initialization or exhausted execution capacity still returns 503.
- Listing, reading and writing never start a Turn or send input to the model.

## List files

`GET /agents/environments/{environment_id}/files` lists the regular files directly in one directory. It does not recurse. Directories, symbolic links and other entries are left out.

| Parameter | Rule |
| --- | --- |
| `path` | An absolute directory in clean form at or below `/workspace`; default `/workspace` |
| `limit` | 1–100; default 20 |
| `order` | `desc` (default) or `asc`, by path in byte order |
| `page` | The `next` token of the previous page, with the same `path`, `order` and `limit` |

The response is `{"object": "page", "data": [...], "next": …, "has_more": …}`. `next` is null on the last page, and `has_more` is true exactly when `next` is set. Each file has `environment_id`, `object: "agent.environment.file"`, the absolute `path` and `size_bytes`.

- A `path` that does not exist, names a regular file, or passes through a symbolic link returns an empty page. Links are never followed.
- Each page reads the directory again; there is no snapshot. If the directory's regular files (their names or sizes) or the request's parameters changed since the token was issued, the token is rejected. Unchanged names and sizes do not prove unchanged contents.
- A directory with more than 1,024 entries of any kind returns 503 and no partial page. Permission errors, a missing workspace root and transport failures also return 503.

Query errors, all with type and code `invalid_request_error` and a null `param` unless noted:

| Case | Message |
| --- | --- |
| `path` relative, outside `/workspace`, longer than 4,096 bytes, not UTF-8, or containing a backslash, NUL, CR or LF | `path must be an absolute directory inside /workspace` |
| `path` not in clean form: a trailing or repeated `/`, `.` or `..` | `path must identify a non-reserved directory inside /workspace` |
| A malformed token, another request's token, or a token whose listing changed | `Invalid file page token for this request` |
| `limit` outside 1–100 | `limit must be between 1 and 100`; malformed integers and invalid `order` use the shared [Beta list errors](./wire-semantics.md#lists) |
| A repeated `path`, `limit`, `order` or `page` | The shared duplicate-field error ([list rules](./wire-semantics.md)) |

Unknown query keys are ignored. An explicit empty value is invalid for every key. Malformed query encoding, such as `%GG` or a `;` separator, returns 400 `invalid_request`.

## List directory entries {#list-directory-entries}

`GET /agents/environments/{environment_id}/files/entries` is an OpenAgentCore extension; the pinned SDK lists only regular files. It lists the regular files and directories directly in one directory, without recursion, so a caller can walk the workspace one directory at a time. It works on any connected Runtime.

The parameters, ordering, paging, query errors, 1,024-entry bound and Environment errors are those of [List files](#list-files). A `page` token of one route is invalid on the other.

The response is `{"object": "page", "data": [...], "next": …, "has_more": …}`. Each entry has `environment_id`, `object: "agent.environment.entry"`, the absolute `path` and `type`: `file` for a regular file, with `size_bytes`, or `directory`, without it.

- Symbolic links, FIFOs, sockets and devices are left out and never followed, opened or resolved. A link to a directory is therefore never listed as a directory.
- A `path` that does not exist, names a regular file, or passes through a symbolic link returns an empty page.
- A token is rejected when the directory's listed entries (their names, types or file sizes) or the request's parameters changed since it was issued.

## Read file content {#read-file-content}

`GET /agents/environments/{environment_id}/files/content?path=/workspace/...` is an OpenAgentCore extension; the pinned SDK has no operation to read a workspace file. It returns the complete bytes of one regular file while the Environment is connected, including during a running Turn, and needs no Artifact capture.

| Request | Rule |
| --- | --- |
| `path` | Required, exactly once. The same rules and messages as the `path` of [Create a file](#create-a-file): absolute, below `/workspace` and not the root itself, at most 4,096 bytes of UTF-8, no empty, `.` or `..` component, no backslash, NUL, CR or LF. A missing `path` returns 400 `Missing required parameter: 'path'.` with `param: "path"`; a repeated one returns the shared duplicate-field error |
| `If-None-Match` | Optional. An ETag from an earlier response, sent unchanged |
| Other | Unknown query keys are ignored. `Range` is not supported; `HEAD` and other methods return 405 |

A 200 response has `Content-Type: application/octet-stream`, `Content-Length`, `ETag`, `Content-Disposition: attachment` with the final path component, `Cache-Control: no-store` and `X-Content-Type-Options: nosniff`. The ETag is an opaque validator of at most 64 printable characters inside its quotes, either strong or weak (`W/` prefix); callers compare it and never parse it. It stays the same while the file is unchanged. A strong ETag changes whenever the file's bytes change, including through truncation or replacement. When `If-None-Match` equals the current ETag the response is 304 with no body, `ETag` and `Cache-Control: no-store`.

The read needs an Environment whose Runtime connection selected the [workspace read range extension](../../docs/runtime-protocol.md#workspace-read-range-extension); any other connection returns 503 `runtime_capability_unavailable` before Core reads anything. Core reads up to 200 MiB in 1 MiB windows. The ETag comes from the file's size, modification time, status change time, device and inode, and `Last-Modified` is the modification time. A 304 check reads one byte. The ETag is strong when the Runtime reports a status change time (Linux and macOS). A Windows Runtime reports none: the ETag is weak, and a write that keeps the size and restores the modification time keeps it. Every window must report the identity of the first. Otherwise Core closes the connection, and the body is shorter than `Content-Length`; discard it. A write that keeps the identity of a weak ETag is not detected.

| Status | Type / code | Case |
| --- | --- | --- |
| 400 | `invalid_request_error` | Invalid `path`; a pending `openai_hosted` Environment, as for listing |
| 404 | `not_found_error` | A missing or foreign Environment; a missing file, a directory or another non-regular entry, or a symbolic link at any level of `path`. Links are never followed |
| 409 | `conflict_error` | An Environment that no Session is attached to, as for listing |
| 405 | `unsupported_operation` | Any method other than `GET` |
| 413 | `request_too_large` | A file larger than 200 MiB |
| 503 | `execution_unavailable` | A `none` Environment, an unreachable Runtime, a permission error, a file that changed while the first window was read, or a timeout: 12 seconds per Runtime read, 17 seconds in Core's gateway, 120 seconds for the whole request. Another content read already in flight on the same Runtime connection also returns this, with `Retry-After: 1`; content reads never queue |
| 503 | `runtime_capability_unavailable` | A Runtime connection without the workspace read range extension |

A content read uses the Runtime's ordinary read capacity and never the output export slot, so it does not delay Artifact capture. A read during a running Turn targets that Turn; when the Turn ends mid-read, later windows fail and the body is short. An idle read uses the read-only preparation and holds the Session's scheduling reservation for the read, as listing does.

## Create a file

`POST /agents/environments/{environment_id}/files` takes either form:

```json
{"type": "inline", "data": "<standard Base64>", "path": "/workspace/data/input.csv"}
{"type": "file_id", "file_id": "file-…", "path": "/workspace/data/input.csv"}
```

Empty inline `data` is valid and creates an empty file. It returns 201 with the four EnvironmentFile fields. `file_id` names a [File](./source-files.md) of the same Project; Core reads its bytes before contacting the Runtime.

| Case | Result |
| --- | --- |
| Missing parent directories | Created with mode 0700; the file gets mode 0600 |
| Parent directory is a symbolic link to a directory inside the workspace | The link is followed and the file is created at its target |
| Destination exists as a file, a symbolic link or another non-directory entry | 400 `environment.files paths must not traverse symlinks or overwrite existing files`. Nothing changes |
| Destination is an existing directory | 400 `file path conflicts with an existing environment file` |
| A parent component is a regular file, or a symbolic link leading outside the workspace | 400 `invalid_request`, `Invalid resource identifier or request limits.` |
| `inline` data above 5 MiB after decoding | 400 `environment.files[0].data exceeds the 5 MiB decoded limit`, before any Runtime work. Exactly 5 MiB is accepted |
| `file_id` File above 50 MiB | 413 `request_too_large` |
| Request body larger than the Base64 form of 50 MiB plus 16 KiB | 413 `request_too_large` |
| `path` relative, the root itself, outside `/workspace`, longer than 4,096 bytes, not UTF-8, or containing a backslash, NUL, CR or LF | 400 `environment.files[0].path must be an absolute POSIX path inside /workspace` |
| `path` with an empty, `.` or `..` component | 400 `environment.files[0].path cannot contain empty, . or .. path components` |
| An unknown top-level field | 400 `Unknown parameter: '<field>'.` with `param` set to the field. A name longer than 256 bytes or with unprintable characters gets `Unknown parameter.` and a null `param`. Only the first unknown field in the body is reported |
| A missing or null required field, the other form's field, an unknown `type`, or invalid Base64 | 400 `invalid_request` |
| Missing or foreign `file_id` | 404 `not_found_error` |

Unless the table names a code, the 400 errors have type and code `invalid_request_error` and a null `param`. An existing destination is never replaced: the Runtime writes a temporary file and publishes it with a hard link that fails if the destination exists. Later tool writes can still change the created file.

### Write ordering and uncertain outcomes

- Before sending any bytes, Core records the write under the Session lock. While input is pending, a Turn is running or an earlier write is unsettled, a new write returns 409 `turn_conflict`. An unsettled write also makes new messages to the Session return 409.
- The Runtime checks the complete body against its digest before creating anything, so incomplete input creates nothing. A write that fails later can leave newly created empty parent directories.
- Only a definite receipt from the Runtime settles a write, as committed or rejected. A rejected write publishes no destination file and releases the Session; newly created empty parent directories can remain. Storage or quota exhaustion confirmed before publication returns 503, while malformed input and destination conflicts retain their errors. If the connection drops, the request times out or no receipt arrives, the request returns 503 and the write stays unsettled, across Core restarts. Core never resends it and has no automatic recovery, so the Session accepts no further writes or messages. Reads still work.
- Deleting the source File after its bytes were read does not affect the copy.

## Artifacts

### Capture

When a Turn completes on an `openai_hosted` or `self_hosted` Environment, Core copies every regular file under `/workspace/outputs/` and publishes the copies in the same transaction that completes the Turn. Each Artifact's `path` is the file's absolute workspace path, such as `/workspace/outputs/report.md`. Failed and cancelled Turns publish nothing. Without an `outputs/` directory there is nothing to capture.

- Symbolic links anywhere below `outputs/` are skipped by their own type: never followed, opened or resolved, and never an Artifact. The remaining files are still captured.
- A later Turn in the same Session publishes a path only when no Artifact remains for it in the Session, or when its bytes (SHA-256) differ from the newest remaining Artifact for that path. Newest follows the order of the producing Turns. An unchanged path keeps its existing Artifact and ID. Published Artifacts are never modified.
- The capture fails, and the Turn fails with `artifact_capture_failed` (or ends `cancelled` when cancellation was requested), when `outputs` is not a directory (including a symbolic link to one), an entry is a FIFO, socket or device, a file changes size or modification time while it is copied, or a limit is exceeded: 4,096 entries, directory depth 64 or a 4,096-byte path. A file over 500 MiB, or files over 500 MiB in total, fail the Turn with `artifact_too_large` instead.

### Read and delete Artifacts

| Operation | Behavior |
| --- | --- |
| `GET /agents/sessions/{session_id}/artifacts` | Lists the Session's Artifacts |
| `GET /agents/sessions/{session_id}/artifacts/{artifact_id}` | Returns `id`, `object: "agent.session.artifact"`, `session_id`, `turn_id`, `environment_id`, `path`, `size_bytes` and `created_at` (publication time, Unix seconds) |
| `GET /agents/sessions/{session_id}/artifacts/{artifact_id}/content` | Streams the bytes as `application/octet-stream`, with the file's base name as the attachment filename |
| `DELETE /agents/sessions/{session_id}/artifacts/{artifact_id}` | Returns `{"id": …, "object": "agent.session.artifact.deleted", "deleted": true}` |

- Reads work whether or not the Environment still exists, including after it expires.
- Deleting an Artifact leaves the workspace file alone. A content read already in progress can finish; later reads return 404. Removing a file from the workspace leaves its Artifacts in place.
- Deleting the Session deletes its Artifacts.

List parameters:

| Parameter | Rule |
| --- | --- |
| `order` | `desc` (default) or `asc`, by publication time, then ID |
| `after` | An Artifact ID of this Session |
| `environment_id` | Only Artifacts produced in that Environment. A malformed or unknown ID returns an empty page; an empty value means no filter |

`limit` and cursor errors follow the shared [list rules](./wire-semantics.md#lists). The response is `{"object": "list", "data": [...], "first_id", "last_id", "has_more"}`; an empty page has null IDs. The Session is looked up first, so a missing or foreign Session returns 404 whatever the query.
