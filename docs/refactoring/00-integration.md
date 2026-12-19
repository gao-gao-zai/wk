# WT-00 · 集成与并行协作手册

[返回总览](README.md) · 阶段 0 至 5 · 已验收

<a id="workbuddy-scheduler-20261219"></a>
## 2026-12-19 · WorkBuddy 调度与有效输出

本轮基于已发布源码对应的 `3a62bb9` 开发。原发布快照 `wb-msg-20261219-01` 另含 18 个流量统计文件差异，其中 `handler.go`、`traffic.go`、`workbuddy_chat.go` 与本轮重叠。保留这批独立变更，单独验证同时存在的组合。工作区不合入无关版本，不修改服务和运行参数。

接口分工见 [账号与共享状态](05-storage.md#workbuddy-routing-20261219)、[派发前校验](02-inference.md)和[协议出口](04-protocol.md#workbuddy-output-20261219)。历史时延只提供比较建议。保留普通换号梯度、成功后换绑和迟到响应保护。大缓存按首次调度时刻累计到进入 HTTP 客户端，已发出的流不受该计时器控制。普通排队与大缓存超时分开配置，旧配置缺省保持原序列化。不改会话格式和数据库表。

**复验记录**  测试任务 `wbsched-261219-1453-a74f` 在 `tyy2` 使用 Go 1.26.10、独立 PostgreSQL 16、合成账号和模拟上游。调试阶段出现导入残留、测试初始化和虚拟时钟问题，已修正。服务端整包原有 4 分钟测试限时不足，放宽整包时间后重跑。分片写入测试改为在实际刷新所在片段注入错误，慢诊断用例替换掉默认诊断回调。未放宽业务阈值。独立审查指出刷新、选代理、会话锁、区域与成员资格和授权期间取消的风险。已扩展取消检查，去除共享刷新后的重复写入并复验。超时后已经提交的票据或租约需要独立完成安全回收，清理可能超过派发截止。

**最终验证**  8 个相关包通过 1,560 项顶层测试，跳过真实用量审计、代理负载与性能采集 3 项可选测试。定向竞态检查通过 118 项。叠加发布快照的统计变更后通过 72 项定向测试，包含流量 PostgreSQL 读写。两套源码的相关包均通过 `go vet`。等负载的两个合成账号在 1,200 次首绑中按 9,000 分和 1,000 分分别接到 644 和 556 次请求，高余额账号忙时先选空闲账号。

**并发对照**  早期候选在满载下出现慢请求增加，最终用可取消的公平等待代替抢锁轮询，减少队列领号后不必要的重复查询。按旧、新、新、旧交替比较两轮，16 并发已有大缓存且原号可用时，领取账号的 P95 从 474、474 毫秒降至 457、426 毫秒。双实例 39 个名额全满、400 毫秒后只释放两个名额时，从 2,120、2,117 毫秒降至 1,762、1,872 毫秒。数字只覆盖调度至拿到账号，不含真实模型首段时延。

**兼容边界**  旧进程可以忽略新增的轮转提示。若恢复原逻辑，移除显式的 `cache_routing.pinned_wait_timeout` 配置并撤回本次改动，保留现有会话、账号、发布包独立统计变更及共享协调域。未验证真实混合版本切流、线上首段效果、缓存读率和上游实扣。

**发布前复核**  调度截止限制凭据刷新开始前的排队和代理选择。已发送的刷新可能让上游轮换凭据，因此沿用原客户端取消和 HTTP 超时完成身份校验、持久化。发起模型请求前仍检查原始截止，超时不能补发。已开始的刷新与必要清理可能晚于 15 秒结束。

## 目标与边界

让独立模块并行实现，公共接口和最终行为由同一个集成负责人把关。每轮应能重建已验收版本，单独验证各专题。撤回已被依赖的改动前，先处理依赖它的实现和数据。本轮仅在隔离工作区开发和验证。

## 现状与依据

基线 `6082c61` 的 [handler.go](../../internal/server/handler.go) 同时含配置管理、Chat 入口、Responses 转换和路由注册。[Anthropic 入口](../../internal/server/anthropic.go) 也调用 Chat。[main.go](../../cmd/server/main.go) 负责装配、后台接管和关停。仅把这些文件分发到多个 worktree，仍会产生设计冲突。

## 推荐方案与取舍

建立一条集成分支，另按阶段创建十个专题工作区。每轮只派发已有清晰输入、输出和独立文件归属的任务。一个代理做不到一轮交付的内容，拆成可独立验证的增量。避免十条长分支同时从初始提交一路开发到最后再合并。

### 分支与文件归属

规划使用 `refactor/<代号>` 分支，目录为 `C:/Users/10403/.codex/worktrees/wb-rf-<代号>/WorkBuddy2API`。例如 WT-00 对应 `refactor/integration` 和 `wb-rf-integration/WorkBuddy2API`。创建前检查分支、路径和已有工作区，保留用户原有改动。使用 `git worktree add` 后将相应检出目录关联到执行会话。

**先检查文档可见性。** 新 worktree 从指定提交创建，不继承主工作区未提交的规划、忽略规则和项目约定。先核实目标提交是否包含本套文档。尚未纳入提交时，由 WT-00 将经过核对的文档和项目说明作为同版任务材料分发，逐份比对内容，明确专题修改如何交回。不得复制整个脏工作区，也不得为了分发而自行提交。

**基线交接**　每轮记录起始提交、已验收改动和源文件清单。已有获授权的集成提交时，从该提交派发。未获提交授权时，使用起始提交加经过审查的补丁和文件清单，包含新增、删除、改名及必要的未跟踪文件，逐项核对最终内容和校验值。先在独立检出中重建并比对，再从该状态开始专题修改。交回时只取相对该状态的专题增量，避免重复应用公共补丁。不能只比较 HEAD 或只交一份遗漏未跟踪文件的 `git diff`。

| 代号 | 负责人和主要写入范围 | 需要协调的部分 |
|---|---|---|
| integration | WT-00 主代理维护公共类型、`internal/server/handler.go`、`cmd/server/main.go`、总览、依赖清单和最终接线 | 先把大文件中的独立实现移出，再书面移交文件。公共接口变更先合入集成基线 |
| deploy | [WT-01](01-deploy.md) 控制器、发布验证、容器探针 | 阶段 1 使用现有控制接口，WT-00 负责就绪入口。WT-10 在阶段 4 保持兼容并复跑同一套交接测试 |
| inference | [WT-02](02-inference.md) 执行服务、尝试记录及结算顺序 | `logging.go` 由 WT-00 负责，拆出的独立执行文件交 WT-02，供应商计价归 WT-03 |
| provider | [WT-03](03-provider.md) 能力注册、供应商适配与供应商特有策略 | 不接管公共协议输出或账号服务，再改运行时文件前核对下一阶段负责人 |
| protocol | [WT-04](04-protocol.md) 事件转换、各协议编码与 `internal/upstream/sse.go` | 公共事件类型、Responses 入口由 WT-00 协调 |
| storage | [WT-05](05-storage.md) `internal/pool/shared.go`、协调存储、快照和基准 | 存储格式变更先给出新旧版本兼容证据 |
| accounts | [WT-06](06-accounts.md) 账号服务、批量与导入恢复 | 账号动作由本线校验，异步执行交 WT-07 |
| jobs | [WT-07](07-jobs.md) 任务队列、采集及后台维护调度 | 若与账号线共用供应商文件，先抽独立适配文件再并行 |
| settings | [WT-08](08-settings.md) 配置模型、校验、持久化与热更新规则 | 配置视图交 WT-09，入口和依赖注入交 WT-00 |
| frontend | [WT-09](09-frontend.md) `react/src/`、交互测试 | 接口样例先行，锁文件变化须复核，版本化静态产物统一构建 |
| lifecycle | [WT-10](10-lifecycle.md) 组件启动、暂停、等待与关闭 | 复用后台门禁和成员锁，跨版本控制交 WT-01 |

每轮开始在本文末尾登记 **本轮真实路径、基线提交、负责人、独占文件、不可改范围及验收用例**。子代理只改所属工作区与对应专题。主代理对公共文件串行接线，发生归属冲突先调整范围再继续。写完后由另一位代理或主代理独立审查。

**共享文件的默认负责人**　[codearts.go](../../internal/server/codearts.go) 同时包含账号管理、刷新和推理，[raccoon.go](../../internal/server/raccoon.go) 同时包含账号展示与手动刷新。混合入口文件由 WT-00 独占，拆出独立文件并登记移交后才交由专题编辑。阶段 3 中，WT-06 只处理账号命令和批次，WT-07 负责 [后台扫描](../../cmd/server/raccoon.go) 与任务执行，HTTP 入口改动由 WT-00 汇总。同一轮禁止按同一文件内的不同行号拆给多个写入者。

阶段 0 的样例、基准和接口草案由 WT-00 汇总。若安排并行写入，分别分配准备工作区和文件，按相同基线规则交回。WT-00 拆出的独立文件先进入共同基线，再向各线移交。阶段 3 的 WT-09 复验使用该轮合流后的版本，不能沿用阶段 1 的旧检出直接验收。

### 依赖与合流顺序

阶段 0 记录行为约束与测试样例。每个阶段开工前由 WT-00 确定本轮需要的具体签名。先把可编译的接口、旧实现适配或模拟实现交到双方，再并行开发。表中的合流先后不限制独立编码。

| 阶段 | 先提供的输入 | 合流与复验 |
|---|---|---|
| 1 | 复用 [Gate](../../internal/lifecycle/gate.go)、[控制接口](../../internal/lifecycle/control.go) 和现有配置样例。旧前端与新前端均须能读取原有字段 | 先用旧业务验证 WT-01，再接 WT-08 做新旧配置指纹比对，最后联调 WT-09。此时不依赖 WT-10 的新实现 |
| 2 | WT-00 提供尝试结果、唯一终结责任、取消通知和旧 Chat 输出适配。WT-02 可用假供应商，WT-03 可用假执行器 | 先接 WT-03 适配器，再由 WT-02 逐家接管执行。此阶段不得等待 WT-04 的新编码器，也不切换计价规则 |
| 3 | WT-04 消费阶段 2 已核对的输出和费用证据。WT-06 与 WT-07 先约定任务身份、授权复核、取消和回执，旧同步接口可继续返回最终结果 | WT-04 独立切换。WT-06 先合入校验与批次计划，WT-07 再接执行器。WT-00 最后切换入口并安排 WT-09 回归 |
| 4 | WT-00 提供原存储的关闭与刷盘约定。WT-05 和 WT-10 都先对旧实现测试，避免互相等待 | 先合 WT-05 的兼容读写改动，再合 WT-10，重跑 WT-01 的交接场景。拆表若有依据，另列迁移和回滚批次 |

下表只列直接合流依赖，不能单独对它做一次拓扑排序就派工。编号表示专题，不包含 WT-00 负责的准备和阶段结束验证。每个阶段仍需上一阶段验收通过。例如即使 WT-01 已合入，仍要等 WT-08、WT-09 和阶段 1 联调全部通过，才能开始阶段 2。横向依赖表示后者接入真实实现前，前者须先有可用版本。

| 专题 | 合流前置专题 | 并行时先用什么 |
|---|---|---|
| WT-01 | 无 | 现有控制协议 |
| WT-08 | WT-01 | 旧配置与指纹样例 |
| WT-09 | WT-08 | 旧 API 和配置样例，阶段 3 再验新增回执 |
| WT-03 | WT-01 | 假执行器与原 Chat 输出 |
| WT-02 | WT-03 | 假供应商与终结记录 |
| WT-04 | WT-02、WT-03 | 阶段 2 的协议及计费样例 |
| WT-06 | WT-03 | 本地账号动作和模拟任务回执 |
| WT-07 | WT-06 | 任务身份样例和旧调度入口 |
| WT-05 | WT-02、WT-06、WT-07 | 本轮起点的存储基准 |
| WT-10 | WT-01、WT-05、WT-07 | 原控制协议和原存储关闭接口 |

阶段 0 的样例和性能基线由 WT-00 登记，交给对应专题复用。阶段 4 还应在该轮起始提交上重跑基准，避免把阶段 1 至 3 的行为变化误归因于存储优化。

### 阶段验收依据

以下链接是已有测试的入口。右栏需要在对应阶段取得实际证据，不能仅凭测试文件存在就记为通过。阶段 0 先在未改业务行为的版本上建立基线。每份样例记录输入条件、旧版实际结果、预期保留或明确改变的行为、关联测试、负责人和复验版本。用合成数据或生成规则复现，不存生产请求。

| 阶段 | 可复用的测试入口 | 还须核对的结果 |
|---|---|---|
| 0 | [共享写回](../../internal/pool/shared_writeback_test.go)、[流式](../../internal/upstream/sse_test.go)与[聚合](../../internal/upstream/sse_completion_test.go) | 分离普通 DB 与共享事务基准，保留 [WT-04 的六种 EOF 结果](04-protocol.md#透传与终止条件)。对既有失败单列原因，禁止把跳过或缺失样例记作一致 |
| 1 | [交接控制](../../scripts/test-upgrade-controller.py)、[指纹兼容](../../cmd/server/overlap_compatibility_test.go)、[管理提交](../../cmd/server/overlap_management_test.go)、[请求体上限](../../internal/server/body_limit_test.go)、[仪表盘](../../react/src/lib/dashboardLoad.test.js) | 记录同版与混合版本演练、配置写入中断及并发写回、旧 API 下的浏览器交互。串行测试不能证明 overlap 安全 |
| 2 | [授权与重试](../../internal/codeartsruntime/authorization_retry_test.go)、[结算](../../internal/server/account_policy_test.go)、[费用观察](../../internal/server/raccoon_stream_billing_test.go)、[晚到限制](../../internal/server/chat_restriction_stream_test.go) | 逐家核对发送次数、终态、历史、实值或未知费用和释放。模拟供应商只在测试中注册，验证三种协议及授权拒绝 |
| 3 | [工具顺序](../../internal/server/responses_tool_order_test.go)、[历史归属](../../internal/server/response_history_owner_test.go)、[部分成功](../../internal/server/account_alignment_edits_test.go)、[复合批次](../../internal/server/account_registry_test.go)、[调度周期](../../internal/collectionservice/account_alignment_test.go) | 对照跨协议顺序，重放离线样例。核对任务未重复派发、部分成功如实展示、模型与容量缓存同步失效 |
| 4 | [共享池](../../internal/pool/shared_test.go)、[生命周期](../../internal/lifecycle/gate_test.go)、[并行成员](../../internal/lifecycle/overlap_linux_test.go) | 先分别测两个专题，再联合验证。后台先启动后监听失败、存活判断失败和混合版本长流均须覆盖 |
| 5 | [打包清单](../../scripts/test-package-source.py)、[静态资源合并](../../scripts/test-merge-frontend-assets.py)及前四阶段回归 | 在同一集成版本重跑关键组合，核对源文件、二进制与新旧前端资源。未完成的必测项列为待验收，实际生产发布另记 |

### 首轮要确定的公共契约

以下名称是讨论起点，能复用现有类型时直接复用。优先定义最小输入输出和错误语义，避免建立所有供应商必须实现的巨型接口。

| 拟议概念 | 要先约定的行为 |
|---|---|
| `InferenceRequest`、`InferenceEvent` | 请求身份、授权范围、会话与取消传播。输出保留工具索引、推理、费用证据和终止原因 |
| `Provider`、`AccountRef` | 供应商能力独立声明。内部使用供应商和账号 ID 的组合，旧的裸 UID 和命名空间由适配层转换 |
| `Attempt`、`Lease`、`Settlement` | 一次上游尝试只指定一个终结责任方。分别记录发送、客户端输出、历史写入、费用及资源释放结果。按 [WT-02 责任表](02-inference.md#终结责任) 保留各家原有原子性和幂等性 |
| `Job`、`Module` | 任务去重、并发和取消由 WT-07 负责。模块何时能启动、暂停、等候和退出由 WT-10 负责 |

## 实施步骤

1. 核对集成起点与文档版本。将现有行为样例和拟改变行为分开登记。基线已存在的偏差要明确列为待修项，既不把偏差当作新契约，也不将本次方案复核当作运行验证。
2. 按[并行排期](README.md#并行排期)分派任务。每份任务说明包括目标、输入版本、写入范围、禁止项、验证方法和预期交付。独立委派时显式指定模型和推理强度。机械核对用 `gpt-6.1-terra` medium，常规实现用 `gpt-6.1-sol` medium，复杂实现和审查用 high，深度排障用 xhigh。极复杂任务再用 `gpt-6.3-astra` high。实际以会话可用模型和用户最新约定为准。
3. 在设计确定、首次可运行、合流前三个节点检查差异。交付包含提交或补丁、变更文件、测试结果、失败与跳过项、已知风险、回退点和对应专题更新。跨线决策在受影响的文档中互相链接。
4. 合流顺序遵循依赖。先公共契约再实现，最后接线。每合入一项就运行受影响的组合测试。下一轮从新的已验收集成提交分支，保留可回退的上一轮提交。

## 验收与回退

- **执行隔离**　以本项目 [.build-test.json](../../.build-test.json) 选择的主机为准，基线为 `tyy2`。按 [部署手册](../../DEPLOY.md) 做连通性及存储预检后，每个分支分配独立源码、临时目录、端口、容器、数据库和产物路径。禁止使用生产数据或真实授权。[构建脚本](../../scripts/build-release.sh)会改写前端资源，只在隔离副本运行。最终包从同一集成版本构建并显式带入上版所需的 hash 资源。无 `.git` 的普通源码副本需提供经筛选的 `SOURCE_FILES_MANIFEST`，核对[源码归档白名单](../../scripts/package-source.py)。归档默认不含本套设计文档，不能用它代替工作区交接材料。使用隔离数据库时，显式区分容器名、端口、挂载和测试域，避免仅切换 Compose 项目名仍发生冲突。
- **基础检查**　在选定的构建主机执行 Go 测试、核心并发路径的竞态检测、`go vet` 和前端测试。用 Go 测试的详细或 JSON 输出逐项检查执行与跳过情况，禁用测试结果缓存。前端 [npm test](../../react/package.json) 只匹配 `src/lib/*.test.js`，浏览器交互需另测。必测场景跳过时保留待验收状态。
- **隔离数据库**　[协调与共享池](../../internal/coordination/store_test.go)使用 `WB2API_TEST_POSTGRES_DSN`。[历史 PG](../../internal/responsehistory/sqlstore_test.go) 单独使用 `WB2A_HISTORY_TEST_POSTGRES_DSN` 和库名 `wb2a_history_test`，[流量 PG](../../internal/metricsstore/traffic_test.go) 使用 `WK_TRAFFIC_TEST_POSTGRES_DSN` 和库名 `wb2a_traffic_test`。统一使用构建机回环地址 `127.0.0.1`，同名测试库通过独立实例及端口隔离。[历史 Redis](../../internal/redisstore/response_history_test.go) 需要 `WB2A_TEST_REDIS_ADDR` 指向临时回环实例并设置 `WB2A_TEST_REDIS_ISOLATED=1`。在对应模块受影响时执行，不能用协调库测试通过替代历史或流量测试。
- **冷启动检查**　涉及共享账号池、采集或启动路径时，按部署手册使用约 41 个假账号和隔离 PG。就绪后直接启动 4 路 SSE，同时观察健康、状态、路由和租约释放至少 180 秒。不能先访问状态接口预热。该场景独立于 WT-05 的扩容压测。
- **组合检查**　三种协议的流式与非流式、三家供应商、客户端取消、未知费用、分组变化、并发排队和混合版本。执行 [WT-05 基准](05-storage.md) 前后对照及 [WT-01 发布演练](01-deploy.md)，记录指标及差异。
- **回退边界**　尚未集成的任务保留分支排查。已集成的代码按依赖逆序撤回独立改动并复验，不覆盖其他工作。涉及新数据格式时先核实旧版可读写性，不能用代码回退代替数据修复。实际发布另按 [项目约定](../../AGENTS.md) 和部署手册执行。

## 决策与实施记录

下列记录按时间追加。未提交的工作以集成工作区和已核对的文件清单为准。

### 2026-12-16 · 方案复核 · 规划中

复核 `6082c61` 后，将 WT-01 与 WT-10、WT-02/03 与 WT-04 的依赖拆为先约定行为、后替换实现。补充未提交文档的分发方式，避免新建工作区缺失任务说明。仅审查静态设计，尚未创建工作区或执行演练。

### 2026-12-16 · 反例复核 · 规划中

补入无提交时的版本重建、阶段验收依据和独立测试环境。确认同一二进制的两个 release 不能证明跨版本兼容，专题依赖表不能代替前一阶段验收。

### 2026-12-16 · 阶段 0 基线及首轮派工 · 实施中

集成版本为 `6082c61` 加本轮增量。工作区均在 `C:/Users/10403/.codex/worktrees/wb-rf-<代号>/WorkBuddy2API`，分支为 `refactor/<代号>`。各准备工作区的十二篇规划、根 README、AGENTS 与忽略规则已逐字节比对。现有工具改动和历史前端文件不属于本轮，未复制进工作区。

| 代号 | 负责人及写入范围 | 验收依据 |
|---|---|---|
| integration | WT-00 负责接口、公共入口、`scripts/test-overlap-server.py` 新旧版本与回退演练、`internal/server/body_limit_integration_test.go` 配置回归、集成、记录与验收。C 独立审查接口、配置环境覆盖及构建约束 | 对照业务基线，不更改既有验收语义 |
| baseline-protocol | A 仅新增[协议回归](../../internal/server/refactor_protocol_baseline_test.go) | 六种 EOF、六种正常结束、六种晚到业务错误、三次历史持久化失败、一次已保存历史后终帧写失败 |
| baseline-pg | B 仅新增[共享池基准](../../internal/pool/shared_baseline_test.go) | 50、200、1000 个合成账号，读状态、路由推荐、获取并释放租约、双成员混合操作 |
| deploy | WT-01 独占 `scripts/seamless-upgrade.py` 与 `scripts/test-upgrade-controller.py` | 保留原参数回退值，分开推理、后台和回退预算。控制调用与管理排空共享剩余时间。停止回执不明时禁止自动回滚 |
| settings | WT-08 独占新增的请求体上限规则包及其测试，WT-00 负责 `cmd/server/config.go`、`cmd/server/main.go`、`internal/server/handler.go` 接线 | 默认 8、显式补丁 1–128 十进制 MB、兼容旧别名，沿用原锁和提交时序。保留当前环境覆盖与运行时热改的区别 |
| frontend | WT-09 独占 `react/src/` 内请求客户端、日志资源和对应测试 | 保留旧 API、取消与错误优先级、导入进度和部分回执。仅静态导入，当前[旧资源合并脚本](../../scripts/merge-frontend-assets.py)不保证保留任意懒加载分包 |

**阶段 0 实测。** 构建机 `tyy2`，任务 `wb-rf0-6082c61-20261216-a1`，Go 1.26.10、Node 22.23.4、临时 PostgreSQL 16 和 Redis 7.4。使用非特权用户、隔离 HOME 和合成数据。清除 `WB_USAGE_AUDIT_AUTH_FILE`，不运行[真实上游审计](../../internal/server/usage_return_audit_test.go)。控制器原有 14 项、前端原有 224 项和新增 22 个协议场景通过。三家重试、费用、授权、透传与交接定向回归通过。共享池 12 组短测和每组 80 次的基准均完成，未报告跨成员越权释放、额度不一致或租约泄漏。

**失败与复验。** 初次全量运行的符号链接临时目录被控制套接字与协调域检查拒绝，改用数据盘真实短路径后 `cmd/server`、`internal/lifecycle` 通过。合成短信超时测试曾实际调用 3 次而非预期 2 次，原测试单独连续 5 次通过，暂不认定原因。流量计数测试在复用测试库时读到两次累计值，独立新 schema 下该包 17 项通过。后续每轮用新 schema，不能靠放宽计数断言通过。初次全量失败保留，以上复验不等同于全量通过。

### 2026-12-16 · 阶段 1 首批集成 · 实施中

在 `refactor/integration` 依次接入 [WT-01 等待与恢复](01-deploy.md#决策与实施记录)、[WT-08 请求体上限](08-settings.md#决策与实施记录)、[WT-09 请求客户端与日志页](09-frontend.md#决策与实施记录)。发布线在旧业务上先验，配置线再用新旧二进制做交接，前端最后对照原接口。基线和首批增量均未提交、推送或部署。已关联的其余工作区保存分工时的版本，后续以集成树交接，不能从专题树直接发布。

**构建与回归。** 在上述任务目录运行，日志根目录为 `tyy2:/srv/build-server/logs/workbuddy2api/wb-rf0-6082c61-20261216-a1`。以下用量与回执来自合成环境。旧业务、新业务与稳定网关均由宿主机使用 `go build -trimpath` 构建，SHA-256 依次为 `32424f9793d9e2d72c6f204c2cb2b1aca989cc5fa033e8dfaca691374c37cbba`、`e425195c582be47f2bc702d8ee66498147256f5da3b48b3a30624b21406a3fc0`、`7a38621e06384573de498fda05efc407d5a8b56011fba409b791fa78524db815`。旧版本取自基线源码包，SHA-256 为 `0263c1afb0af853609593112a9be32c70d44163e23f9202c15b5e5c70eebef3d`。

| 检查 | 结果与可复核证据 |
|---|---|
| 全量 Go | `go test -json -count=1 -p=4 -timeout=12m ./...` 使用新流量 schema。38 个有测试的包通过，另 4 包无测试。3,382 个测试及子测试通过，跳过 `TestProxyLoad`、`TestProxyProfile`、`TestPassEncryptedBackendIntegration`、`TestLiveUsageReturnAudit`。见 `all-final.log` |
| 并发与静态检查 | `internal/settings/bodylimit`、`internal/server`、`cmd/server` 三包定向 `-race` 共 59 个测试及子测试通过。`go vet ./...` 通过。见 `race-config.log`、`all-vet.log` |
| 控制与交接 | 27 个控制器测试，1 次串行兼容，6 次进程交接与带流回切，2 次进程驱动的控制器演练通过。见 `deploy2-*`、`overlap-*-v2-*`、`actual-controller-*` |
| 冷启动 | 41 个合成账号，新服务控制口 ready 后未预热状态页。约 3.9 毫秒内提交四路流式请求，随后并发探测健康和状态。PG 中的账号数、租约数和各路由活跃请求数合计分别为 41、4、4，四流正常结束后为 41、0、0。总观察 180.3 秒，34 组健康及状态读取通过，单组最长约 611 毫秒。见 `wb_cold_*.log`。四条流没有持续 180 秒 |
| 配置对照 | 14 组输入逐项比对有效值及配置指纹或错误文案，结果一致。见 `fingerprints.sha256`。三种写入者的并发测试及持久化前失败测试通过 |
| 前端 | `npm test` 235 项通过，Vite 构建及 Chrome 回环交互通过。入口 JS 为 `index-DwRMqBwa.js`，CSS 为 `index-Cl_wrrJm.css`。保留全部 35 个 Git 旧资源并验证两个新入口引用。见 `ui1-test.log`、`ui1-build.log`、`asset-test.log`。合并首次因 Windows 换行变化失败，修正后资产检查通过，附带读取管理员清单时权限不足。已分离清单核查并在新目录独立复验通过 |

**复现范围。** 进程演练的 `--candidate` 和 `--rollback` 参数已留在仓库。进程驱动的控制器、冷启动、浏览器和指纹矩阵为本轮临时检查，后续纳入常规回归前应固化脚本。全量 Go 测试使用仓库现有前端目录，Vite 新产物在独立目录验证。尚未用发布镜像测试实际容器约束、监督器或生产账号。

**未提交的代码清单。** 以下 18 份新增或修改的代码与测试文件按仓库相对路径排序，文本统一 LF。每项 SHA-256 都已与构建机实测文件核对。清单文件 `integrated.sha256` 自身的 SHA-256 为 `673a01f2ae6a20ea41dac1e88d1f43ebd411fe446eee20d38651d9343aeaa569`。工作区另有 [.gitattributes](../../.gitattributes)、[部署手册](../../DEPLOY.md)和本套文档。连同初始分发的根 README、AGENTS 与忽略规则一起保留。没有删除或改名。

```text
f375a9d38a6a93a530bddd22c4e67c64d06d9713e745f4ca01f6079c54cf930c  cmd/server/config.go
adec651e1ab25211daedd547dd47ed4cdf3eb54040a94fd863ef8bc649f13064  cmd/server/main.go
4672154fa640745a6aea3bec7460481f6b4a4cab415701f0a2814e7ea3c1a19e  internal/pool/shared_baseline_test.go
ef85b685c2ddefacd711dbe8e0e6a73f6355c3ec5a3ca501aec2dc79fe97d850  internal/server/body_limit_integration_test.go
909c42cee31cf20ccd17970fc4f84a26223e64fcec90e512a4721c7f838952a3  internal/server/handler.go
6159b207e95ab3269413751e4c106a130bf89a0109162c9c3d035c15670330ee  internal/server/refactor_protocol_baseline_test.go
485d2d8920579a77a6993991968c4fd4eefc962c08f4572ed7fe5e6ddb76c005  internal/settings/bodylimit/bodylimit.go
76a8b0daaca46b41cd36b9052f7a4b41a5b7754eef9de2a90c959c32d894aac4  internal/settings/bodylimit/bodylimit_test.go
4fcb5a4ac78c3d5fb03e8af8595160e34fac5cc7ee2e057993940098b295f4c1  react/src/lib/apiClient.js
1b06b413aae7720a2a764fe9a155aa792a7f8f834d6543d3bb6cab8c06d11d20  react/src/lib/apiClient.test.js
f1f9215d5f0d0c547edec6792e469f8f59d173fb5997e1c8278676c1996ae5e7  react/src/lib/requestStatistics.js
59b19e165b10a0bc608a9518a81b2a83b465c08933dfc22d0dd6848773cb7786  react/src/lib/requestStatistics.test.js
7befde87fdb402ad03b2cbc36d258a6b400154f7158eee5b85e440612f24b26e  react/src/lib/useRequestLogs.js
076648dfa2049d522ddf627cb69ad767369e0d84b482e6f7eaa29ebb24e25f21  react/src/main.jsx
302d50696ccddbf5b8308001dcdd327b504244bf6bba44d192809f5dd95d8805  react/src/pages/RequestLogs.jsx
c1a795f91cf90362c7b787fde25a0183780e0f507104839a5e6c832bca6d873e  scripts/seamless-upgrade.py
b862446c73ece18def8e7a2b1a327b39f794a0018af2b1a539051e5f12b248f9  scripts/test-overlap-server.py
d33ffc511d241c7fde26b48b730b870755f945289e6207b4d0ac658d6b25e739  scripts/test-upgrade-controller.py
```

**下一步。** 继续阶段 1。先补单文件挂载中途失败、管理提交不确定和实际容器演练，再逐组迁移设置及账号查询。审查工作由本轮未实现该项的人员负责。三个专题只有首批改动通过，阶段 2 的启动条件尚未全部满足。回退按前端、配置、发布控制的依赖逆序进行，保留测试基线，不能回写历史业务数据。

**任务收尾。** 22 条测试及辅助任务均有退出记录。阶段 0 的初次全量、复验、第一轮控制器及前两次资源验证保留原非零退出码，原因和复验见上文与对应专题。最终全量 Go、竞态与 vet、控制器、同版与跨版演练、前端、资产、浏览器及冷启动均返回 0。已核对并移除两个临时数据库容器，清理可重建的构建机副本、临时 profile 和本机传输包。数据盘可用空间从任务初查约 35,700 MiB 变为清理后约 34,923 MiB，清理前约 34,200 MiB。以上为整盘读数，包含共享缓存和其他并发活动。保留脱敏日志和六个本地工作树。

### 2026-12-16 · 阶段 1 第二轮分工 · 实施中

本轮起点为上节 18 份源文件及测试、项目说明、部署手册、目录规则与 12 份规划。WT-00 核对未提交文件和哈希后分别同步至 `deploy`、`settings`、`frontend`。各线仅提交工作区差异供独立复核，仍不创建 Git 提交。验收和后续排期使用本节之后的实际记录。

- WT-01 负责控制器及其测试、`cmd/server/healthcheck_proc*` 和就绪步骤观测。新增测试要区分进程身份不明与确认无关、长流和管理写保护。WT-00 负责构建、容器级演练和交接核查。
- WT-08 在本轮独占 `internal/server/handler.go` 中的配置整理，对该文件的写入权由 WT-00 暂时移交，合流后交还。负责拆出配置读写服务、校验与脱敏视图，迁移排程和短信设置，接入现有持久化回调，验证文件挂载中断。允许修改 `cmd/server/config.go`、`internal/settings/` 及配置相关服务文件。保留字段、默认值、锁顺序和提交保护。WT-00 独占 `cmd/server/main.go`、`cmd/server/overlap.go` 与指纹/提交验证。
- WT-09 负责 `react/src/`，继续拆分鉴权、导航、账号、设置和资源查询，处理变更失效、草稿、管理提交及部分成功。构建产物与锁文件在范围外。
- 集成顺序、回退边界和审查标准沿用前述手册。阶段 2 的注册、执行、授权与取消契约在阶段 1 通过后按专题冻结。

### 2026-12-17 · 阶段 1 集成验收 · 已验收

基线 `6082c61` 加集成树未提交补丁。实际交付路径、分工见上节。构建机日志 `tyy2:/srv/build-server/logs/workbuddy2api/wb-rf1-6082c61-20261216-b2/`。新增或修改的 82 个源码、测试及脚本相对路径和 LF 规范化 SHA-256 见 `stage1-source.sha256`，逐项核对通过，清单本身为 `0048fcb11c841e202b2fffd51f875f84d29c216d1592793c8746d0060c278ea4`。未删除或改名，另保留根目录说明、属性、忽略规则和 12 篇规划。无 Git 提交、推送、生产部署、真实上游或线上数据操作。

| 验收范围 | 结果 |
|---|---|
| 后端 | 首次 `stage1-all.log` 中 CodeArts 的 `TestRightsRedirectBoundsCancelAndTimeout/timeout` 未通过请求边界检查。没有证据将原因确定为主机负载。保持 30 ms 和调用次数断言，单独连续 10 次均通过。换独立流量 schema 后全量 `go test -json -count=1 -p=4 -timeout=12m ./...` 通过 39 包、3,442 个测试及子测试，4 包无测试。跳过两项显式代理负载与剖析、pass 加密后端集成、真实上游审计。见 `rights-repeat.log`、`stage1-rerun.log`。单独 `go vet ./...` 通过 |
| 发布与配置 | 45 个控制器测试、21 个模拟指针和监控窗口测试通过。`probe2.log` 的 44 个进程及就绪检查、`settings5.log` 的 290 个定向竞态测试及子测试通过，计数有重合。14 组配置与指纹对照通过。跨线审查发现的候选停机前复查、配置探测、目录同步、watch 自锁和旧草稿回写均有整改及回归。见 [交接记录](01-deploy.md#决策与实施记录) 和 [配置记录](08-settings.md#决策与实施记录) |
| 真实演练 | 同版和混合版进程正向及回切，Docker 混合版双向演练通过。观察窗口 300.9 秒，66 个有效样本。指针与监督器用规范化模拟输入，不涉及真实外层发布脚本。旧业务从基线入口、首轮测试与支持文件构建，SHA-256 为 `ba3ca6680c90b679fa9bc3f5f2d0e4bc4e22bffe087a1ff9fe9329571b41cf62`。候选为 `6e45d737dff014ff5dc4fad7b46357939aaccffb57e84494a4d487402d20469c`，稳定网关为 `c3a41b65749c0cb9669876a0c78c305595c78f89aae102767ffb52e7cc9dfa6e` |
| 前端 | 261 项测试通过，独立生产构建和 Chrome 真实页面回环合成测试通过。账号刷新、异步采集完成、UID 冲突、重启反馈和超时零值已复核。见 [前端记录](09-frontend.md#决策与实施记录)、`ui6-test.log`、`ui6-build.log`、`ui6-browser.log`。当前仍有静态入口体积提示，最终发行包另验 |

下一轮以此处核对的集成树为准。先为三条旧推理路径提供独立文件和可编译的共同契约，再分发至 `refactor/provider` 和 `refactor/inference`。其余工作树不作为后续集成来源。阶段 5 需在最终版本重新运行跨阶段验收。

### 2026-12-17 · 阶段 2 契约与文件移交 · 实施中

起点为上节源码加 WT-00 的六文件拆分。将原 `handler.go`、`codearts.go` 中的 Chat 执行体移到 [workbuddy_chat.go](../../internal/server/workbuddy_chat.go)、[codearts_chat.go](../../internal/server/codearts_chat.go)，保留 [raccoon_chat.go](../../internal/server/raccoon_chat.go)。目录、分发、历史归属和 Responses 输入检查由 [provider_routes.go](../../internal/server/provider_routes.go) 委托。先复用旧逻辑，注册表暂为空类型。共享 [contract.go](../../internal/inference/contract.go) 定义四项结果、重试前置条件与一次性终结。构建机 `s2base.log` 中 42 项定向用例通过，尚未验收新执行行为。

- `C:/Users/10403/.codex/worktrees/wb-rf-provider/WorkBuddy2API` 对应 `refactor/provider`。WT-03 独占注册表、适配器、`internal/provider/`、`internal/providers/`、会话命名空间和专题 03。三条 Chat 方法签名不变，新增准备及分类函数通过 WT-00 接入，测试供应商只可逐实例注入。
- `C:/Users/10403/.codex/worktrees/wb-rf-inference/WorkBuddy2API` 对应 `refactor/inference`。WT-02 独占三份 Chat 文件、执行引擎、新增执行辅助与专题 02。保留原 runtime 结算句柄。每个统计对象调用 `st.bindExecution(r)`，由 `st.execution.OutputStarted()` 查询外部输出，并用 `st.execution.RecordAccounting(settlement, release)` 报告每次终结结果。WorkBuddy 走 `st.done()` 的扣费及释放由 WT-00 接线，其他早退与已发送结算由 WT-02 接线。一次终结仅记一次，未知结果不得被后续成功覆盖。
- WT-00 保留 `handler.go`、`logging.go`、`anthropic.go`、共享契约与 `internal/inference/observation.go`，负责最外层协议输出、历史、结算证据和跨线接线。先合供应商，再合执行层。第三方审查授权、重放和费用证据，重新跑基线及竞态后才进入下一阶段。各分支只同步经核对的未提交差异，不提交、推送或部署。

### 2026-12-17 · 阶段 2 联合验证 · 已验收

交付版本为集成树未提交增量。构建机相对路径及哈希清单 `stage2-final-source.sha256` 共 126 项，SHA-256 为 `759eed2e7dd5d93c5aa07a715ab34a4655cec32e95bc63e3ef20324fc98f2a35`。同一日志目录的 `stage2-source.sha256` 是普通 429 兼容修正前的快照。记录日期沿用构建机日志，其时钟已到 12 月 17 日，桌面环境日期仍为 12 月 16 日。

- WT-03 先合入，WT-02 随后接线。初次构建出现注册构造环，再次验证遇到两条新增样例对旧行为的预期错误，见 [WT-03 纠偏](03-provider.md#决策与实施记录)。联调 `s2i1`、`s2i2` 分别通过 187、193 项。独立审查发现的重放与结算、终帧四项问题已修正，代理选择后的授权复核和重定向防护也经增量复审，见 [WT-02 记录](02-inference.md#决策与实施记录)。
- 第一次全量 `stage2-all.log` 的普通 429 状态不兼容和 `TestGrowthPrivateRouteHasHardActiveLimit` 申请本地代理失败均留档。前者已恢复原 503，后者未更改代理实现和断言，单独未能复现，原因不确定。两个用例及未知交付回归各跑 10 次，`s2i3.log` 共 190 项均通过。
- 换隔离流量 schema 后，`stage2-final-all.log` 全量通过 41 包、3,602 个测试及子测试。3 包无测试，仍跳过主动代理压测、剖析、pass 加密后端与真实上游审计。`go vet ./...` 通过。`stage2-final-race.log` 重点覆盖供应商、推理、协议、授权和费用回执，竞态检查通过 486 项。定向、全量和竞态有重叠，不能累加。仅使用合成数据，没有生产调用或发布。

### 2026-12-17 · 阶段 3 契约与移交 · 实施中

基线为 `6082c61` 和上一节已验收的增量，另含 WT-00 拆出的独立文件、非流式接线和兼容测试。每棵分支均按 LF 内容哈希核对所有修改和未跟踪文件，历史前端资源按原始字节同步。三线分别维护对应专题和合成测试，按 WT-04、06、07 合流。保留当前持久格式与阶段 2 记录的授权、错误、历史、记账和释放约束。

- `C:/Users/10403/.codex/worktrees/wb-rf-protocol/WorkBuddy2API` 的 WT-04 独占 `internal/upstream/sse.go`、解析辅助与 `internal/server/{responses_stream,responses_output,responses_input,anthropic}.go`。WT-00 提供 [ChatEventSink.WriteChatEvent](../../internal/upstream/chat_event.go)。按序同步传递规范化帧、错误和结束，`Synthesized` 区分补发结束标记。保留帧中 choice、工具索引、字段缺省、usage 和原因，接受者只读。协议转换可直接消费结构化成功结果，[旧写入和 HTTP 错误](../../internal/server/converted_chat.go) 保留兼容。WT-00 负责 Responses 入口和三条供应商 Chat 接线。复验六种 EOF、交错工具、背压、取消、读写错误和历史。
- `C:/Users/10403/.codex/worktrees/wb-rf-accounts/WorkBuddy2API` 的 WT-06 独占 `internal/server/{account_registry,account_batch,account_details,account_transfer_v2,workbuddy_account,codearts_account,raccoon_account,raccoon_import}.go`、新账号服务及导入、分组业务辅助。沿用复合身份、旧 UID 入口和 `accountAdminMu` 的原锁边界。不得改任务执行和手动刷新。检查旧批次一次提交、复合批次逐项回执、同 ID 隔离和改组冲突。
- `C:/Users/10403/.codex/worktrees/wb-rf-jobs/WorkBuddy2API` 的 WT-07 独占 `cmd/server/raccoon.go`、`internal/collection/`、`internal/collectionservice/`、`internal/server/{raccoon_refresh,codearts_refresh}.go` 及任务专用辅助。保留 `runRaccoonRefresh(ctx, rt, manager)`、`ScheduleRaccoon(ctx, rt, manager, account, now) error` 兼容入口和既有 HTTP 方法签名。以供应商、账号、资源、权限选项、凭据代际区分工作。手动操作沿用请求上下文、原始错误和同步回执，取消不得影响其他等待者。普通队列继续按 `collection.Request` 返回 `Job`。续期及恢复沿用 runtime 持久意图，不增加外层重试。复验慢账号、手动碰撞、请求间隔、暂停排空和中断。
- 共享 `handler.go`、`main.go`、生命周期与各 runtime 未拆出的部分继续由 WT-00 负责，变更签名先协商。完成后换人交叉复审，与 WT-09 联调复合回执、缓存失效及第四家模拟供应商。

交接前 `s3base.log` 定向测试 4 包共 202 项通过，含结构化聚合、工具与用量、HTTP 错误回退、协议基线、账号和调度兼容检查。此处未验收各专题新实现。

### 2026-12-17 · 阶段 3 首轮全量与抗干扰修正

- 首轮全量中，`TestWatcherStatePersists` 等待 15 秒未观察到测试预算与入账数。隔离复跑原用例 10 次通过。持续运行的 handoff 包单独跑 10 次共 90 项通过。暂不把任一现象归为已确认的生产故障。
- 静态核对发现 `TestQueueCancelFullAndTimeout` 通过无限轮询捕捉 30 毫秒的排队状态。如果调用线程错过整个窗口，测试就不再有机会看到排队。改为用 Go 的 `testing/synctest` 在已阻塞后明确检查排队，再验证容量、取消和原来的超时。流式夹具在断言异常时也必须释放阻塞。保留生产网关语义和原断言。
- 另有与首轮超时尚未建立因果关系的持久化竞态。值班器在互斥区内取快照、区外写文件，预算调整与入账并发时，较早的快照可能后写入。应串行化从取快照到原子替换的过程，保留状态锁外落盘。

### 2026-12-17 · 阶段 3 验收

- 交付以集成树为准。`stage3-final-source.sha256` 覆盖 181 项源码、测试和脚本增量，清单 SHA-256 为 `7e7b488d50351225d79215b2c048b47badb1eb87bdc89069028bb0433b376705`。此前 `stage3-source.sha256` 为修正网关测试和记账持久化之前的检查副本。
- 原全量日志确认 `TestQueueCancelFullAndTimeout` 在 12 分钟测试超时时仍未结束。值班器入账用例的 15 秒超时原因未能单独复现。已保留原检查，不放宽预算或入账断言。另加独立存盘锁及并发充值、记账和重建检查。修正后的 4 个目标用例各执行 3 次，`s3watchfix.log` 共 12 项竞态检查通过。
- `stage3-final-all.log` 全量 41 包、3,709 个测试及子测试通过，3 包无测试。4 项跳过仍为主动代理负载、剖析、隔离 pass 和真实上游。`go vet ./...` 通过。`stage3-final-race.log` 关键竞态检查通过 607 项。各轮不重复计总数。
- 四家离线联调复验流式、直接聚合和旧 JSON 交付，包含旧密钥拒绝授权、显式组、历史及会话隔离。见 [WT-04](04-protocol.md#决策与实施记录)、[WT-06](06-accounts.md#决策与实施记录)、[WT-07](07-jobs.md#决策与实施记录) 与 [WT-09](09-frontend.md#决策与实施记录)。Node 261 项、Vite 和 Linux Chrome 回环检查通过。
- 冷启动为本阶段 `s3fix1` 中间版本。未预热，约 3.3 毫秒提交四路，临时 PG 观察到 41 个账号、4 条租约和 4 个活跃请求。四流收尾后为 41、0、0。总观察 180.3 秒，34 组健康及状态读取通过，最长约 400 毫秒。四条流本身没有持续 180 秒。最终组合须重新验收。仅使用合成输入，未向生产发布。

### 2026-12-17 · 阶段 4 存储与生命周期交接

- 以阶段 3 验收树为共同起点。WT-00 先交付仅供基准启用的分项测量、[展示查询契约](../../internal/pool/display.go)和原实现适配。新 `ReadDisplay(ctx, model)` 返回 `DisplaySnapshot` 或错误，包含同一采样的账号、汇总、容量、版本和时间。旧适配只用来编译对照，WT-05 完成一致读取后才由 WT-00 接到 `/status`。不让展示数据参与授权、准入、健康检查、最终选号和管理更新。
- `C:/Users/10403/.codex/worktrees/wb-rf-storage/WorkBuddy2API` 的 WT-05 维护 `internal/pool` 和 `internal/coordination` 及专题 05。先复测原实现，保留同一工作量的对照和独立锁等待采样。调整读写边界和回滚快照，不换数据库、不启用新存储布局，不改成员存活、计费和版本兼容语义。先验证其与旧编排的组合。WT-00 负责展示入口和回归。
- `C:/Users/10403/.codex/worktrees/wb-rf-lifecycle/WorkBuddy2API` 的 WT-10 在本轮独占 `cmd/server/main.go`、对应新启动文件、`internal/lifecycle/` 和专题 10。WT-00 在接回前不改主入口。沿用 [FlushChecked](../../internal/pool/upgrade.go) 等待所有写入者后刷盘并传播错误的契约，旧版 Close 方法的错误按组件收集，所有依赖关闭后再释放成员锁。先与未优化的存储单独验证，覆盖启动中断、控制和 TCP 监听失败、服务异常返回、重复停止及晚完成写入。
- 合流先 WT-05、后 WT-10，第三人复查两版并行时的事务、租约和成员锁。每项先在独立源码副本验证。最后重跑相同版本、混合版本、长流、回切和冷启动。

### 2026-12-17 · 阶段 4 调用方和清理责任

- WT-10 增领 `cmd/server/codearts.go` 和 `cmd/server/raccoon.go` 的启动、停机衔接。由 WT-00 提供 `UIDWatcher.StopAndWait`、`reqproxy.Manager.CloseChecked`、`session.Router.StopGCAndWait` 以及 `redisstore.Close`，分别等待值班循环、代理内部任务、会话 GC 与已接纳的异步镜像。旧方法保留。先拒绝新的后台启动，在等待时不占用业务数据锁，最终关闭失败要向上返回。
- WT-00 维护进程演练脚本，显式指向待测候选二进制并记录摘要。混合版本的旧进程仍使用基线产物。展示入口单独接线，避免把存储和生命周期变化带入对方的独立检查。

### 2026-12-17 · 阶段 4 合流与阶段 5 独立审查

- WT-05 先在旧编排上独测，WT-10 再在旧存储上独测。WT-00 接回两线时单独合并 `pool.go` 的 `StopFlusher` 和测试，保留 WT-05 的采样时间投影。WT-00 还负责自动取号完成回执、`collection.SnapshotMetadata`、状态和容量入口、三家准入失败回执、进程交接与数据库演练。独测数据及首次超时见 [WT-05](05-storage.md#决策与实施记录) 和 [WT-10](10-lifecycle.md#决策与实施记录)。
- 三位未参与对应实现的审查代理分开复核推理与结算、账号与任务、控制与前端。分别发现没有返回租约句柄时丢失释放证据、CodeArts 等待限速后仍可使用已失效的账号信息、两个配置页面在读取失败时仍可提交。WT-00 处理首项，另两项由已释放的专题工作区承担，按原集成内容校验后仅取下列文件。
- `wb-rf-storage/WorkBuddy2API` 承担目录复核，仅改 `internal/codeartsruntime/discovery.go`、`internal/providers/codearts/models.go` 和两包各自的 `model_request_check_test.go`。范围和回退见 [WT-07](07-jobs.md#决策与实施记录)。
- `wb-rf-lifecycle/WorkBuddy2API` 承担配置交互，仅改 `react/src/main.jsx`、`pages/AutoEnroll.jsx`、`pages/AutoEnrollAdvanced.jsx`、`components/GrowthConcurrency.jsx`、`lib/useSettingsActions.js`、`lib/growthConcurrency.js`、`lib/growthConcurrency.test.js` 和 `scripts/test-console-browser.mjs`。前端子目录均相对 `react/src`。两棵树沿用本手册前文绝对路径，未改原来已验收的存储或生命周期文件。
- WT-00 独立检查整改代码与反例。组合竞态首轮有一项失败，模拟 CodeArts 账号缺少 `ca_` 前缀，在读取校验时已拒绝，未进入预期的提交失败分支。修正夹具并增加恰好一次提交尝试和无可用模型的错误类型断言。浏览器首轮把输入框显示的 `7.0` 与文本 `7` 比较，核实抽屉和控件唯一后改为断言数值 7、12，保留请求次数与草稿保护检查。

### 2026-12-17 · 最终构建和交接证据

最终验证基于 `refactor/integration` 的 `6082c615924d0de91b36a2cb19339dbb91b0e0af` 加本地未提交改动。构建机记录位于 `tyy2:/srv/build-server/logs/workbuddy2api/wb-rf1-6082c61-20261216-b2/`。本节日期采用构建机日志时间。只用合成账号、回环服务及本轮私有 PG16、Redis 7.4。阶段 4 合流与阶段 5 共享以下最终版本复验结果，未重复计数。

| 核对对象 | SHA-256 |
|---|---|
| 231 项源码、脚本和测试增量的 LF 清单 `stage5-final-source.sha256` | `06a91ba4cb8a2f6d9a76607b641b15d78b4ca12c3de920d35371a71c2787dd9d` |
| 基线业务 | `ba3ca6680c90b679fa9bc3f5f2d0e4bc4e22bffe087a1ff9fe9329571b41cf62` |
| 演练全程使用的稳定网关 | `c3a41b65749c0cb9669876a0c78c305595c78f89aae102767ffb52e7cc9dfa6e` |
| 最终归档业务 `wb2api` | `c243746ba8f8f26a421bf11067e4002a81cb15142965211fa5fc6aec540ce03b` |
| 同次构建 `login` | `283f6762a1687fec48f3cf2a56f640daae13fbdf78bf2f1ce1e85469c39ba78f` |
| 同次构建 `handoff-gateway`，仅核对产物，演练未替换稳定网关 | `8a991bf9bbe75c7f34fd9b03861edf4ec01197d906afbbe073968951835092c4` |
| 同次构建 `source.tar.gz` | `9acd8973a6a2a9ed026c1c82499e572d91016500dfe955b8b63e2dd6e45f30f8` |

- 依照 [构建脚本](../../scripts/build-release.sh)在独立副本构建。送入 995 个白名单文件，核对归档内 997 项项目源码和资源、Go vendor、npm 生产依赖、许可证及校验清单，共 29,010 个不同路径。原有 35 份带 hash 资源逐字节保留，合并后 37 份。实际归档业务启动后，匿名回环 GET 首页、全部 37 份资源及 `/legal/source` 均为 HTTP 200，逐份 SHA-256 与产物一致。该归档供验收使用，设计记录和未提交变更另行交接。
- 脚本回归分别通过控制器 45 项、指针 21 项、静态资源合并 2 项、源码打包 3 项，Shell 语法检查通过。14 组请求体上限指纹和拒绝结果与基线逐行相同。Node 263 项全过，Vite 与 [Chrome 回环交互](09-frontend.md#决策与实施记录)通过。Vite 主 JS 仍有分块体积提示。
- 同版正向和回切都通过，启动时已有普通文件和 TCP 端口被占用均被拒绝。混合版正向初次已通过 70 秒长流和数据库断言，随后 `hold-management` 超过客户端 5 秒期限，该次 SSH 连接也中断。根据远端追踪和状态记录判断失败位置，未把断开当作成功。与 WT-10 独测的 `switch-management` 超时发生在不同动作。两者都经过稳定网关的[状态持久化](../../internal/handoff/gateway.go)。当时存在磁盘等待，尚无同一时刻的阻塞栈证明因果。
- 保持二进制和 5 秒期限，使用新的隔离库，在管理动作外记录时长并监测超过 250 毫秒的网关等待。`s5mixobs-forward.log` 与 `s5mixobs-rollback.log` 完整通过。正向暂停、切换及恢复分别为 64.6、77.9 和 13.2 毫秒。两个方向各维持 70 秒 SSE，各取得 22 次权威采样，旧租约身份、归属、栅栏未变，短流完成后仍只有原租约。收尾后租约与排队归零，未知费用增加 2 次，余额观测时间没有伪造更新。未放宽超时，不能排除高负载下再次发生。控制回执超时应重新核实现场，不能假定动作未生效。
- 最终业务冷启动未预热，提交四个并发流用时约 4.7 毫秒。PG 的账号、租约、路由活跃数依次为 41、4、4，四流收尾后为 41、0、0。共观察 180.4 秒，33 组健康和状态响应通过，最慢一组约 2088.9 毫秒。这里记录两次完整 HTTP 请求的合计耗时，不等同于单次展示快照耗时。41 仅为合成规模。
- 容器控制器回切、正向和 300 秒观察结果见 [WT-01](01-deploy.md#决策与实施记录)。最终版本保持网关与旧业务不变，未向任何生产环境发布。

### 2026-12-17 · 阶段 4 与阶段 5 验收结论

- `stage5-all.log` 的 `go test -json -count=1 -p=4 -timeout=12m ./...` 通过 41 包、3,776 个测试及子测试。三个命令包没有测试。四个显式跳过项为 `TestProxyLoad`、`TestProxyProfile`、`TestPassEncryptedBackendIntegration` 和 `TestLiveUsageReturnAudit`。未运行主动代理负载、剖析、独立 pass 集成或真实上游审计。另跑 `go vet ./...` 通过。
- 首轮关键竞态覆盖 19 包，通过 1,191 项，失败 1 项。`TestCollectionCredentialDeletionDoesNotRecreateFile` 在测试夹具创建 SQLite 的 `pool_accounts` 表时遇到 `context deadline exceeded`，尚未执行到删除和回写断言。单独带 `-race -count=5` 五次均过。保留原代码、超时和筛选范围，仅将包并发从 4 降至 2，`stage5-repeat-race.log` 最终 19 包全部 1,192 项通过，退出码 0。没有报告数据竞争，首轮初始化超时未确定根因。
- 两名独立复审者再次检查整改后的三家准入与释放证据、目录请求及配置保护，没有发现新的必改问题。剩余风险为管理控制偶发超时、50 账号权威状态读取尾延迟回退、1000 账号混合访问仍有锁争用、前端体积警告和未验证的真实环境行为。保留本期存储布局，后续分开验证队列与租约拆分。当前验收覆盖重构目标，不能代替生产发布前检查。
- 交接范围为 92 个已跟踪文件的修改和 156 个新增文件，合计 248 个。除源码增量清单外还含 12 篇重构文档及根目录的 `.gitattributes`、`.gitignore`、`AGENTS.md`、`README.md`、`DEPLOY.md`。本地交付目录 `E:/DeepSeekHarness/上游/outputs/WorkBuddy2API-refactor-6082c61/` 含 `refactor.patch`、`BASE.txt`、`FILES.sha256`、`stage5-final-source.sha256` 和 `SHA256SUMS`。前两行基准信息依次为基线提交和补丁应用后的 Git 树 ID。变更文件清单按 LF 计算，未刷新仓库内的历史构建资源。
- 重建时从上述基线的干净检出开始，先执行 `git apply --check refactor.patch`，核实后再应用，路径按交付文件实际位置指定。不要将补丁重复应用于已含未提交改动的集成树或原始脏工作区。WT-00 用两份独立临时索引验证应用前后 Git 树 ID 和全部改动文件摘要，原有索引与提交历史保持不变。上线和数据迁移仍须单独执行。

### 2026-12-18 · 首帧性能专项

基于生产提交 `4c057ee` 的独立工作树已完成账号池、代理巡检、路由计时的隔离测试。全量运行中的 Unix socket 路径问题在数据盘短目录整包复测通过。结果和复现边界见 [WT-05](05-storage.md#2026-12-18-首帧延迟优化验证)。该版随后已于 12 月 19 日上线。

### 2026-12-19 · 高压调度与状态读取

以 wb-ttfb-20261218-01 的源码为基线，在独立工作树增量实现 WorkBuddy 等待期间借用空闲账号、共享准入减少重复抢占、展示凭据引用排队合并。旧队列入口、协调格式和发送复核保持兼容。已完成隔离合成对照、跨实例和竞态验证。详见 [WT-05](05-storage.md#2026-12-19-高压调度与状态读取)。本轮尚未提交、推送或部署。

### 2026-12-19 · 首次分配与大缓存预留

在 `f9fcc6f` 的 WorkBuddy 路由上合并新会话首次绑定与名额领取，保留已有队列及会话迁移接口。无协调格式变更。验证范围、初次失败及复验情况见 [WT-05](05-storage.md#2026-12-19--新会话首次分配--隔离验证完成)。未提交、推送或上线。

### 2026-12-19 · Anthropic 协议与路由协作

以 [WT-04](04-protocol.md) 为主，WT-05 只延后外层转换请求的会话切换确认。保留原有公共 Chat 与 Responses 入口。

在 `158cec2` 上以 `refactor/anthropic-20261219` 独立工作树集成。沿用 Chat 分发、计量和会话版本检查，未修改存储格式或依赖。`tyy32` 分组回归、定向竞态和全量静态检查通过，跳过项与源码指纹见 [WT-04 隔离验证](04-protocol.md#隔离验证)。尚未提交、推送或部署。

### 2026-12-19 · 二次复审集成计划

WT-04 负责协议与计量，WT-05 负责同步交付确认。按同一快照验证八项复现条件，核对共享 Chat、Responses 和 Messages 的差异，保留前一轮补丁作为回退依据。

八项修复和对应回归已集成。二次审查补充同一批次 ID 唯一性、重复名称前缀、异常计数与桌面缓存别名的处理和测试。`tyy32` 分组回归、上游包复验、定向竞态及静态检查通过。验证范围、跳过项和兼容限制详见 [二次验收](04-protocol.md#二次验收)。本轮未提交、推送或部署。
