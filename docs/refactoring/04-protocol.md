# WT-04 · 统一事件与协议转换

[返回总览](README.md) · 阶段 3 · 已验收

<a id="workbuddy-output-20261219"></a>
## 2026-12-19 · WorkBuddy 首段有效内容

旧首帧只反映上游首次数据到达。为了衡量应用发出的结果，保留原指标，在 HTTP 入口设置同一单调时钟，直到 [Chat](../../internal/server/workbuddy_output.go)、[Responses](../../internal/server/responses_stream.go) 或 [Messages](../../internal/server/anthropic_stream.go) 实际写出有效内容再取时。启用范围只包含进入 WorkBuddy 处理流程的流式请求。协议转换前拒绝的请求、其他供应商与同步请求独立统计。

成功写出并刷新非空文本、可见思考才计时。有效工具调用在能识别调用和名称的首段写出时先记时间，完成时复核参数与结束状态，确认后再采用原时间。空角色、心跳、用量、不可见思考和错误帧不计。原始 Chat 透传在首次完整有效事件后增加一次刷新，保留原始字节与末尾刷新。没有可观察刷新能力时只能确认写出。单个原始事件超过 1 MiB 时跳过该事件的识别，Chat 工具观测最多 64 项，累计参数上限 256 KiB。这些上限仅用于统计。

`[workbuddy_output]` 的 `over_5s` 以未截断时长严格大于 5 秒判定。无输出、写出失败、客户端取消、缺少真实上游结束、生成截断和工具未确认均保留独立信号。只有单次无等待、明确正常完成且输出有效的样本才进入历史。测量止于服务端写出与可观察的刷新，不能代表网关继续转发或客户端渲染。未修改协议字段、计费和历史首帧数据。

## 目标与边界

建立一份内部事件语义，供 Chat、Responses 和 Anthropic Messages 的流式输出与非流式聚合复用，减少重复解析。WT-04 负责输出编码及 `internal/upstream/sse.go`。公共事件契约、`handler.go` 提取与入口接线交 WT-00，供应商解释归 WT-03，重试和结算归 WT-02。协议迁移不同时改变历史存储。

## 现状与依据

在基线 `6082c61` 中，[sse.go](../../internal/upstream/sse.go) 已有 `AggregateWithID`、规范化流和 `StreamRaw`。原始透传明确不修复 `[DONE]`。[handler.go](../../internal/server/handler.go) 中 Responses 先转 Chat，再由 recorder 或 `responsesStreamWriter` 转回，强制关闭透传。续写恢复历史并保留本轮 instructions 位置。[response_history.go](../../internal/server/response_history.go) 与 [responsehistory](../../internal/responsehistory) 管理历史。[Anthropic 入口](../../internal/server/anthropic.go) 也复用 Chat，非流式解析内部 HTTP 响应，流式由 `anthropicStream` 再解析字节流。Raccoon 的[费用观察](../../internal/server/raccoon_chat.go) 必须先于供应商错误脱敏。

## 推荐方案与取舍

建议定义文本、拒绝内容（`refusal`）、推理、工具增量、用量、完成和失败事件，保留上游 ID、索引、结束原因和字段是否缺失。沿用 [SSE 解析与聚合](../../internal/upstream/sse.go) 对只有拒绝内容、只有推理及已有正文的不同处理，不能把拒绝丢成空响应或重复拼入正文。保留上游实际结束标记和本地补写标记的区别。费用观察由供应商适配器负责，输出编码器不估价、不决定重试。

