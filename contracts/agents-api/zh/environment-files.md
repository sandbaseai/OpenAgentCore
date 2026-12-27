---
title: "Environment 文件与 Artifact"
source: contracts/agents-api/environment-files.md
source_hash: 8d6f809aa6c8ab435eed5e3bd53d8564f0f16c832ba705a5d4d95c8598273c35
---

Session 工作区保存由 agent 及其工具修改的实时文件。`/agents/environments/{environment_id}/files` 列出一个工作区目录，并在其中创建文件。Core 扩展 `/agents/environments/{environment_id}/files/entries` 列出一个目录中的文件和子目录，`/agents/environments/{environment_id}/files/content` 读取一个文件。Turn 完成时，Core 将工作区 `outputs/` 目录中的文件复制为不可变 Artifact，通过 `/agents/sessions/{session_id}/artifacts` 读取。Artifact 的生命周期长于 Environment；工作区文件则不是。

路由遵循 [upstream.json](https://github.com/MiniMax-AI/OpenAgentCore/blob/main/contracts/agents-api/upstream.json) 中固定版本 SDK：[Environment files 资源](https://github.com/openai/openai-python/blob/9b3458a2ef563493111a0a4265d4e9e7e14fe840/src/openai/resources/beta/agents/environments/files.py)、[列表参数](https://github.com/openai/openai-python/blob/9b3458a2ef563493111a0a4265d4e9e7e14fe840/src/openai/types/beta/agents/environments/file_list_params.py)、[EnvironmentFile](https://github.com/openai/openai-python/blob/9b3458a2ef563493111a0a4265d4e9e7e14fe840/src/openai/types/beta/agents/environments/environment_file.py) 和 [TokenPage](https://github.com/openai/openai-python/blob/9b3458a2ef563493111a0a4265d4e9e7e14fe840/src/openai/pagination.py)。要求 `OpenAI-Beta: agents=v1` 头。

## 文件适用范围 {#where-files-work}

- Environment 文件适用于 `openai_hosted` 和 `self_hosted` Environment。`none` Environment 返回 503 `execution_unavailable`。
- 公开路径从 `/workspace` 开始，代表 Environment 在机器上实际位置的工作区目录。
- 首先在调用方项目查找 Environment；不存在或属于其他范围的 ID 返回 404。
- 未挂载任何 Session 的独立 Environment，所有操作均返回 409 `conflict_error`，“Attach a session to this environment before using its files.”
- 仍为 `pending` 的 `openai_hosted` Environment，所有操作均返回 400 `the hosted environment is still provisioning; wait until it is connected before accessing files`。初始输入在获得沙箱之前过期的 Environment 保持 `pending`，直到[新输入到达](./sandbox-deployment.md#generation-ownership-and-rollout)。此检查在请求验证之后、任何源 File 查询之前执行。其他状态继续处理，Runtime 不可达时返回 503。
- 文件操作在现有请求期限内等待 Environment 初始化完成；`connected` 本身不表示已就绪，初始化失败或执行容量耗尽仍返回 503。
- 列表、读取和写入不启动 Turn，也不向模型发送输入。

## 列出文件 {#list-files}

`GET /agents/environments/{environment_id}/files` 列出单个目录直接包含的普通文件，不递归。目录、符号链接和其他条目被排除。

| 参数 | 规则 |
| --- | --- |
| `path` | `/workspace` 本身或其下规范形式的绝对目录；默认 `/workspace` |
| `limit` | 1–100；默认 20 |
| `order` | `desc`（默认）或 `asc`，按路径字节序 |
| `page` | 上一页的 `next` token，`path`、`order`、`limit` 必须相同 |

响应为 `{"object": "page", "data": [...], "next": …, "has_more": …}`。最后一页的 `next` 为 null，只有设置 `next` 时 `has_more` 才为 true。每个文件包含 `environment_id`、`object: "agent.environment.file"`、绝对 `path` 和 `size_bytes`。

- `path` 不存在、指向普通文件或经过符号链接时返回空页。不跟随链接。
- 每页重新读取目录，不提供快照。token 签发后目录普通文件（名称或大小）或请求参数改变时，token 被拒绝。名称和大小未变不证明内容未变。
- 目录中任何类型条目合计超过 1,024 个时返回 503，不返回部分页。权限错误、工作区根缺失和传输失败也返回 503。

查询错误的 type 和 code 均为 `invalid_request_error`，除另有说明外 `param` 为 null：

| 情况 | 消息 |
| --- | --- |
| `path` 为相对路径、位于 `/workspace` 外、超过 4,096 字节、非 UTF-8，或包含反斜杠、NUL、CR、LF | `path must be an absolute directory inside /workspace` |
| `path` 非规范形式：末尾或重复 `/`、`.` 或 `..` | `path must identify a non-reserved directory inside /workspace` |
| token 格式错误、属于其他请求，或对应列表改变 | `Invalid file page token for this request` |
| `limit` 超出 1–100 | `limit must be between 1 and 100`；格式错误整数及无效 `order` 使用共享 [Beta 列表错误](wire-semantics.md#lists) |
| 重复 `path`、`limit`、`order` 或 `page` | 共享重复字段错误（[列表规则](wire-semantics.md)） |

未知查询键忽略。每个键显式空值均无效。`%GG` 或 `;` 分隔符等格式错误查询编码返回 400 `invalid_request`。

## 列出目录项 {#list-directory-entries}

`GET /agents/environments/{environment_id}/files/entries` 是 OpenAgentCore 扩展；固定版本 SDK 只列出普通文件。它列出单个目录直接包含的普通文件和目录，不递归，调用方可以逐个目录遍历工作区。任何已连接的 Runtime 都可用。

参数、排序、分页、查询错误、1,024 个条目的上限以及 Environment 相关错误与[列出文件](#list-files)相同。一个路由的 `page` token 在另一个路由上无效。

响应为 `{"object": "page", "data": [...], "next": …, "has_more": …}`。每个条目包含 `environment_id`、`object: "agent.environment.entry"`、绝对 `path` 和 `type`：普通文件为 `file`，带 `size_bytes`；目录为 `directory`，不带 `size_bytes`。

- 符号链接、FIFO、socket 和设备被排除，绝不跟随、打开或解析。因此指向目录的链接绝不会作为目录列出。
- `path` 不存在、指向普通文件或经过符号链接时返回空页。
- token 签发后目录中被列出的条目（名称、类型或文件大小）或请求参数改变时，token 被拒绝。

## 读取文件内容 {#read-file-content}

`GET /agents/environments/{environment_id}/files/content?path=/workspace/...` 是 OpenAgentCore 扩展；固定版本 SDK 没有读取工作区文件的操作。它在 Environment 连接期间返回一个普通文件的完整字节，包括 Turn 运行期间，不需要 Artifact 捕获。

| 请求 | 规则 |
| --- | --- |
| `path` | 必填且只出现一次。规则与消息同[创建文件](#create-a-file)的 `path`：绝对路径、位于 `/workspace` 之下且不是根本身、至多 4,096 字节 UTF-8、不含空、`.` 或 `..` 组件、不含反斜杠、NUL、CR 或 LF。缺少 `path` 返回 400 `Missing required parameter: 'path'.`，带 `param: "path"`；重复时返回共享的重复字段错误 |
| `If-None-Match` | 可选。之前响应中的 ETag，原样发送 |
| 其他 | 忽略未知查询键。不支持 `Range`；`HEAD` 和其他方法返回 405 |

200 响应带 `Content-Type: application/octet-stream`、`Content-Length`、`ETag`、带最后一段路径的 `Content-Disposition: attachment`、`Cache-Control: no-store` 和 `X-Content-Type-Options: nosniff`。ETag 是不透明的校验值，引号内至多 64 个可打印字符，可能是强 ETag 或弱 ETag（`W/` 前缀）；调用方只比较、不解析。文件不变时它保持不变。文件字节发生任何变化（包括截断或替换）时，强 ETag 都会变化。`If-None-Match` 等于当前 ETag 时返回 304，无正文，带 `ETag` 和 `Cache-Control: no-store`。

读取要求 Environment 的 Runtime 连接选择了[工作区读取 range 扩展](../../../docs/zh/runtime-protocol.md#workspace-read-range-extension)；其他连接在 Core 读取任何内容之前返回 503 `runtime_capability_unavailable`。Core 至多读取 200 MiB，按 1 MiB 窗口读取。ETag 由文件大小、修改时间、状态变更时间、设备和 inode 得出，`Last-Modified` 为修改时间。304 检查读取 1 字节。Runtime 报告状态变更时间时（Linux 和 macOS）ETag 为强 ETag。Windows Runtime 不报告该时间：ETag 为弱 ETag，保持大小并恢复修改时间的写入不改变它。每个窗口的身份必须与第一个窗口相同。否则 Core 关闭连接，正文短于 `Content-Length`；应丢弃。保持弱 ETag 身份不变的写入不会被检测到。

| 状态 | type / code | 情形 |
| --- | --- | --- |
| 400 | `invalid_request_error` | `path` 无效；`pending` 的 `openai_hosted` Environment，同列表 |
| 404 | `not_found_error` | Environment 不存在或属于其他范围；文件不存在、为目录或其他非普通条目，或 `path` 任一级为符号链接。从不跟随链接 |
| 409 | `conflict_error` | 未挂载任何 Session 的 Environment，同列表 |
| 405 | `unsupported_operation` | `GET` 以外的方法 |
| 413 | `request_too_large` | 文件大于 200 MiB |
| 503 | `execution_unavailable` | `none` Environment、Runtime 不可达、权限错误、第一个窗口读取期间文件变化，或超时：每次 Runtime 读取 12 秒、Core gateway 17 秒、整个请求 120 秒。同一 Runtime 连接上已有内容读取在途时也返回此错误，并带 `Retry-After: 1`；内容读取从不排队 |
| 503 | `runtime_capability_unavailable` | Runtime 连接未选择工作区读取 range 扩展 |

内容读取使用 Runtime 的普通读取容量，从不占用输出导出槽，因此不会延迟 Artifact 捕获。Turn 运行期间的读取针对该 Turn；Turn 在读取中途结束时，后续窗口失败，正文变短。空闲时的读取使用只读 preparation，并在读取期间持有 Session 的调度预约，与列表相同。

## 创建文件 {#create-a-file}

`POST /agents/environments/{environment_id}/files` 接受任一形式：

```json
{"type": "inline", "data": "<standard Base64>", "path": "/workspace/data/input.csv"}
{"type": "file_id", "file_id": "file-…", "path": "/workspace/data/input.csv"}
```

空 inline `data` 有效，会创建空文件。返回 201 和四个 EnvironmentFile 字段。`file_id` 指定同一项目的 [File](source-files.md)；Core 联系 Runtime 之前读取字节。

| 情况 | 结果 |
| --- | --- |
| 父目录不存在 | 创建为 mode 0700；文件为 mode 0600 |
| 父目录是指向工作区内目录的符号链接 | 跟随链接，在目标处创建文件 |
| 目标已存在为文件、符号链接或其他非目录条目 | 400 `environment.files paths must not traverse symlinks or overwrite existing files`。无变化 |
| 目标为已有目录 | 400 `file path conflicts with an existing environment file` |
| 父组件为普通文件，或符号链接指向工作区外 | 400 `invalid_request`，`Invalid resource identifier or request limits.` |
| `inline` 数据解码后超过 5 MiB | 在任何 Runtime 工作前返回 400 `environment.files[0].data exceeds the 5 MiB decoded limit`。恰好 5 MiB 接受 |
| `file_id` File 超过 50 MiB | 413 `request_too_large` |
| 请求体大于 50 MiB 的 Base64 形式加 16 KiB | 413 `request_too_large` |
| `path` 为相对路径、根本身、位于 `/workspace` 外、超过 4,096 字节、非 UTF-8，或包含反斜杠、NUL、CR、LF | 400 `environment.files[0].path must be an absolute POSIX path inside /workspace` |
| `path` 含空、`.` 或 `..` 组件 | 400 `environment.files[0].path cannot contain empty, . or .. path components` |
| 未知顶层字段 | 400 `Unknown parameter: '<field>'.`，`param` 为字段名。名称超过 256 字节或含不可打印字符时为 `Unknown parameter.`，`param` 为 null。仅报告正文首个未知字段 |
| 必需字段缺失或 null、使用另一形式字段、未知 `type` 或无效 Base64 | 400 `invalid_request` |
| 不存在或属于其他范围的 `file_id` | 404 `not_found_error` |

除表格明确指定代码外，400 错误的 type 和 code 为 `invalid_request_error`，`param` 为 null。已有目标不被替换：Runtime 写临时文件，通过硬链接发布，目标存在则失败。后续工具写入仍可修改所创建文件。

### 写入顺序与不确定结果 {#write-ordering-and-uncertain-outcomes}

- 发送任何字节之前，Core 在 Session 锁下记录写入。输入待处理、Turn 运行或较早写入未结算时，新写入返回 409 `turn_conflict`。未结算写入也使 Session 新消息返回 409。
- Runtime 在创建任何内容前根据摘要检查完整正文，因此不完整输入不创建内容。后续失败的写入可能留下新建空父目录。
- 仅 Runtime 的确定回执将写入结算为已提交或已拒绝。被拒绝写入不会发布目标文件，并释放 Session；新建的空父目录可能保留。确认在发布前发生的存储或配额耗尽返回 503，格式错误的输入和目标冲突仍保持原有错误。连接断开、请求超时或无回执时，返回 503，写入持续未结算，Core 重启后仍如此。Core 不重发，也无自动恢复，因此 Session 不再接受写入或消息。读取仍可用。
- 源 File 字节读取后，删除该 File 不影响副本。

## Artifact {#artifacts}

### 捕获 {#capture}

`openai_hosted` 或 `self_hosted` Environment 的 Turn 完成时，Core 复制 `/workspace/outputs/` 下所有普通文件，在完成 Turn 的同一事务发布副本。Artifact 的 `path` 为文件绝对工作区路径，例如 `/workspace/outputs/report.md`。失败与取消的 Turn 不发布内容。没有 `outputs/` 目录时无内容可捕获。

- `outputs/` 下任何符号链接根据其类型跳过：不跟随、打开或解析，不成为 Artifact。其余文件仍被捕获。
- 同一 Session 后续 Turn 仅在该路径没有剩余 Artifact，或字节（SHA-256）与该路径最新剩余 Artifact 不同时发布路径。最新按生产 Turn 顺序判断。未变路径保留已有 Artifact 与 ID。已发布 Artifact 不修改。
- 以下情况捕获失败，Turn 以 `artifact_capture_failed` 失败（请求取消时以 `cancelled` 结束）：`outputs` 不是目录（包括指向目录的符号链接）、条目是 FIFO、socket 或设备、复制过程文件大小或修改时间改变，或超限：4,096 个条目、目录深度 64、路径 4,096 字节。单个文件超过 500 MiB，或文件合计超过 500 MiB 时，Turn 改以 `artifact_too_large` 失败。

### 读取与删除 Artifact {#read-and-delete-artifacts}

| 操作 | 行为 |
| --- | --- |
| `GET /agents/sessions/{session_id}/artifacts` | 列出 Session 的 Artifact |
| `GET /agents/sessions/{session_id}/artifacts/{artifact_id}` | 返回 `id`、`object: "agent.session.artifact"`、`session_id`、`turn_id`、`environment_id`、`path`、`size_bytes` 和 `created_at`（发布时间，Unix 秒） |
| `GET /agents/sessions/{session_id}/artifacts/{artifact_id}/content` | 以 `application/octet-stream` 流式返回字节，以文件基本名作为附件文件名 |
| `DELETE /agents/sessions/{session_id}/artifacts/{artifact_id}` | 返回 `{"id": …, "object": "agent.session.artifact.deleted", "deleted": true}` |

- 无论 Environment 是否仍存在（包括过期后），均可读取。
- 删除 Artifact 不改变工作区文件。已进行的内容读取可以完成；后续读取返回 404。移除工作区文件不改变其 Artifact。
- 删除 Session 会删除其 Artifact。

列表参数：

| 参数 | 规则 |
| --- | --- |
| `order` | `desc`（默认）或 `asc`，按发布时间再按 ID |
| `after` | 此 Session 的 Artifact ID |
| `environment_id` | 仅返回该 Environment 产生的 Artifact。格式错误或未知 ID 返回空页；空值不筛选 |

`limit` 和游标错误遵循共享[列表规则](wire-semantics.md#lists)。响应为 `{"object": "list", "data": [...], "first_id", "last_id", "has_more"}`；空页 ID 为 null。先查询 Session，因此无论查询参数如何，不存在或属于其他范围的 Session 均返回 404。
