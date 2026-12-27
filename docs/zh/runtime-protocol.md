---
title: "Core–Runtime 协议"
source: docs/runtime-protocol.md
source_hash: a7069bcdf6b0e14f6ff253814c8fd1353bac9bbc2a5e5f2e00d9dfda8ae093c2
---

Core–Runtime 协议连接 Core 与 Runtime daemon，定义 daemon 连接上消息的含义和顺序。托管和自托管 Runtime 使用同一协议。

| Property | Value |
| --- | --- |
| 调用方 | Core 的 [gateway](https://github.com/MiniMax-AI/OpenAgentCore/tree/main/services/core/internal/runtimegateway) |
| 实现方 | 参考 Runtime 的 [dispatcher](https://github.com/MiniMax-AI/OpenAgentCore/tree/main/apps/daemon/internal/dispatch)。Harness 通过 [Harness 协议](../../contracts/agents-api/zh/harness-onboarding.md)接入，该协议负责 Runtime registry 后的 Executor 和 Turn 生命周期义务。 |
| 代码 | [`internal/agentdaemon/proto`](https://github.com/MiniMax-AI/OpenAgentCore/tree/main/internal/agentdaemon/proto)：wire 类型、限制和验证器仅定义一次，供两端共用，因此无需同步第二套 payload schema |
| 传输 | 通过 `/api/v1/agent-daemon/ws` 的 WebSocket 传输 JSON [envelope](#envelope-and-identity)。签发凭据和打开连接的 HTTP 路由见[机器连接 API](../../contracts/agents-api/zh/machine-api.md)。 |
| 版本规则 | `proto.Version` 精确匹配（[版本](#versioning)） |

连接帧受 `proto.MaxFrameBytes` 的 4 MiB 上限约束。Core 会完整记录传输范围内的事件，不截断 payload。普通 journal 批次最多包含 64 个事件、合计 1 MiB；更大的单个事件独立存储。每个 Turn 仍限制为 65,536 个事件和 32 MiB，并在限制之外预留一条终态记录。journal 失败会使 Turn 失败并保留已提交的 Items。`execution journal failed` 日志记录 Project、Session、Turn ID、追踪上下文、阶段、事件类型、字节数、journal 位置以及有限的失败分类或 SQLSTATE；不记录事件 payload 或原始错误文本。

命令输出按文本处理：`command_output.delta`、`tool_call.result` 的字符串值及 `tool_call.observation.output` 的字符串值将每个 NUL（U+0000）表示为四个可打印字符 `\x00`。Runtime 创建信封、最终 WebSocket 发送与 Core 日志入库应用同一条幂等规则，包括输出中嵌套的数组和对象。已有的字面反斜杠序列、对象键、命令参数、标识符和元数据保持不变。这使来自二进制的输出可读且可存入 PostgreSQL JSONB；此机制不用于二进制传输。

## 所有权与连接 {#ownership-and-connection}

| 参与方 | 拥有 | 绝不 |
| --- | --- | --- |
| Core | 持久化的 Session、Turn、input 和 Environment 记录、调度与协调 | 重连后重放 input、初始化、transfer 或未决 mutation |
| Runtime | 原生 Executor、活动 Turn、传输状态和清理责任，直到完成结算 | 因释放执行准入或关闭 Executor 而删除、暂停或回收沙箱；daemon 不是隔离边界（参见 [Runtime 与外层隔离](concepts.md#runtime-and-outer-isolation)） |
| 沙箱提供商 | 执行位置与外围计算资源 | 拥有 Executor 或 Turn |

Runtime 按以下顺序连接：

wire 版本为 [`proto.Version`](https://github.com/MiniMax-AI/OpenAgentCore/blob/main/internal/agentdaemon/proto/version.go)，独立于 heartbeat 报告的 Runtime 构建版本。Core 仅接受精确匹配，包括 patch 部分。不匹配时，在任何 dispatch 前返回 HTTP 426 `incompatible_version`；daemon 将其视为永久错误并停止重连。破坏性变更仍要求两端版本匹配。新增的传输能力可通过本文定义的显式、带版本的协商启用，无需改变基础 wire 版本。

- [机器连接 API](../../contracts/agents-api/zh/machine-api.md#credentials) 列出凭据类型。
- 凭据不得出现在 URL、payload 日志或 trace 中。
- 立即发送第一个 heartbeat，之后按 bootstrap 返回的间隔发送。每个 heartbeat 声明 `supported_agent_kinds`、其可用性和[能力](#capability-declarations)。第一个 heartbeat 之前能力未知；heartbeat 中缺失的 kind 视为未声明。两者都不允许推断。
- Heartbeat 仅证明存活，不证明执行进度，也不充当此前消息的回执。
- Runtime 每 15 秒发送标准 WebSocket Ping，并要求在 60 秒内收到入站消息或 Pong。仅本地写入成功不足以证明经过代理仍能到达 Core。读取截止时间到期会关闭连接并进入常规断连清理；它不是 Turn 总时长限制，也不授权重放执行。Core 记录传输故障类别及 WebSocket 关闭码，不记录对端提供的关闭文本或帧内容。

每条物理连接拥有新的路由、admission handle 和传输状态。同一设备的新连接替代旧连接：Core 移除旧 Run 路由，新连接不继承这些状态。有效凭据和连接不授权选择其他 Environment 绑定。

## 版本 {#versioning}

wire 版本为 [`proto.Version`](https://github.com/MiniMax-AI/OpenAgentCore/blob/main/internal/agentdaemon/proto/version.go)，独立于 Runtime 构建版本。Core 仅接受精确匹配，包括 patch 部分。不匹配时，在任何 dispatch 前返回 HTTP 426 `incompatible_version`；daemon 将其视为永久错误并停止重连。应一起部署版本匹配的两端；payload 或其语义的任何变更都会改变 `proto.Version`。两端在 upgrade 中协商的可选扩展（例如 [工作区读取 range 扩展](#workspace-read-range-extension)）只为选择它的连接增加行为，并保持 `proto.Version` 不变。

## 能力声明 {#capability-declarations}

[`inbound.go`](https://github.com/MiniMax-AI/OpenAgentCore/blob/main/internal/agentdaemon/proto/inbound.go) 中的 `AgentKindCapabilities` 描述一个 Runtime 与 Harness 组合，独立于 `available`。它以 Harness 声明的能力为起点，即其最大能力范围，发现过程只会把它收窄到该安装已验证的范围。每个字段都是 `CapabilitySupport`：支持或不支持。零值表示未指定且无效，即使 Harness 不可用也如此。注册在修改 registry 前验证完整声明；不存在隐含的基础 descriptor。

wire 上每个字段都是 JSON boolean，所有字段都必须出现，包括 `false`。不完整声明编码失败。解码拒绝省略、null、无效和未知字段，以及缺失的 capability 对象。无效 heartbeat 会清空连接的 admission snapshot 并关闭 transport；这不证明原生完成或取消结果。

每个已准入的 Executor 和 Turn 保留准入时的声明。后续 heartbeat 不能给已有 owner 增加操作。可选操作在任何原生调用前检查此快照；存在 Go interface 不代表支持。已声明操作返回 `agent.ErrUnsupportedOperation` 属于契约违规，与不可用、原生调用失败或不确定写入不同。不确定操作保留回执与所有权，绝不自动重放。工作区支持包括公共 Runtime 工作区实现，因此原生 adapter 不支持的 workspace 方法不会禁用该组合。

新增字段要求每个生产声明都作出明确决定。契约测试为注册、wire 往返和持久化 boolean 投影逐一枚举字段；共享测试 fixture 单独列出字段，不为未来字段提供默认值。[Harness 协议](../../contracts/agents-api/zh/harness-onboarding.md#register-the-adapter)负责各声明的 adapter 侧规则。

声明描述 Runtime 能做什么。Core 仅在 Harness 的声明也准入时准入公开功能，并在设备选择及领取 Turn 前的最终检查中检查选定设备的声明：

| 能力 | Core 何时要求 |
| --- | --- |
| `streaming`, `durable_turns`, `durable_input_receipts`, `preparation`, `execution_controls`, `tool_observations` | 始终要求，适用于该 Harness 上每次执行（`available` 为 true） |
| `environment_none` | Environment 类型为 `none` |
| `local_environment`, `workspace_read_preparation`, `workspace_output_export` | Environment 类型为 `openai_hosted` 或 `self_hosted` |
| `workspace_read_preparation` | 空闲 Files 目录读取需要只读 preparation |
| `native_session_recovery` | Session 已启动过 Turn，但未记录原生 Session ID |
| `retained_native_history` | Environment 使用外部工作区绑定；提供商自有磁盘不要求此能力 |
| `structured_output` 和 `message_items` | Agent 请求 `json_schema` 输出。声明 `message_items` 的 Runtime 会给文本 delta 标注原生 item ID，并通过 `output_message` frame 报告消息开始、完成、phase 和完成文本 |
| `subagent_observations` | `multi_agent.enabled` 为 true |
| `subagent_control` | `multi_agent.enabled` 为 false |
| `tool_search` | Agent 启用 tool search 或延迟 function 加载 |
| `function_tools` | Agent 声明 function tool |
| `message_images`, `function_result_images` | 消息或 function result 携带图像 |
| `mcp_http_tools`, `mcp_http_required`, `mcp_http_bearer_auth` | Agent 声明 MCP server（HTTP 或 stdio）；其中一个为 `required`；其中一个选用了 Vault 凭据 |

`retained_native_history` 表示 Runtime 与 Harness 组合可在确认原生进程关闭后，从私有持久状态重新打开同一个原生 Session。它不保证恢复进程内存、后台进程或外部连接。所选文件系统还必须独立提供持久存储。Core 根据旧设备已持久化的声明判断能否释放计算而不终结 Session，并在准入执行前验证新 Runtime。原生历史缺失或无效时明确失败，绝不授权新建原生会话或重放此前输入。

Core 使用 `SessionStateKey(session_id)` 派生 `agent_state_key`：固定的 `agents-api-` 前缀加 Session ID。Runtime 的专属 Environment 绑定使用同一定义。该命名空间标识原生历史，包含记录绝对路径的索引，不随产品名称或通信版本变化。

Core 对 `usage` 和 `resume` 没有准入规则。

## Envelope 与身份 {#envelope-and-identity}

每个数据 frame 都是一个 JSON [`Envelope`](https://github.com/MiniMax-AI/OpenAgentCore/blob/main/internal/agentdaemon/proto/envelope.go)：`type`、随类型变化的 `id`、类型化 `payload` 和可选 W3C `trace`。trace 仅用于诊断关联；trace 数据缺失或无效时创建本地 trace，不改变所有权。不要将 trace ID 用作 request ID。

| 身份 | 范围与含义 |
| --- | --- |
| Device ID 和连接 | 经认证的 Runtime 路由与连接所有权 |
| Environment ID | Runtime 在其生命周期内绑定的 Environment 与工作区；`runtime_prepare` 和 `workspace_write` 中为规范 UUID |
| Session ID | Core 拥有的、一次 `execution_prepare` 中配置的身份；绑定了 Environment 的 Runtime 一次只服务一个 Session |
| Executor ID | Runtime 拥有的原生资源，可在配置相同的已结算 Turn 之间保留，其 Harness 声明可变的 `turn` 设置除外 |
| Preparation request ID | prepare、start、release 和 status 的 `Envelope.id`；与 Run 不同 |
| Admission handle | Runtime 生成的预约，仅在接受它的连接上有效 |
| Run ID | 一次执行尝试；输出、取消、活动输入和 function 的 `Envelope.id` |
| Delivery ID / input ID / call ID | 分别标识 resolve 尝试、活动输入回执与原生 function；不能互换 |
| Transfer ID / suspension ID | 连接本地传输关联 / 持久化 suspension 尝试的 fencing |

取消和 function-result 确认使用 Run ID，并匹配 delivery ID。缺少必需关联的回复不能证明已接受。

## 消息族 {#message-families}

链接的源文件定义必需字段、验证器、限制和有限错误类别。

| Core → Runtime | Runtime → Core | 定义 |
| --- | --- | --- |
| `runtime_prepare` | `runtime_prepare_result` | [初始化与能力传输](https://github.com/MiniMax-AI/OpenAgentCore/blob/main/internal/agentdaemon/proto/runtime_prepare.go) |
| `execution_prepare`, `execution_start`, `execution_release` | `preparation_status` | [执行准入](https://github.com/MiniMax-AI/OpenAgentCore/blob/main/internal/agentdaemon/proto/preparation.go) |
| `prompt_cancel` | `delta`, `reasoning`, `output_message`, `tool_call`, `command_output`, `usage`, `error`, `done`, `heartbeat`, `interaction_decision_ack` | [请求](https://github.com/MiniMax-AI/OpenAgentCore/blob/main/internal/agentdaemon/proto/outbound.go)、[事件与能力](https://github.com/MiniMax-AI/OpenAgentCore/blob/main/internal/agentdaemon/proto/inbound.go) |
| `prompt_steer` | `prompt_steer_ack` | [活动输入回执](https://github.com/MiniMax-AI/OpenAgentCore/blob/main/internal/agentdaemon/proto/steering.go) |
| `function_result` | `function_call`, `function_call_withdrawn`, `interaction_decision_ack` | [Function 调用](https://github.com/MiniMax-AI/OpenAgentCore/blob/main/internal/agentdaemon/proto/functions.go) |
| `workspace_read`, `workspace_write`, `workspace_export` | 对应的 `*_result` | [读取](https://github.com/MiniMax-AI/OpenAgentCore/blob/main/internal/agentdaemon/proto/workspace_read.go)、[写入](https://github.com/MiniMax-AI/OpenAgentCore/blob/main/internal/agentdaemon/proto/workspace_write.go)、[导出](https://github.com/MiniMax-AI/OpenAgentCore/blob/main/internal/agentdaemon/proto/workspace_export.go) |
| `environment_quiesce`, `environment_resume` | `environment_quiesced`, `environment_resumed` | [暂停 fencing](https://github.com/MiniMax-AI/OpenAgentCore/blob/main/internal/agentdaemon/proto/suspend.go) |
| 无 | `subagent_identity`, `subagent_lifecycle`, `subagent_turn`, `subagent_item`, `subagent_coordination` | [Subagent 观察](https://github.com/MiniMax-AI/OpenAgentCore/blob/main/internal/agentdaemon/proto/subagents.go) |

初始、已准备和活动输入使用同一[有序 MessageInput](https://github.com/MiniMax-AI/OpenAgentCore/blob/main/internal/agentdaemon/proto/message_input.go)。Adapter 保留消息与内容顺序，并明确拒绝不支持的内容；仅文本 transport 拒绝图像内容而不丢弃它。[消息输入契约](../../contracts/agents-api/zh/message-content.md)负责公开图像 profile、空白规则和各 Harness 的原生转换。

Run 的 adapter 按以下顺序报告 Subagent：先发送带已验证原生身份的 `subagent_identity`，再为每个 child 拥有的 Turn 发送 `subagent_turn`（先 active，再终态快照），其间发送 `subagent_item` 快照。`subagent_lifecycle` 报告成功的原生效果，例如重新打开，绝不表示任务完成或断连。`subagent_coordination` 以通用词汇报告原生协调操作，对 root 直接发送，或作为 `subagent_item` 的 payload 发送。每个 payload 的范围由已认证的 Run envelope 决定，只携带原生标识；所有公开资源 ID 由 Core 拥有。只有声明 `subagent_observations` 的 adapter 才发送这些消息。

Subagent 发起调用时，`function_call` 携带 `native_id` 和 `turn_id`，含义与 `subagent_turn` 中相同；Run 自身发起的调用两者均为空。Adapter 在调用之前发送该子级的 `subagent_identity` 和 `subagent_turn`，Core 用同一个 `call_id` 的 `function_result` 作答。

`function_call_withdrawn` 携带某个 `function_call` 的 `call_id`、`native_id` 和 `turn_id`，表示原生 Harness 永远不会为它应用结果，例如 Codex Subagent 的 Turn 已结束且原生丢弃了其请求。Core 不再要求回答该调用，并拒绝之后为它提交的结果。adapter 以 `not_pending` 确认已在传输中的 `function_result`，Core 随后等待撤回或 Turn 结束，既不让 Turn 失败，也不重发该结果。

`reasoning` frame 按原生 `id` 报告 Run 的一个原生推理 item。状态为 `in_progress` 的 frame 在 `delta` 中携带原生部分 `index` 的下一段文本，`index` 从 0 开始，取当前部分或下一个部分；状态为 `completed` 的 frame 结束该 item 且不带文本。适配器不上报没有文本的推理，并且只有 `execution_controls` 设置了推理摘要时，才发送 `reasoning` frame 或 `reasoning` Subagent Item 快照。文本内容见 [OpenAI 兼容性](../../contracts/agents-api/zh/index.md#differences-from-openai)。

Usage frame 和最终 usage snapshot 都携带当前执行的累计测量，替换之前的快照；不要相加。缺失的测量表示未知，不是零。

## 准备与执行顺序 {#preparation-and-execution-order}

无论托管还是用户自有环境，每条连接都通过 `runtime_prepare` 初始化 Environment；[Environment 契约](../../contracts/agents-api/zh/environments.md#runtime-capability-preparation)负责准备内容和时机。文件或 archive 通过一次 transfer 传输，流程如下。

```mermaid
sequenceDiagram
    participant C as Core
    participant R as Runtime
    C->>R: runtime_prepare begin (budget_ms)
    R-->>C: runtime_prepare_result ready
    loop each chunk
        C->>R: runtime_prepare chunk (offset)
        R-->>C: runtime_prepare_result received (offset)
    end
    C->>R: runtime_prepare commit
    R-->>C: runtime_prepare_result completed
```

初始化和终结阶段使用不含文件数据的类型化 header。每个 `begin` 携带 `budget_ms`，表示 Core 所拥有的初始化预算剩余毫秒数；chunk 和 commit 不携带该字段。Runtime 从收到 `begin` 起执行此相对预算，Core 的等待不超过原操作期限。`begin`–`commit` 暂存阶段另有独立限制；应用已提交操作及等待 `completed` 使用剩余初始化预算，不受暂存限制约束。应用前到期会拒绝传输；应用中到期则在本地变更停止后报告 `unknown`，绝不授权重放。Runtime 已应用的操作，其终态 `completed`、`failed` 或 `unknown` 结果携带 `duration_ms`，即 Runtime 测得的从开始应用到得出结果的时间；其他结果不携带，它也不增加命令文本、路径或输出。使用共享 validator 验证预期结果、offset、size、duration 和有限错误 code。每条连接允许一个 transfer。chunk 回执确认暂存字节，不确认安装；完成的 commit 确认该操作，不证明后续 Turn 已运行。

执行 Turn 流程如下。Core 在发送 `execution_prepare` 之前订阅 preparation status，在发送 `execution_start` 之前订阅 Run，因为输出可能与 status 竞争。

```mermaid
sequenceDiagram
    participant C as Core
    participant R as Runtime
    participant H as Harness adapter
    Note over C: Subscribe to preparation status
    C->>R: execution_prepare (Session configuration, no Run input)
    alt new Executor
        R-->>C: preparation_status preparing
        R->>H: ExecutorFactory
        R-->>C: preparation_status ready (Executor ID, handle, revision, expiry)
    else reused healthy Executor
        R-->>C: preparation_status ready
    end
    alt abandon before start
        C->>R: execution_release
        R-->>C: preparation_status released
    else start
        Note over C: Subscribe to the Run
        C->>R: execution_start (Executor ID, handle, Run ID, input)
        R-->>C: preparation_status starting
        R->>H: StartTurn
        R-->>C: preparation_status started
        loop until a native terminal outcome
            R-->>C: delta, tool_call, usage, error
        end
        alt Run ends
            R-->>C: done
        else cancel during the Run
            C->>R: prompt_cancel
            R-->>C: interaction_decision_ack
        end
    end
```

- `preparing` 表示 Runtime 拥有 preparation。`ready` 提供 Executor ID、admission handle、revision 和 expiry。两者都不提交用户输入。
- 有效的 `execution_start` 将预约转移一次。`started` 确认转移给 Turn，不确认完成。
- 消费 Run 事件，直到原生终结结果或观测丢失。执行 error 后跟随 `done`，关闭流；之前的 error 仍属于结果的一部分。
- start 前放弃时发送 `execution_release`。所有权转给 Run 后使用 `prompt_cancel`；释放旧 handle 不能取消后继 Turn。

preparation 预约每个 Turn 的准入，而不是新 Executor。它携带明确 Session 身份和不可变配置，不包含模型输入或 Run ID。新请求返回连接本地 handle 与所属 Executor ID；复用健康 Executor 时直接返回 `ready`，无需原生 preparation。每个 handle 的 revision 决定 status 观测顺序：忽略旧的或重复的 revision，不将 status 应用于其他 handle。admission 按下列状态转移。`rejected` 控制操作携带 `operation` 和 error code，不替代 handle 的当前 revision。释放 admission 仅放弃该 admission；不关闭 Session 的空闲 Executor，也不取消后续 Turn。

```mermaid
stateDiagram-v2
    direction LR
    [*] --> preparing: execution_prepare
    [*] --> ready: reused Executor
    preparing --> ready
    ready --> starting: execution_start
    starting --> started
    starting --> failed
    preparing --> released: execution_release
    ready --> released: execution_release
    preparing --> expired
    ready --> expired
    preparing --> failed
    ready --> failed
```

一次只服务一个 Session：绑定了 Environment 的 Runtime 只服务一个 Session，每个 `execution_prepare` 指明该 Session。未绑定 Environment 的 Runtime，例如 `environment: none` Session 的服务端宿主，在其容量内并发服务多个 Session，从不切换。若另一个 Session 的 Executor 正在 preparing、已 admitted 或正在运行，该 prepare 以 `resource_unavailable` 拒绝。否则新 Executor 的 preparation 先关闭其他 Session 的 Executor，等待每次关闭确认，删除其他所有 Session 的原生状态，然后才启动 Harness；关闭未确认时 preparation 失败，状态保留。只读工作区 preparation 不启动 Harness，也从不切换 Session。

preparation 和 start 在 receive loop 与 router lock 之外运行。admission 在固定截止时间到期，重试不延长该时间；到期不解除 Runtime 完成清理结算的义务。Runtime 分别限制活动 preparation、execution 和保留的空闲资源，关闭中或不确定资源持续计入限制，直到清理成功。明确的 `execution_prepare` 拒绝若为 `preparation_capacity`，会让排队 Turn 保持未领取，供 Worker 重试，包括清理占用容量的情况；其他错误或不确定交付都不授权重放。Runtime 保留有限数量的 admission 记录，旧 handle 不会消耗替代项的 admission。这些记录仅属于连接，不是持久化输入重放。

Executor 空闲到期属于 Runtime 资源策略，与 Core 的活动 Turn 并发限制独立。关闭时 Runtime 关闭活动和空闲 Executor，保留关闭失败的目标，并允许稍后串行重试。普通断连会关闭失败的 transport 并保留原 router，直到 shutdown 成功；等待超时或清理失败不授权重连，进程 shutdown 继续等待，不丢弃自己拥有的原生资源。对于 Runtime 初始化，shutdown 会等待同步 apply 操作和回执发送结束后才释放连接；`unknown` 结果仍是不确定结果，并阻止该 Router 上的后续准备，但本地变更停止后不再阻止重连。Core 保留失败的初始化状态，绝不重放初始化。工作区操作在跨 Turn 和 Executor 关闭后仍保留绑定与结算规则。

挂起先关闭准入、排空已接纳工作与回执，同时保留已结算的空闲 Executor，随后才确认 `environment_quiesced`。活动、准备中、失效或其他未结算的所有者会阻止挂起。整个挂起期间停止空闲到期计时并隔离其回调；精确匹配且已认证的 `environment_resume` 为同一批所有者恢复一个新的空闲计时间隔。只有这种计划性重连跨 socket 保留 Router 与原生所有者；普通断连、shutdown 和连接生命周期取消仍要求确认清理完成。排空失败后，准入保持关闭直到 shutdown。恢复后的准备仍检查相同的原生身份与不可变配置，包括凭据冲突；绝不静默替换配置冲突的驻留 Executor。沙箱提供商仍负责其 checkpoint 实现的文件系统刷新和计算停止保证；Runtime 静止本身既不证明这些保证，也不证明原生 RAM 或外部网络连接已恢复。

### 执行配置 {#execution-configuration}

`execution_prepare` 的配置携带 Core 为各 Run 设置的显式启用项：

| 字段 | Core 设置方式 |
| --- | --- |
| `turn` | 始终设置：根 Turn 的 `model`，以及 Agent 设置时的 `reasoning_effort` 和非 `auto` 的 `service_tier`，`review` 为 `auto_review` 时还有 `review`。已保留的 Executor 只接受其 Harness 声明可变的 `turn` 设置发生变化；其他差异一律为 `configuration_conflict`。只读工作区 preparation 发送空的 `turn` |
| `agent_options` | 始终设置 Agent 的 `system_prompt`；Session 冻结了模型提供商时设置 `model_provider`；Agent 设置 `x_agents_core.harness_config` 时设置 `harness_config`。Core 不发送其他键；Runtime 在准备之前以 `unsupported_configuration` 拒绝任何其他键 |
| `execution_controls` | 始终设置：解析后的 text verbosity（默认 `medium`），以及 Agent 设置的每个选项，包括 web search（mode、`context_size`、`allowed_domains`、`location`）、programmatic tool calling、reasoning summary，以及 `json_schema` 输出格式。Core 在创建或更新 Session 时以及分发前，按 Harness 声明校验这些值和 Session 的 turn 设置；原生选项名称属于适配器 |
| `observe_subagent_identities`, `disable_subagents` | 根据 Agent 的 `multi_agent.enabled` 设置 |
| `disable_execution_environment` | Environment 类型为 `none` 时设置 |
| `local_environment` | 为 `openai_hosted` 和 `self_hosted` 设置，包含精确的 Environment 绑定。请求不携带 working directory；Runtime 按自身绑定检查 `workspace_directory` |
| `require_existing_native_session` | 需要恢复原生 Session 时设置 |

执行配置必须且只能包含 `local_environment` 和 `disable_execution_environment` 之一；两者都缺失或同时存在时，`execution_prepare` 以 `unsupported_configuration` 拒绝。

未携带显式启用项的请求保留未启用时的 frame 和字段。只要 adapter 映射了原生工具，`tool_call` frame 就携带与 engine 无关的 `observation`。

## 执行事件流控 {#execution-event-flow-control}

本可选扩展保持基础 wire 协议为 `0.21.0`。支持流控的 Runtime 在经过认证的 WebSocket upgrade 中发送且仅发送一个 `X-Oac-Execution-Flow: credit-v1` header。Core 在 101 响应中返回同一 header 表示选择；两端在该物理连接内固定选择结果。缺少请求声明或响应选择时，明确使用基础协议，不发送事件额度消息，也不等待额度。未知、空值或重复声明返回 HTTP 400；响应选择无效属于永久握手失败。重连时重新协商。只有选择该扩展的连接才启用流控。未选择该扩展的连接保持 256 帧订阅上限和溢出行为。

事件流协商仅适用于基础 wire version 相同（`0.21.0`）的双方。部署匹配的 Core 与 Runtime 构建。缺少流控协商仅影响这个可选传输扩展，不允许旧基础协议建立连接。

选择事件额度后，每个 `execution_start` 为一个 Run 打开连接内窗口：最多 256 条未消费执行帧和 4 MiB + 64 字节的计量存储（保证最大合法 wire 帧仍可容纳）。同一活动 Run 的重复 start 不重置额度。Runtime transport 每条连接最多接纳 1024 个活动窗口；终结 `done` 或 `execution_events_stop` 释放窗口。共享的[流控定义](../../internal/agentdaemon/proto/event_flow.go)声明覆盖的帧类型和字节算法，包括规范化 JSON wire 编码及 envelope 元数据。所有覆盖帧，包括 `error`、`done`、function call 和输入回执，进入共享 socket writer 前都消耗额度。阻塞的生产者只暂停自己的 Run；heartbeat、preparation status 以及取消/function-result 应用回执保持独立。

Core 处理一条帧后，发送带 Run ID 及累计 `count`、`bytes` 的 `execution_events_ack`。重复确认不增加额度；倒退或超前的值终止连接。确认只代表 transport 已消费，不代表 journal 已提交或原生执行成功。Core 仍须具备有序 journal 与终结回执才能完成 Turn。因此数据库暂停会暂停事件生产，而不是使订阅溢出。Core 拒绝超出任一窗口上限的生产者，并保留流不完整结果。

Core 离开 delivery 时，发送带 Run ID 的 `execution_events_stop`，释放等待额度的生产者。该消息停止事件投递，不停止原生执行；取消仍遵循独立的应用回执契约。连接关闭和调用方取消也会释放额度等待。窗口与额度不跨重连保留，也不授权重放。Core 仅向已选择事件额度的连接发送 ACK/STOP，包括归档后正在排空的精确 Run。即时输入回执在共享控制循环之外发送，最多并发 64 个发送任务，生命周期可被 shutdown 中断；超过容量的回执任务会被拒绝，不阻塞其他控制消息。

## 活动输入回执 {#active-input-receipts}

Core 通过 `prompt_steer` 交付活动输入，每个 Run 一次交付一个输入，并等待回执后再发送下一个。

| 阶段 | 定时器 |
| --- | --- |
| 原生写入 | Runtime 将 adapter 原生写入限制为 10 秒；写入完成后停止计时 |
| `written` 确认 | Core 从交付开始最多等待 30 秒取得 `written`；否则输入结果未知 |
| 回执发送 | 输入回执在 Run/连接生命周期内等待事件额度；shutdown、STOP 或连接关闭会终止等待 |
| 原生接受 | `accepted` 在 Turn 生命周期内到达，不自动重新交付 |
| Done | Runtime 在原生 Turn 结算完成、且正在处理的输入的回执发送结束后才发送 `done`；原生写入仍有时间限制，回执投递遵循事件流量控制 |

```mermaid
sequenceDiagram
    participant C as Core
    participant R as Runtime
    participant H as Harness adapter
    C->>R: prompt_steer
    Note over C,R: written wait limit, from delivery
    R->>H: SteerWithReceipt
    Note over R,H: native write limit
    H-->>R: write complete
    Note over R,C: receipt send limit
    R-->>C: prompt_steer_ack written
    H-->>R: native application receipt
    Note over R,C: receipt send limit
    R-->>C: prompt_steer_ack accepted
    R-->>C: done after Turn settlement
```

`accepted` 在 Turn 生命周期内到达，不自动重新交付。Runtime 在原生 Turn 结算完成、且正在处理的输入的回执发送结束后才发送 `done`；该输入受原生写入与回执发送限制约束。限制数值见[超时与限制](#timeouts-and-limits)。

`written` 和发送失败都不会推进 Core 的 input cursor。取消发出后，即使输入先变为未知，终结结果也由取消回执负责；取消确认限制到期仍无确认时，Core 记录 `cancel_unconfirmed`。未发出 `done` 时，取消回执携带已停止 Turn 的已确认 continuity snapshot。

## 每类确认所证明的事实 {#what-each-acknowledgement-proves}

| 观测 | 已证明事实 |
| --- | --- |
| Core gateway `Send` 返回 nil | envelope 进入本地发送队列 |
| Runtime transport `Send` 返回 nil | WebSocket 写入在本地完成 |
| Transfer `received`、活动输入 `written` | 定义的接收或写入阶段已发生；原生执行或消费未确认 |
| Preparation `preparing` / `ready` | 准备已接受 / 预约已就绪，尚未提交 Run 输入 |
| Preparation `started` | 准入已转移到指定 Turn |
| 活动输入 `accepted` | adapter 按其声明的回执语义确认原生消费 |
| `interaction_decision_ack.applied=true` | 指定操作已结算；取消还要求原生结算 |
| `done` 和之前的执行事件 | 执行流以观测到的结果完成 |

不存在适用于每个 envelope 的通用回执。发送成功不证明对端已收到、接受或完成请求。进程退出、stop signal 或本地 context 取消不证明取消完成。`done` frame 也可能关闭已结算的取消流；它不覆盖取消回执，也不意味着成功。没有发布 `done` 时，取消回执仍可在 `outcome` 中保留部分内容、原生身份和 usage。无法取得结算结果时，状态继续为失败或未知，不会变为 `applied=true`。

## 故障、重试与清理 {#failures-retries-and-cleanup}

transport 与 execution 结果分开。Core 唯一 Run 订阅入口是 `SubscribeDurable`；事件 channel 关闭时检查 `Subscription.Err()`。断连与 subscriber overflow 以明确 observation error 关闭订阅，不虚构 `error` 或 `done`。Core 保留持久事实，并依据已确认事实协调。Runtime 保留清理所有权，直到原生工作、输入回执、function 结果和子任务工作都结算完成。

公开 Turn 状态是独立投影。[`execution/delivery.go`](https://github.com/MiniMax-AI/OpenAgentCore/blob/main/services/core/internal/execution/delivery.go) 将不成功的编排尝试记录为 `failed`，包括未确认发送后的 `delivery_unknown` 和订阅失败后的 `event_stream_incomplete`；关闭的订阅可以用 `event_stream_incomplete` 替换发送原因。两者都表示原生效果未知：公开 `failed` 状态不证明 Harness 失败、没有产生副作用或清理已完成。应区分观测原因与原生证据。

| 条件 | 责任 |
| --- | --- |
| 不支持的能力或无效绑定 | 在开始操作前拒绝；不选择其他 Harness |
| 已确认准备或执行失败 | 保留有限错误类别和已观测结果；Runtime 结算自己的资源 |
| dispatch 后截止时间到达或连接丢失 | 除非应用回执另有证明，效果未知；不转换为执行失败 |
| 重连 | 重新建立 transport 和能力声明；不重放输入、初始化、传输或未决修改 |
| 重复 preparation 或 start | 应用连接本地身份与 fingerprint 规则；冲突请求被拒绝，旧 handle 不能启动替代工作 |
| 重复 input、function result 或 decision | 应用对应消息族的回执身份和冲突规则；不存在 transport 全局去重或 exactly-once 保证 |
| 清理失败 | 保留资源所有权，报告清理未确认；等待方超时不使资源可复用 |
| 取消回执丢失 | 取消可能已经发生；缺失回执既不证明成功，也不授权另一次执行 |

仅重试其自身契约规定可安全重试的操作。已退出使用的 preparation request ID 最终可能分配新 handle，因此 request ID 不是持久化 idempotency key。恢复原生 Session 是带有已验证身份的显式操作，不是 socket 故障的响应。临时连接错误允许重连；认证或版本拒绝需要运维纠正。Executor 清理与沙箱提供商已确认的计算资源回收独立。

## 原生故障分类 {#native-failure-classification}

adapter 可以给 Run 的 `error` frame 添加 `code` 和 `http_status`。它们是可选的中性元数据，不是终结事件；frame 文本、Usage、`done`、原生 Session 身份和取消回执保持原顺序与含义。

接受的 code 为 `authentication_error`、`rate_limit_exceeded`、`usage_limit_exceeded`、`server_overloaded`、`server_error`、`invalid_request`、`resource_not_found`、`request_timeout`、`context_length_exceeded`、`cyber_policy`、`provider_billing_unavailable`、`incomplete_response` 和 `connection_failed`（[`engine_failure.go`](https://github.com/MiniMax-AI/OpenAgentCore/blob/main/internal/agentdaemon/proto/engine_failure.go)）。`connection_failed` 保留 100 到 599 的整数 `http_status`；402 归一为 `provider_billing_unavailable`，此分类仅保留状态 402。它表示模型端点的计费拒绝，不代表应用用户余额不足，也不授权自动重试。其他 status 都丢弃。值缺失、格式错误或未知时保持未分类错误，不丢弃 Usage 或 `done`。

Core 在 Turn outcome 中将接受的值保存为 `engine_error_code` 和 `engine_http_status`。同一 Turn 内，后续有效分类会替换此前分类及其状态码；未分类的 error frame 不会清空它们。分类不会沿用到其他 Turn。可选 `upstream_request_id` 仅接受 UUID，并私有保存为 `engine_request_id`；不得进入 Project 诊断、公开 Session/Turn 响应或 SSE。分类从属于终结状态和 Core 的 `error_code`：不能将已完成或已取消 Turn 变成失败、隐藏不完整事件流，或覆盖持久化或取消回执失败。正常 delivery 和 terminal journal draining 使用同一提取逻辑。[Session 诊断](../../contracts/agents-api/zh/session-diagnostics.md)仅为 Core error 为 `engine_failed` 的失败 Turn 暴露类别。[Codex](https://github.com/MiniMax-AI/OpenAgentCore/blob/main/services/core/deploy/codex/README.md) 和 [Claude Code](https://github.com/MiniMax-AI/OpenAgentCore/blob/main/services/core/deploy/claude/README.md) adapter 指南给出各 Harness 的映射；adapter 根据结构化 Harness 错误及模型提供商 JSON 错误体中受支持的 `error.code` 或 `error.type` 分类，不依据任意错误文字。仅 Codex 在结构化信息缺失或为 `other` 时识别准确的终态 HTTP 402 封装；严格边界见该适配器指南。

`incomplete_response` 表示适配器观察到原生终止序列缺少预期响应或后续动作，不代表业务交付验收。Core 保留此分类，并在配置的 Turn 重试预算内最多自动续跑一次；取消与最新 Turn 检查仍然生效。续跑要求 Harness 先检查已有结果，避免重复已完成的副作用；外部操作仍需应用自行实现幂等。Codex 检测状态为 completed、最后一个去重后的已完成根条目为 reasoning、且没有非空 `final_answer` 或未标注 phase 的助手消息 的 Turn；早期 commentary 不能满足该检查。隐藏的 reasoning 仍被观察。未知末尾类型、仅工具完成和普通空完成不会触发此规则。

## 工作区操作 {#workspace-operations}

无需运行 Turn 的工作区读取使用只读 preparation profile：带 `workspace_read_only` 的 `execution_prepare`，要求 `workspace_read_preparation` 能力。仅接受绑定的 Environment 和 resource 身份；不包含 execution option、model 与 MCP 凭据、原生 Session continuation、model 或 tool 输入，owner 拒绝 `execution_start`。Runtime 从绑定的本地工作区提供读取，不启动 Harness 进程。profile 在 Runtime 放弃该 preparation 的所有权后发布 `released`；旧 status snapshot 不发布成功。release 请求、HTTP 断连或远端 socket 关闭本身都不确认释放。

`workspace_read` 在同一已认证设备连接上，针对现有 preparation handle 或它已转移给的 Run，使用精确冻结的 Environment 身份；调用方不能提供 socket、凭据或 workspace root。`operation: directory` 列出一个 workspace 相对目录（空路径选择根目录），字节与条目限制互斥。结果携带有限数量的单路径组件 UTF-8 名称，并包含 entry kind、普通文件大小和明确截断信息；仅在目录访问与 handle 清理结算后返回。此层没有快照、递归或分页。字节读取与目录读取共享目标检查、关联、容量和保留的操作等待。被拒绝的结果携带 `invalid_request`、`resource_unavailable`、`read_capacity`、`not_found` 和 `permission_denied` 之一；路径不存在、是普通文件或符号链接的目录读取携带 `not_directory`。

### 工作区读取 range 扩展 {#workspace-read-range-extension}

本可选连接扩展 `workspace-read-range-v1` 保持 `proto.Version` 不变。支持它的 Runtime 在经过认证的 WebSocket upgrade 中发送且仅发送一个 `X-Oac-Workspace-Read: range-v1` header。Core 在 101 响应中返回同一 header 表示选择；两端在该物理连接内固定选择结果，在计划内重连中保留 dispatcher 的 Runtime 采用新连接的选择。缺少请求声明或响应选择时，明确使用基础字节读取。未知、空值或重复声明返回 HTTP 400；响应选择无效属于永久握手失败。重连时重新协商。

在选择了该扩展的连接上，字节读取可带 `offset`（0 到 200 MiB），完成的字节读取带 `file`：已打开文件的 `size_bytes`、`modified_unix_ns`、`changed_unix_ns`、`device` 和 `inode`。`changed_unix_ns` 是状态变更时间（`st_ctim`），每次写入和时间戳更新都会推进它，且任何进程都无法将其改回；Linux 或 macOS Runtime 报告它，Windows Runtime 省略它，因为在 Windows 上有写权限的进程可以设置变更时间。Runtime 对路径的每一级做不跟随链接的 stat，因此任一级为符号链接、目录或其他非普通条目时都按 `not_found` 处理；它以不跟随链接的方式打开文件，从已打开的描述符取得身份，读取窗口后再次对描述符 stat。身份变化或窗口不足时以 `file_changed` 拒绝且不带字节。数据恰好是从 `offset` 起至 `max_bytes` 或文件末尾的字节，`truncated` 表示窗口之后仍有字节；offset 超过文件末尾时不返回字节但返回身份。Core 从不在未选择该扩展的连接上发送 `offset`，并拒绝该连接上的 `file` 或 `file_changed`。Core 只在选择了该扩展的连接上提供文件内容，因为基础字节读取只检查路径最后一段；未选择的连接仍可列表和执行其他操作。内容读取使用普通的 `workspace_read` 容量，从不占用导出槽；Core 每个连接同一时刻只接纳一个文件内容读取（[Environment Files 契约](../../contracts/agents-api/zh/environment-files.md#read-file-content)）。

准入前，请求 payload 与 correlation ID 受限；过长 ID 不回显，过大的 trace metadata 不进入回复。原始 read result 受限于 transport frame 之内。这些是私有 transport 限制，不是公开 Files 参数。成功读取要求完整字节或明确截断，并确认原生 close。安全的原生拒绝不携带字节；中断或有歧义的读取保持未知，并停止该 owner 的后续读取。已 dispatch 的读取在 observer 取消以及资源转移或释放后仍保留有限时等待方，资源关闭阻止新准入。gateway 限制订阅，不在重连后重试或重放读取；重复的 pending operation ID 不能启动另一次读取。

Core 在 Worker 的 Session 调度预约上运行空闲目录读取，活动执行时针对精确 Run。它在有限时 read 与 release 期间保留预约，仅在确认 close 后返回数据（不完整读取或不确定清理返回 unavailable，不包含数据），在交付结果前释放预约，并在完成或失败后撤销限定作用域的读取凭据。Runtime 保留不确定清理的所有权和容量。[Environment Files 契约](../../contracts/agents-api/zh/environment-files.md)负责公开授权、路径和分页。

`workspace_write` 在原生 writer 运行前，通过已确认的 frame 传输完整且有界的 body，验证声明的 digest，不运行模型。私有 transfer 限制与公开 API 在任何 Runtime 工作前检查的 decoded inline 限制相互独立。Runtime 在接收或应用写入时排除执行；格式错误、不完整或到期的 transfer 不会到达 installer。精确的 commit 或拒绝回执释放 mutation owner。缺失或有歧义的回执保留不确定性：observer 取消和本地进程退出不能证明没有改变任何内容。公开准入前，Core 在 Session lock 下持久预约写入，跨重启阻止后继 mutation，直到精确结算；请求不重放。各平台都使用 daemon 的 Go 实现进行有界读取、目录列举、文件创建与输出导出，不使用外部 helper 或 staging directory。

`workspace_export` 从已授权的 preparation 拉取一条有界归档流。daemon 将 exporter 的短写聚合为 1 MiB 分块，最后一块可以不足 1 MiB；只有源端正常 EOF 才允许完成，失败结果不携带字节。输出文件或全部输出文件合计超过上限时，失败结果携带 `export_too_large`；exporter 的其他失败携带 `export_failed`。Core 接受不超过该上限的任意非空分块，因此传输速率约为每个往返一个分块。gateway 在消费者存储当前分块时最多请求下一块，只保留当前数据和一个有界回执。消费者失败、取消或断连会停止传输；即使归档内容完整，发布前仍必须收到 exporter 的完成回执。Core 采集（包括准备和存储）、gateway 导出与 daemon 导出共用十分钟预算；更早的父级取消或期限仍优先。导出获准后，其拥有的 preparation 暂停空闲过期计时，避免空闲准备上限截断传输；已开始过期的 preparation 不允许发起导出。导出结算后恢复原空闲期限，不续期 handle。随后的只读 release 将通过身份校验、无 Run 且无错误的 `expired` 回执视为已确认清理，仍保留导出自身的失败；显式 release 与 daemon shutdown 仍会取消活跃导出。整个传输仍受归档大小上限约束。

## MCP 连接权限 {#mcp-connection-authority}

`execution_prepare` 配置中每个公开 `MCPHTTPServer` 都携带明确的 `connection_origin`；值缺失或未知时拒绝，不选择默认值，Core 在 dispatch 前冻结公开默认值。`MCPHTTPServer.headers` 携带非机密的字面标头；凭据只通过 `bearer_token` 传递。`MCPHTTPServer.stdio`（`command`、`args`、`cwd`、`env_vars`）声明 Environment 的进程而非 URL：它要求 `environment` 来源，不带标头或 bearer，`env_vars` 只列进程继承的变量名，不含其值。Runtime 在选择 factory 前用公共 validator 验证 origin，并将公开和已安装 MCP 解析为临时 effective binding。[Environment 契约](../../contracts/agents-api/zh/environments.md#public-mcp-connection-origin)负责支持的组合、原生限制和故障所有权。

## 超时与限制 {#timeouts-and-limits}

本协议中的所有数值都在此处给出。Turn 生命周期中 Harness 一侧的限制见 [Harness 协议](../../contracts/agents-api/zh/harness-onboarding.md#timeouts-and-limits)。

| 数值 | 适用对象 | 到期或超出时 |
| --- | --- | --- |
| 5 分钟 | 执行 admission，自授予起算；重试不延长 | admission 变为 `expired`。Runtime 仍须完成清理结算。 |
| 64 条记录 | Runtime 在每条连接上保留的 admission 记录 | `execution_prepare` 被 `preparation_capacity` 拒绝，Core 让排队 Turn 保持未领取，供 Worker 重试。 |
| 64 个 frame | Turn 的有界输出 channel | 由原生 Start 之前启动的单个消费者排空。 |
| 10 秒 | Runtime 围绕 Turn 的结算等待 | 超时不证明已静默；资源保持被占用，直到清理得到确认。 |
| 1 至 1,800,000 ms | `runtime_prepare` `begin` 的 `budget_ms`：Core 所拥有的初始化预算剩余量 | 应用前到期会拒绝传输；应用中到期报告 `unknown`，绝不重放。 |
| 2 分钟 | 一次 `runtime_prepare` transfer 的 `begin`–`commit` 暂存阶段 | 传输被拒绝。 |
| 64 KiB | `runtime_prepare` transfer 或 `workspace_write` body 的单个 chunk | 更大的 chunk 验证失败。 |
| 50 MiB | 一次 `runtime_prepare` transfer 或 `workspace_write` body（私有限制） | 传输在到达 installer 前被拒绝。 |
| 4 MiB | 单个入站 transport frame | frame 被拒绝。 |
| 8 KiB、128 字节 | `workspace_read` 请求 payload 与 correlation ID，在准入前检查 | 请求被拒绝；过长 ID 不回显，过大的 trace metadata 不进入回复。 |
| 1 MiB | `workspace_read` 的原始结果，位于 transport frame 内 | 结果明确截断。 |
| 1 MiB、1.5 MiB | 一个 `workspace_export` 分块，及其编码后的结果 payload | 导出失败。 |
| 500 MiB、500 MiB | 一个导出文件，及一次 `workspace_export` 的全部文件 | 导出以 `export_too_large` 失败。 |
| 200 MiB | range 字节读取的 `offset` | 请求以 `invalid_request` 拒绝。 |
| 1024 个名称，每个 255 字节 | 一次目录结果 | 结果明确截断。 |
| 10 秒 | adapter 对活动输入的原生写入；写入完成后停止计时 | Runtime 确认 `outcome_unknown`，绝不自动重新交付该输入。 |
| 30 秒 | Core 自交付起等待 `written` | 输入结果未知。 |
| 5 秒 | 每次回执发送，感知 shutdown | 发送失败；发送失败不会推进 Core 的 input cursor。 |
| 15 秒 | Core 等待取消确认 | Core 记录 `cancel_unconfirmed`。 |

## 契约验证 {#contract-verification}

在仓库根目录运行 `make check-runtime-contract`。它执行共享 wire validator、gateway、transport 和 dispatcher 测试、两端共享 wire scenario、[观测结果回归测试](https://github.com/MiniMax-AI/OpenAgentCore/blob/main/services/core/internal/execution/runtime_protocol_test.go)以及 Harness 声明测试。不需要模型凭据或外部沙箱；`make check` 通过 `check-go` 和 `check-core` 运行相同测试。

每个 [wire scenario](https://github.com/MiniMax-AI/OpenAgentCore/blob/main/internal/agentdaemon/proto/prototest/wire.go)仅定义一次，按顺序列出 Core 与 Runtime 发送的 frame，以及原生结算、连接丢失和重连。每侧用真实实现对接脚本化 peer，由 peer 通过 WebSocket 重放另一侧 frame：[Core gateway 测试](https://github.com/MiniMax-AI/OpenAgentCore/blob/main/services/core/internal/runtimegateway/wire_test.go)和使用受控 Harness adapter 的 [Runtime transport 与 dispatcher 测试](https://github.com/MiniMax-AI/OpenAgentCore/blob/main/apps/daemon/internal/wireconformance/wire_test.go)。每侧断言其发送的 frame 和拥有的行为，双方互不导入。Runtime 生成的值（如 Executor ID、admission handle 和 expiry）是占位符，由 Runtime 侧绑定为真实 Runtime 发送的值。

套件覆盖不兼容版本、preparation 失败、取消结算、连接丢失而不虚构终结事件、重连而不重放、陈旧或重复 handle 与回执、清理失败、有界 transfer 验证，以及超时后的资源所有权。详细故障注入测试放在所测 gateway 和 dispatcher 代码旁。

其他 Runtime 对接脚本化 Core 重放同一组 scenario，再对每个声明的能力运行原生验收。受控 adapter 测试证明 transport 契约，不证明原生 Harness 行为、操作系统支持、提供商认证或沙箱隔离。共享类型、本文和契约检查应一起修改。Harness adapter 还需运行 [Harness 协议](../../contracts/agents-api/zh/harness-onboarding.md#qualify-the-adapter)中描述的共享文本断言。