[Responses 终帧逻辑](../../internal/server/handler.go) 可能先调用历史回调，再发送终帧。保留 `finish_reason=length` 转为 `response.incomplete` 的既有语义，按基线核对历史回调，不能把合法长度截断与传输异常混为一类。历史提交后的下游写失败不得重复追加或抹掉已保存记录。结算异常单独记录，遵守 [WT-02 终结责任](02-inference.md#终结责任)。

### 透传与终止条件

在三家供应商的三种协议中，原始透传只适用于已开启该功能且该请求未关闭透传的 WorkBuddy 流式 Chat。CodeArts、小浣熊、Responses、Anthropic 继续走规范化路径。对无拦截的原始流，正文逐字节保留，不补 `[DONE]`。保留 [Chat 入口](../../internal/server/handler.go) 的首帧账号限制检查和[晚到限制拦截](../../internal/server/chat_restriction_stream.go)。遇到晚到限制时，允许补齐该事件的分隔空行，截掉后续内容，不能换号重发。用[现有测试](../../internal/server/chat_restriction_stream_test.go)对照透传开关两种取值。

**兼容样例**　用 WorkBuddy 假上游只发一帧有效正文，随后结束响应，使读取方收到 EOF，既无 `finish_reason` 也无 `[DONE]`。假定无工具、无错误帧、无读写错误，流式走规范化路径。基线对同一输入有以下不同处理。

| 协议 | 流式 | 非流式 |
|---|---|---|
| Chat | [现有流测试](../../internal/upstream/sse_test.go)明确要求成功并补一个 `[DONE]` | [聚合测试](../../internal/upstream/sse_completion_test.go)要求报错 |
| Responses | 规范化 Chat 补出的 `[DONE]` 会触发 `complete()`，可调用历史回调并发出 `response.completed` | 透传 Chat 聚合错误，不追加历史 |
| Anthropic | [流结束检查](../../internal/server/anthropic.go)因缺少结束原因报错，不发正常 `message_stop` | 将 Chat 聚合错误转为 Anthropic 错误 |

阶段 0 固定以上六条样例。阶段 2 和 3 的等价迁移保留差异。仅凭没有读错误的 EOF 不能证明上游有意结束，也不能据此推断交付失败或重新发送。若要收紧 Chat 或 Responses 对这类 EOF 的兼容行为，单列行为变更，先说明客户端兼容性、历史处理和原有测试如何调整。实际读错误、上游业务错误、空流和工具截断单独验收，不能套用正文兼容例外。错误事件后用于结束传输的 `[DONE]` 不代表业务成功。

### 各协议的输出顺序

用三个独立增量依次送入工具 1、正文、工具 0，提供完整的调用 ID、函数名和合法参数，最后发出明确结束标记。Chat 非流式聚合按工具索引排序。Responses 流按首次分配的 `output_index` 保持工具 1、正文、工具 0 的顺序，非流式按 `chatToResponse` 组织正文与聚合后的工具。Anthropic 流先输出正文，收尾时按索引输出工具 0、工具 1。保留工具参数和推理内容的大小限制，不能为统一事件而强制所有编码器采用同一种排序。

## 实施步骤

1. 用合成 SSE 样例分别对照三协议的流式与非流式响应，覆盖拒绝内容、工具参数分片、推理、用量缺失、长度截止、异常断流及超限帧。
2. 经 WT-00 冻结事件字段。与 WT-03 对齐供应商解析，与 WT-02 对齐取消、消费完成和错误通知。
3. 先迁移 Chat 规范化和聚合，再逐一接入 Responses 与 Anthropic Messages。由 WT-00 移动 handler 内转换片段及接线，WT-04 不直接改共享入口。
4. 让下游消费速度限制上游读取，客户端取消时立即传播。禁止为了协议复用把整个长流缓存后再输出。

## 验收与回退

逐项核对顺序、ID、用量和原始字节。显式读错误和业务错误不得转成正常完成。每条响应最多一个业务终态，按协议另验传输结束标记。Anthropic 保持内容块顺序。截断工具参数不得被标记为完整调用。Responses 覆盖跨密钥拒绝续写、小浣熊历史归属前缀、instructions 位置、历史写失败提示和写完历史后终帧发送失败。历史读取与追加前均要复核整条祖先链的归属，旧记录没有可信归属时不得由首个读取者认领。参考[历史归属测试](../../internal/server/response_history_owner_test.go)、[工具顺序测试](../../internal/server/responses_tool_order_test.go)和[用量审计](../../internal/server/usage_return_audit_test.go)。按协议切回旧编码器，历史格式不变。

## 决策与实施记录

阶段 0 已补兼容样例。事件模型与编码器迁移仍在规划中。

### 2026-12-16 · 方案复核 · 规划中

补入原 SSE 已支持的拒绝内容。区分长度截止、传输中断和历史回调已完成后的输出失败，避免重试造成重复历史。

### 2026-12-16 · 反例复核 · 规划中

以 `TestStreamDoneFallback`、`TestStreamNormalPassthroughRegression` 和聚合测试为基准，记录正常 EOF 的不同结果。明确原始流拦截例外和工具交错顺序。六条路径仍需用同一份样例实跑。

### 2026-12-16 · 阶段 0 协议基线 · 已验收

`refactor/baseline-protocol` 的 [4 个回归测试](../../internal/server/refactor_protocol_baseline_test.go) 已进入 [WT-00 集成版本](00-integration.md#决策与实施记录)。在 `tyy2` 用 WorkBuddy 合成上游执行 `go test -count=1 -run '^TestRefactor' ./internal/server` 所覆盖的 22 个场景。旧业务和配置重构版均保留上表六种 EOF 结果。三个非流式请求返回 502。流式 Chat 补一次结束标记，Responses 写入一次历史并报告完成，Anthropic 发错误事件且无正常结束。

另有六种明确结束、六种晚到业务错误、三次历史写入失败和一次历史已提交后终帧写失败。每种均检查上游发送次数和租约归零。此记录只固定已有协议行为，未改动协议实现。后续修改应复跑这些样例，并另验取消、工具参数截断和跨供应商场景。

### 2026-12-17 · 阶段 3 共享解析与结构化消费 · 实施中

- 基线与范围　`6082c61` 加 WT-00 同步的 156 项增量。只修改本专题、SSE 解析及 Responses、Anthropic 编码器和合成测试。
- 决策与依据　采用共享按行解码、快照转增量和公共语义累加。聚合与规范化流都消费相同分类结果。仅给旧字节转换器加事件接口不能消除重复解释，因此不采用。旧 Write 保留兼容解析入口，正常供应商输出通过同步 ChatEventSink 直达编码状态机。
- 接口与迁移　沿用已冻结的 ChatEvent 与 WriteChatEvent，不修改已有对外签名。原始透传跳过事件层。JSON 数字继续使用 float64，内部生成的索引与时间允许 int 和 int64。先替换 SSE 内部解析与公共语义，再接 Responses 和 Anthropic。
- 验收与回退　新增快照、工具顺序、失败后结束、显式及合成结束、背压、取消与预算样例。六种 EOF 和历史回调顺序沿用阶段 0。主代理在 tyy2 统一格式化及测试，本树不运行构建、测试或 gofmt。回退仅撤销 WT-04 文件差异，不修改历史格式或生产数据。

### 2026-12-17 · 快照分歧与资源边界 · 设计已定

基线对同一份 `message` 完整快照存在分歧。Chat 聚合在已有正文后忽略正文快照，却会追加推理、拒答和工具参数。规范化流把正文快照作为新的 delta 输出。采用公共快照游标，只发送已交付前缀之后的后缀，相同快照不重复。正文冲突不能撤销已交付的内容，保留已有内容而忽略冲突部分。此处修正原有分歧，新增 delta 与 snapshot 同帧、累计快照和相同快照的合成回归，尚待构建机验证。

真实 delta 的工具函数名仍保留原帧。Anthropic 继续拼接名称片段，Chat 聚合和 Responses 继续保留各自覆盖语义。完整快照中的重复 ID、名称和参数在公共层去重。与已有参数前缀、ID 或完整名称冲突的工具快照明确报错，不借助后续 finish 或 DONE 拼出假完整调用。部分名称 delta 后仅靠不同的完整名称快照补齐属于无法同时保留三协议旧行为的情况，当前保守拒绝，后续如需支持须明确名称事件语义。

正文、推理、拒答和工具参数共用原有 8 MiB 预算。快照游标额外保留的名称、末次名称和 ID 共用独立 8 MiB 元数据预算，新增 choice 与工具索引合计最多 4096 槽，在分配或拼接前检查，防止空内容绕过字节预算。该限制收紧了原先没有约束的元数据路径，可能拒绝极端工具数量或名称大小的请求。任一超限都返回错误。

基线在单行超过 1 MiB 时立即返回，不补 error 或 DONE。普通 Chat 保留这一输出边界。结构化接受者额外收到失败事件和合成传输结束，因此 Responses 可发 response.failed，Anthropic 发 error，均不得报告正常完成。费用观察仍由现有供应商读取链完成，公共解析不读取账单、不估价、不重试，也不接触历史存储。

### 2026-12-17 · 结构化编码与合成回归 · 待验收

- 实际改动　`internal/upstream/chat_decode.go` 提供公共按行解码、业务错误分类、快照归一化和语义累加，`sse.go` 的 Aggregate 与规范化 Stream 直接复用。规范化 Stream 同步调用 ChatEventSink，保留原始透传、普通 Chat 的无效 JSON 和注释字节兼容。移除未使用的旧累加和工具校验辅助。
- 编码接线　Responses 和 Anthropic 直接消费结构化帧、失败和显式或合成结束，旧 Write 仍可解析序列化 Chat 帧。Responses 保留首次分配输出索引、length 对应 incomplete、历史先于终帧及终帧失败不重放。Anthropic 保留正文先于排序工具、真实名称片段拼接和无 finish 的 EOF 失败，增加收尾幂等。
- 新增回归　`chat_decode_test.go` 覆盖快照、缺省索引、拒答与推理 fallback、EOF、业务错误后 DONE、背压、读取取消、sink 取消、终帧写失败、1 MiB 与 8 MiB、元数据和空索引。`protocol_events_test.go` 对照直接事件与旧 Write 的输出，覆盖协议顺序、名称片段与重复快照、失败不写历史、长度截止、历史错误提示、历史已提交后终帧写失败以及超长行失败。
- 验证证据　本树只进行源码阅读和编辑，未执行编译、测试或 gofmt。`git diff --check` 对已跟踪的 WT-04 源文件未报告空白错误。定向、全量、竞态与格式化由 WT-00 在 tyy2 统一执行，结果应追加于此记录之后。没有提交、推送、部署、真实上游或生产数据操作。

### 2026-12-17 · 交叉审查与兼容验证

- WT-07 作者交叉核对共享解码器、聚合、三条供应商路径和两种转换协议。原始透传、Raccoon 用量观察和脱敏顺序保留，Responses 在完成时只尝试一次历史写入，终帧写失败不重放。直接事件与兼容写入的对照以阶段 0 样例为外部参照。
- WT-00 补充第一帧即超过索引上限的回归，保留明确的预算错误。工具参数按增量构建，用量只在需要聚合时留存。首轮 `s3proto.log` 通过 429 项，后续 `s3jobs.log` 和 `s3fix1.log` 分别通过 301 和 274 项，包含其他专题，后者启用竞态检查。第四家非流式注册样例扩展为直接聚合和旧 JSON 两种交付。

### 2026-12-17 · 阶段 3 验收

集成版本及完整验证见 [WT-00 阶段 3 验收](00-integration.md#决策与实施记录)。全量 3,709 项及关键竞态 607 项通过，范围覆盖多个专题。上文的待验收表示当时专题树交接状态。未执行生产发布。

### 2026-12-19 · Anthropic Messages 契约重构

基线为远端 main 的 158cec2。目标是让请求转换、Chat 事件聚合与两种响应模式在角色、思考开关、工具标识、参数、结束状态及用量方面一致。现有 RelayKit 可以减少协议代码，但对工具分片、终止、严格模式和会话标识的默认处理与本项目不同。本轮保留自研适配器，将请求、响应和 SSE 编码与 HTTP 入口拆开，继续共用 Chat 推理路径。保留鉴权、上游计量、原始透传、明确不支持的块和已有 EOF 差异，不增加外部依赖。

先扩展 system 文本和请求校验，再统一工具名称拼接与缺失 ID 的处理，最后以 Anthropic 终态确认约束成功换号。WT-00 协调 HTTP 层的确认边界，WT-05 保留原有租约并发检查。通过合成请求对比流式与非流式，覆盖上游失败和客户端写失败、分段 usage、DeepSeek 出站与普通 Chat 回归。单独工作树中实施，回退可直接使用原提交，未涉及数据库或线上配置。

#### 实现与兼容边界

- [HTTP 入口](../../internal/server/anthropic.go) 保留鉴权、特性开关、转换前后的体积限制和图片校验，直接把 [转换结果](../../internal/server/anthropic_request.go) 交给 Chat 分发器。使用 `json.Number` 保留工具 schema 和历史参数中的大整数，避免重复解码时先经过浮点数。CodeArts 准备请求时也保留数字精度。
- 支持顶层与消息内文本 system 共存，按原顺序转发，工具调用与对应结果之间不能插入 system。仅对 WorkBuddy DeepSeek 下发显式关闭思考。校验工具声明、选择目标、布尔选项和图片编码，WorkBuddy 不能无歧义表示的强制工具名返回 400。旧版 strict 降级开关继续生效。
- [Chat 聚合](../../internal/upstream/chat_decode.go) 按索引拼接名称增量，重复完整快照去重，冲突快照报错。[非流式响应](../../internal/server/anthropic_response.go) 与 [SSE](../../internal/server/anthropic_stream.go) 共用工具校验，先检查整批 ID 和参数对象，再发出工具块。缺失 ID 时生成可回传标识。分帧 usage 区分字段缺失和显式零，日志使用相同的缓存写入别名。
- 真正的名称增量即使连续相同也会拼接。若供应商把全名反复放进 `delta` 而非 `message`，仍须在对应供应商入口规范化。中途 system 是兼容扩展，真实模型接受程度需另行验证。
- [请求测试](../../internal/server/anthropic_request_contract_test.go)、[响应往返](../../internal/server/anthropic_roundtrip_test.go)、[工具增量](../../internal/upstream/chat_tool_name_test.go) 和 [会话切换](../../internal/server/anthropic_affinity_test.go) 使用合成数据。没有原始故障请求体，无法据此断言原请求的全部字段都能被真实上游接受。

#### 隔离验证

2026-12-19 按本次指定使用 `tyy32`，任务 `anth1219-ec1a4cf`，Linux amd64、Go 1.26.10。824 个 Go 文件按相对路径和 LF 内容校验，本地与远端 SHA256 汇总均为 `e311b0a04a2ad19cbaf45db7b42ee3a31a961097b6c8936ff4593138d6ea65e0`。

首轮暴露终端 Flush 失败后误切主号，见 [WT-05](05-storage.md#2026-12-19--anthropic-换号确认边界)。同时遇到 Linux 套接字路径过长、server 在 3 分钟时超时。修复代码后，将 lifecycle 的控制套接字用例单独放到同盘短路径，其余用例使用真实目录。server 与 groups 按测试清单分别分为 8 组与 3 组。最终分组覆盖 44 个 Go 包，41 包通过，3 包没有测试。server 顶层 857 项通过，8 项按环境条件跳过，groups 顶层 45 项通过。未提供外部 PostgreSQL 测试库或真实上游凭据，未验证相应集成场景。

`go vet ./...` 通过，改动的 15 个 Go 文件 `gofmt -l` 无输出。`go test -race -count=1 -timeout=240s ./internal/server ./internal/upstream -run 'Anthropic|TestChatToolName|TestUnified|TestAggregate|TestMergeUsage|TestConvertedChat|TestChatStickySwitch'` 通过。合成的 `deepseek-v4.1-flash` 请求经 `/v1/messages` 返回 200，模拟上游收到了原顺序的 system、显式关闭思考和精确的 64 位枚举值。

### 2026-12-19 · 复审修复计划

以 `158cec2` 上的首次重构补丁为对照。八项问题涉及计量、工具事件、Responses 输出及会话交付。优先在 Chat 规范化处处理重复名称、分片和调用 ID 冲突，避免在各编码器重复猜测。相同名称片段与重复全名可能无法仅靠增量区分，完整快照优先，按实际测试确定无快照时的兼容策略。Responses 以完整名称发出工具项，保证历史、开始与完成事件一致。Messages 校验终态和工具的对应关系。统计独立处理未命中与创建量，兼容等值数字写法，保留费用。先补针对复审样例的断言，再验证两种输出、其他协议、并发与失败路径，修后复审。无需迁移配置或数据库，可恢复首轮补丁。

#### 复审追加约束

重复片段也可能是更长声明名的前缀，按已声明工具的前缀匹配。另一个边界是同一 choice 不同索引复用非空 ID，可能导致多个工具结果无法配对。在共享事件层拒绝冲突。原 `TestUnifiedChatMetadataAndEmptyIndexesAreBounded/tool_ids` 用相同长 ID 填充所有索引，会提前命中冲突检查。为保留原大小边界断言，测试数据改用不同的等长 ID，另设独立的冲突测试。

同样的重复 ID 出现在 `TestAggregateCompletedParallelAndLegacyTools` 的两个并行调用中，首轮回归因此失败。此用例的目的在于检查正常并行调用的聚合和旧版函数调用，改为每个索引一个稳定 ID，并增加名称和参数匹配断言。冲突输入仍由 `TestChatToolNameDuplicateIDAcrossIndexes` 覆盖，两种模式均需失败。

#### 二次修复与复核

- [工具增量](../../internal/upstream/chat_tool.go) 按 choice 和索引记录首个非空调用 ID。拒绝变更 ID 或同一 choice 内多个索引复用 ID。WorkBuddy、Raccoon、CodeArts 在聚合和规范化流中共用 `ChatOutput`。原始透传仍原样输出。
- 对重复名称，优先考虑已声明的完整名。只有双写结果是已声明名或其前缀时才按对应片段继续拼接。没有明确声明时，伴随参数或 ID 的同名增量通常按重复元数据处理，已有参数之后单独到达的名称后缀继续拼接。若完整快照证实先前去重的片段实际属于名称，可补齐该后缀，其他冲突报错。仅靠相同的输入字节无法总是推断提供方意图，尤其在两个候选名均已声明又无快照时。补测 `go`、`go`、`_tool` 及带完整快照的并行调用。
- [Responses 流](../../internal/server/responses_stream.go) 按首次出现顺序分配输出项。工具和随后首次出现的输出项延后到结束原因到达再发布，已发布的文字和推理可继续流式输出。每项保留一个待发操作，复用现有缓冲，避免保存每个事件。测试检查新增事件、完成事件、实际参数、续写历史和失败中断。
- [统计](../../internal/server/logging.go) 和 [用量合并](../../internal/upstream/usage.go) 支持等值整数写法，记录原始输出预算，缓存写入与未命中分别累计。创建量显式为零时也不采用未命中值。复核后补齐桌面观测的嵌套写入字段。计数溢出时只忽略异常用量，保留同帧正文、费用和错误，非用量字段数值溢出会终止规范化。
- `tyy32` 复用首轮审查的三个观察样例。`10.0` 保留费用 0.25 和 100 输入、4 输出。两种模式均保留普通输入 30、缓存写入 20。Messages 日志上限 100。分片与重复名称的 Messages 和 Responses 均为 `lookup`。同一索引变更 ID 返回 502 或流错误。空工具终态与同步刷新失败保留原号。以上均为合成测试，未调用真实供应商。

#### 二次验收

`tyy32` 的 `anth-fix8-1219-bca9` 任务以 `158cec2` 加本地改动验证。服务端、分组包按顶层清单分为 8 组与 3 组，lifecycle 控制套接字另用短路径。原并行工具测试使用相同 ID，导致 upstream 正常与竞态检查首次失败。更正测试数据后复跑 upstream 完整包、定向竞态和全量静态检查，均通过。最终副本与前一份被测副本仅 `internal/upstream/sse_completion_test.go` 不同。分组汇总 41 个有测试的包通过，3 个包无测试。server 862 项通过、8 项跳过，groups 45 项通过。没有连接外部 PostgreSQL 或真实供应商，相关集成路径未验证。

最终 827 个 Go 文件按相对路径和 LF 内容核对一致，SHA256 汇总 `95fad776d870b778b1747b3139c44d26e1104280c787229d66f6ce2bec0424b8`。变动 Go 文件 `gofmt -l` 无输出，`go vet ./...` 通过。定向竞态命令如下。

```sh
go test -race -count=1 -timeout=300s ./internal/server ./internal/upstream -run 'DesktopObservation|Anthropic|ChatToolName|UnifiedChat|Aggregate|MergeUsage|ChatStats|CacheUsage|CreditUsage|Responses.*(Stream|Tool)|ChatStickySwitch|ConvertedChat'
```
