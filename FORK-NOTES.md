# sub2api-kong

[Wei-Shaw/sub2api](https://github.com/Wei-Shaw/sub2api) 的 fork，用于自用部署的定制。
上游以 LGPL-3.0 授权，本 fork 同样以 LGPL-3.0 发布，自 2026-09 起在其基础上修改。

**改了什么看 git**：`git log --oneline <当前 base>..main` 是定制清单，diff 是细节（改动不在文件头
重复标注）。本文只写不随版本变化的东西——约定、规则、流程。

## 定制的边界

只碰下面这些东西，上游其余部分一律不动——定制面越窄，越能持续跟上上游的 bug 修复。

- **codex 票的被动观测**（收票与请求特征，设计见 `DESIGN-codex-ticket.md`）
- **OpenAI 账号指纹测试**（设计见 `DESIGN-openai-fingerprint-test.md`）
- **OpenAI 账号消耗节奏**（旧版选号的重排，设计见 `DESIGN-openai-account-pace.md`）
- **Codex 模型目录的上下文窗口折算，以及按 key 的 Codex 客户端设置**（窗口要不要抬、按模型的窗口与自动压缩位置，
  设计见 `DESIGN-codex-compact-limit.md`，挂点见下文）
- **Codex 模型目录的版本存档与多数对外**（目录全文按版本存档，对外版本由分组内最高一档账号的观测计票决定，
  设计见 `DESIGN-codex-catalog-consensus.md`）
- **发往官方 ChatGPT 后端的请求体 zstd 压缩**（省出站流量，见下文挂点一节）
- **OpenAI 上游不声明压缩**（OpenAI profile 的连接池不让 Go 自动加 `Accept-Encoding: gzip`，与官方 Codex 一致，见下文
  挂点一节）
- **OpenAI 请求的逐请求字节数**（用量行请求特征里的 `bytes`：客户端一侧与经各账号、各出口的上游消息体字节，用于核算
  带宽，设计见 `DESIGN-openai-request-bytes.md`）
- **前端展示调整**（账号页：OpenAI Pro 20x / Pro 5x / Pro Max 只有 7d 主窗口，不显示 5h；管理员用量页：用户列可在列设置里隐
  藏；延迟列的生成速度估计在共用的 `UsageTable.vue` 里，管理员与普通用户的用量页都会显示）
- **OpenAI 账号会话数上限**（软上限，设计见 `DESIGN-openai-session-limit.md`）
- **codex 响应的 `x-reasoning-included`**（设计见 `DESIGN-codex-reasoning-included.md`）
- **OpenAI 请求体快速路径**（跳过必然不改写的处理、复用顶层查找，设计见 `DESIGN-openai-request-body-fastpath.md`）
- **OpenAI 请求体内存**（少留副本、少做复制：出站 zstd 流式压缩并在上传完放掉正文，
  入站 zstd 不拼接、复用解码器，item id 清洗与身份改写一次写出结果，设计见 `DESIGN-openai-request-body-memory.md`）
- **账号计划执行端用到的管理端点**（按到期时间指定重置卡的用卡端点，设计见
  `DESIGN-openai-plan-reset-by-expiry.md`）
- **请求存活续期**（并发槽与会话登记在请求进行中续期，设计见 `DESIGN-request-liveness.md`）
- **账号选择与 credits**（计划输入生效时的定层、两轮排序、credits 层与容量视图，设计见
  `DESIGN-openai-plan-dispatch.md`）
- **用量页的 API 密钥使用分布**（普通用户用量页按 API key 汇总的图表与它的查询端点，见下文挂点一节）
- **API Key 项目统计页**（每个 key 的模型 × 档位分布与 token 曲线，设计见 `DESIGN-api-key-project-stats.md`）
- **OpenAI 账号降档哨兵**（上游不认服务分组里某个账号自己刚签发的票时关掉它的调度、测指纹确认，只止损不恢复；账号被上游限制、输出憋到
  生成完才返回时停用、复测、恢复后减半接回，设计见 `DESIGN-account-downgrade-guard.md`）
- **指纹巡测**（按固定节奏给每个 OpenAI OAuth 账号跑指纹测试、留存原文，异常时加密采样与扩散检查，只记录不处置，设计见
  `DESIGN-openai-fingerprint-monitor.md`）
- **额度用尽时 Codex 认得的回包**（Responses 端点上额度类的拒绝回 `usage_limit_reached`，见下文挂点一节）
- **给受保护方留额度**（计划规则暂停的账号只作兜底；其他用途共用的放行额度，设计见工作区 `DESIGN-work-reserve.md`，见下文挂点一节）
- **fork 自身必须适配的部分**（版本检查、发布标识）

另有几个可提给上游的修复，排在定制清单最前面（见下文挂点一节开头标题带“可提给上游”的几小节），上游合并后在 rebase 时丢掉。

有三处是**结构性的、不随上游版本变化的约束**，值得写在这里而不是只留在 commit 里：

- **版本检查必须指向本 fork。** 否则上游每发一个新版就提示一次更新，点下去会把定制覆盖成
  官方版。这是 `githubRepo` 那处改动存在的全部理由。
- **新增数据结构不走 ent。** 上游把 ent 生成代码全部入库（三百多个文件），加一个 schema 就会重新
  生成 `ent/migrate/schema.go`、`ent/mutation.go` 等上游每周改动数次的文件——生成代码的 rebase
  冲突是最难手工解决的那一类。所以：账号级配置存进已有的 `accounts.extra`（jsonb），新表用
  `migrations/9xx_kong_*.sql` 加手写 `*sql.DB` repository。上游自己就有这个形态可照抄
  （`audit_log_repo.go`、`auth_cache_invalidation_outbox_repo.go`）。
- **容器部署下不要用面板上的就地升级/回滚。** 它替换的是容器可写层里的二进制，重启即回到
  镜像版本，"升级成功"是假的。代码层面**故意不加门控**——上游对这几个函数有测试，禁用等于
  连带改上游测试文件，白白扩大 rebase 冲突面；而改了 `githubRepo` 之后最坏结果只是"重启后
  白升一次"，不再有覆盖定制的风险。换镜像才是正道。顺带一个反直觉点：上游的 `BuildType`
  （`source`/`release`）看着像天然开关，但它只被透传给前端展示、**没有任何门控**。

## 维护约定

各定制自己的挂点与复核项在下一节；这里只放对所有定制都成立的约定。

| 约定 | 原因 |
|---|---|
| **定制清单就是 `base..main`，按主题保持少数几个提交** | 次序固定：**可提给上游的修复**（英文 conventional commit，只改上游文件、不引用任何 fork 符号）→ fork 适配（CI、发布、版本检查）→ 功能后端 → 功能前端 → 文档。上游修复紧贴基线，才能原样 cherry-pick 到上游提 PR，上游合并后下次 rebase 直接丢掉；功能的后续修改用 `--fixup` 并回对应提交，不在 main 上堆增量。每个提交都必须能独立编译、通过测试 |
| 定制测试用 `*_kong_test.go` | 独立文件名，不与上游测试文件冲突 |
| **包级标识符也加 `kong` 前缀**，不只是文件名 | 通用辅助函数名在上游的大包里很可能已经存在——实测 `asString`、`nullString`、`ptrInt64` 三次都撞了。更麻烦的是反向：上游将来新增一个同名函数，会让我们的文件直接编译失败 |
| **本地验证必须带 `-tags=unit`**（CI 的口径是 `make test-unit`） | 上游有大量测试文件带 `//go:build unit`。不带标签跑，那些文件根本不参与编译——`ptrInt64` 重名就是这样躲过本地验证、直到 CI 才暴露的 |
| 我们自己的新文件用 `kong_*.go`，其测试用 `kong_*_test.go` | `*_kong_test.go` 那条约定针对的是**给上游文件加测试**（避免与上游的同名测试文件冲突）。自建文件不存在这个风险，测试名跟着源文件更好找 |
| **不改 Go module path** | 仍是 `github.com/Wei-Shaw/sub2api`。改它要动几百处 import、制造巨大 rebase 冲突面；本 fork 只构建镜像、不作为库被引用 |
| **不改 `backend/cmd/server/VERSION`** | 版本优先级是 `--build-arg VERSION` > git tag > 该文件，走 build-arg 即可 |
| CI / Security Scan 只在 `main` 与 PR 上触发 | 上游的 `on: push` 无分支过滤。本 fork 会持续 push `base/*` tag 归档上游基线，不限制就每个 tag 都跑一遍全量 CI——跑的还是纯上游代码 |
| CI 不跑 macOS 的 `shell` job | 它只检查上游 `deploy/` 下的安装与 compose 脚本；本 fork 不改 `deploy/`、部署用自己的 compose，而 macOS runner 常排队 15 分钟后被取消。rebase 时上游改到这个 job 会冲突，保持删除；哪天要改 `deploy/`，就在本机跑 `deploy/tests/` 里对应的脚本 |
| **不要跑 `wire generate`** | 多项定制的装配是手工写在 `cmd/server/wire_gen.go` 里的（各定制的具体装配在下一节），wire 生成不出这几行。重新生成会把它们抹掉，而编译不会报错——只会让功能静默失效 |
| 接转发链路用「可选依赖 + setter」 | `OpenAIGatewayService` 的构造函数参数表很长且是上游高频改动面。加字段 + `SetKongTicketObserver` 这类 setter 能把改动收在一处，未注入时所有接入点退化为空操作 |
| 前端定制放 `frontend/src/features/<主题>/`，上游文件只做单行追加或单处替换 | 各定制碰上游的点列在下一节。替换点在上游改到同一行时必然冲突，rebase 时先看这几处。定制的前端单测都要追加到根 `Makefile` 的 `FRONTEND_CRITICAL_VITEST`，CI 只跑这份清单 |
| 后端响应结构要显式写 `json` tag | 定制的 handler 常直接序列化 service 层结构体。上游那些结构多数也没 tag，但我们的响应里混着 `gin.H` 的 snake_case 字段——不写 tag 会让同一个响应里两种命名风格并存，前端类型也跟着别扭 |
| `upstream` remote 禁止 push | `git remote set-url --push upstream DISABLED` |
| `base/*` tag 必须 push 到 origin | push 后该 commit object 即归本仓库。上游会 force push、删 tag、撤 release，不这么做就得靠运气 |

## 各定制的挂点与 rebase 复核

上游文件里的接入点都是单行或判断后直接返回的短守卫（少数是函数头几行）、带 `[kong]` 注释。跟进新基线后逐节对一遍：上游改了这些位置，或
在附近新增了同类的通路，按各条说的复核。漏接一般不报错，只会让功能在那条通路上静默失效。

### 可提给上游的两个修复

codex turn-state 按账号隔离（含 WebSocket）、按 WS 的 `codex.rate_limits` 事件刷新额度。这两个提交只改上游文
件、不引用任何 fork 符号；上游合并后 rebase 时丢掉，这一小节随之删除。

- **turn-state 溯源表不设容量上限**。表里记的是「这个 blob 是我们替哪个账号发出去的」，判定口径是查无来源即不剥——
  无从判定来源就剥，等于无谓丢掉客户端的对话上下文。所以淘汰未过期条目会把「已知别家铸造」降成「查无来源」，
  failover 换号后那个 blob 又被原样送到新账号，正是这道守卫要挡的事。要设硬上限，就得在交付前先预留登记容量、
  满额即拒服；在那之前容量只由 TTL 与后台清扫约束。
- **逐轮额度只认本轮的响应头**。三条 WS 通路把**连接级的握手响应头**放进 `OpenAIForwardResult.ResponseHeaders`（供限流
  信号与 retry-after 用），而成功回调会据此回填额度。那份额度是拨号时刻的，连接池的连接活得很久——直接回填会把
  带内 `codex.rate_limits` 采到的实时水位**覆盖成旧值**（落库节流窗口 30s，一轮超过它就会发生），还会用当前时间重
  算旧的相对重置秒数。所以取额度的响应头一律经 `CodexQuotaHeaders()`，不要直接读 `ResponseHeaders`；**判据不能用
  `!OpenAIWSMode`**——WS-HTTP bridge 同样是 WS 模式，但它的 `ResponseHeaders` 是本轮真实的 HTTP 响应头，那份额度
  必须照常刷新。
- **额度的归一化只能有一份**。原生 WS 逐轮没有响应头，额度快照来自带外事件 `codex.rate_limits`
  （`parseOpenAIWSCodexRateLimitEvent`），HTTP 侧来自 `x-codex-primary-*` / `x-codex-secondary-*` 响应头
  （`ParseCodexRateLimitHeaders`）。**两者只在提取层分叉**，5h/7d 的判定（`Normalize` 按 window_minutes 比长短）与
  落库映射（`buildCodexUsageExtraUpdates`）必须共用同一份：各自归一化会对同一个账号算出不同水位，而
  `codex_5h_used_percent` / `codex_7d_used_percent` 是调度阈值的输入，不一致不报错、只会让调度照两个矛盾的数做
  决定。

### 可提给上游的出站身份修复

读设置失败时沿用上一次的出站客户端身份（设计见 `DESIGN-settings-client-identity-stale-on-error.md`）。这个提交只改上游
文件、不引用任何 fork 符号；上游合并后 rebase 时丢掉，这一小节随之删除。

- **出站身份四个读取的发布规则**（Codex 版本号与 UA、Claude Code 版本号、Antigravity 版本号）：回源结果经
  `publishSettingCache` 按 `Load()` 的原始返回值 CAS 发布，失效经 `expireSettingCache` 发布新的已过期条目，保存设置时的直写
  保持无条件 `Store`。上游新增出站身份类的设置读取，或改这四个读取、两个失效函数时，保持"读库出错沿用上一次的值、
  回源不覆盖期间的保存与失效"。

### 可提给上游的流式心跳修复

发给 Codex 的心跳用保活事件（首个输出之前，心跳写 `event: keepalive` 而不是 SSE 注释，其他客户端仍写注释）。只改上游文件、不引用任何 fork 符号；上游合并后 rebase 时丢掉，这一小节随之删除。

- **Codex 的流空闲计时（缺省 300 秒）只被解析出来的事件重置，注释不算**。上游静默超过 300 秒（账号被开输出审核时，首个字节
  要等全部生成完）而网关只发注释，Codex 会断开重连、白跑一次。`/v1/responses` 透传（含 Codex 的流式压缩）经
  `startOpenAISSEKeepalive` 发心跳，已覆盖；`handleStreamingResponse`（非透传）自己写注释心跳，没有改，账号关掉透传时这个问题会回来。
- **保活事件有时长上限**（`openAISSEKeepaliveEventLimit`，请求级），之后改回注释，避免上游连着却一直不出字时客户端无限等下去。

### 可提给上游的排队名额与错误详情修复

两个独立提交，只改上游文件。

- **排队名额在选号后被抢满时重新选号**（`openai_gateway_handler.go` 的 `openAISlotAcquireQueueFull` 与各入口选号循环里的一处 `continue`）：
  选号时看到已绑定账号还有排队名额，到登记排队时已被并发请求占掉，原来直接回 429，codex 收到后整个任务中断。现在重新选号，选号
  看到名额已满就按既有规则临时溢出到其他账号；每个请求最多重选 3 次，用尽仍回 429；没有会话（`sessionHash` 为空）
  的入口不会排进这个小队列，照旧直接回 429。不能把该账号排除掉再选，那样会把整个会话改绑
  到别的账号。`openai_account_scheduler.go` 的高级调度对已绑定账号不看排队数，重选仍会选中它，这条路径的行为不变（线上没有开）。
- **流内失败的错误详情只留与失败有关的字段**（`service/openai_stream_failure_detail.go`，由 `recordOpenAIStreamUpstreamError` 调用）：
  `response.failed` 带整个响应对象，原来按字节截前 2048 字节，留下的是 instructions 等对话内容，反而丢了原因。按白名单取字段，上游新增
  的内容字段不会漏进日志，残缺的 JSON 不记；`error` 也逐个字段取，因为共享账号可能在 `error.misalignment` 里收到别人的审查说明。compact 回退
  （`appendOpenAICompactFallbackRetryOps`）与流内 `cyber_policy` 的 `Body` 仍按原文截断：前者线上没有配置，后者实际收到的是不带响应
  对象的裸 `error` 帧。

### 可提给上游的推理档位记录修正

用量记录里的 `requested_reasoning_effort` 识别 Codex Ultra（报文里只是 xhigh 或 max，从 `X-Codex-Turn-Metadata` 头认出并记成 `ultra`，只覆盖 HTTP 入口）。只改上游文件、不引用任何 fork 符号；上游合并后 rebase 时丢掉，这一小节随之删除。

- **只用于记录，不写回请求体、不影响计费倍率与超时**：倍率与首字超时看的是 `reasoning_effort`（实际生效的档位），Ultra 不影响。上游若改 `bindRequestedReasoningEffort*` 的入参或上下文注入，保持 Ultra 优先覆盖 `requested_reasoning_effort` 且不挂起 `pendingPersistent`。

### codex 票的被动观测

- **HTTP 的票观测挂在 `doOpenAIUpstream`，不挂在各业务分支**。那是全部 OpenAI **HTTP** 上游发送的汇聚点（二十来个调用
  点；原生 WS 的帧与独立直发的 `video_read` 桥接不经过它，WS 见下一条，`video_read` 桥接当前不接票据观测）。逐个分支去插必漏——Responses 透传、chat-completions 转 Responses、
  messages 转 Responses、WS-HTTP bridge、alpha-search、images 桥接各自构造请求与处理响应，而漏没漏不会报错，只
  会安静地少收票。发送前记下出站头上的票、把逐轮记录器挂到出站请求的 context 上，拿到响应头后记下下发的票并收
  票。用量行在更外层由各协议组装，用 `KongFeaturesFromRequest(upstreamReq)` 从出站请求取回特征：现在取的是
  Responses 转发、透传与 WS-HTTP bridge 三处，新接一条通路就在它组装结果处加一行。
- **原生 WS 三条通路各自接入**。帧不流经 `doOpenAIUpstream`。ctx_pool（`openai_ws_forwarder_ingress.go`）、HTTP→WS
  （`openai_ws_forwarder_v2.go`）、passthrough（`openai_ws_v2_passthrough_adapter.go`）各有四类单行挂钩：上送
  帧处按**剥离之后**的帧建逐轮记录器（`KongNewWSFrameFeatures` / `KongNewWSMapFeatures`），拿到连接后收握手票
  （`CollectHandshake`；池化通路传一次性的 `ConsumeHandshakeTurnState`），读到上游事件处 `ObserveWSEvent`，结
  算处先 `RecordOutboundIfAbsent`（连接级的值：池化通路是 `SentHandshakeTurnState`，passthrough 是自己拨号时发
  出的头）再取 `Snapshot`。客户端的票可以在帧的 `client_metadata` 里，也可以只在 upgrade 头上、由本服务放进上
  游握手头，所以两处都要看。**易漏点**：passthrough 的首帧不走逐帧过滤器（它在 relay 启动前单独写上游），要单独建
  记录器；下行挂钩要放在帧类型判断之前（`response.metadata` 用 Binary 帧一样发得出来），也不能只挂在写客户端的
  路径上——客户端断连后的排空期间上游照样在发事件。
- **带内载体事件有两种拼写，WS 那种带 `codex.` 前缀**。原生 WS 上游发 `codex.response.metadata`，SSE 上是
  `response.metadata`。只认后者，WS 上的收票、请求特征与溯源登记会**同时静默失效**——票就在帧的顶层 `headers` 里，
  只是类型名对不上，调用点全部提前 return，没有任何信号。不要按前缀泛化——同一条连接还有 `codex.rate_limits` 等
  带外事件。
- **票是不透明 token，长度与指纹只作观测，不参与任何判定**。票是上游的加密认证串，长度只是明文长度的旁路泄露，上游
  一改明文结构就变（2026-09-23 就变过一次）。所以调度、拒服、交付都不看它们；用量行里的长度只作记录（发现结构
  变化靠的正是它，不要删）。**票的身份一律用内容哈希 `kongStateFingerprint`**：票的前若干字符在数周内几乎不变，"长
  度 + 前缀"式的键会让同一长度的所有票同键。
- **装配**（`wire_gen.go`）：建收票写入并 `Start`，`SetKongTicketObserver` 注入网关服务；cleanup 里
  `StopKongTicketObserver`。
- **前端：用量明细的请求特征列**（`features/request-features/`）碰上游的点全是**追加**：`UsageTable.vue` 一行 import
  与一个 `#cell-request_features` 插槽、`types/index.ts` 里 `AdminUsageLog` 的 `kong_request_features` 字段、
  管理员 `views/admin/UsageView.vue` 的列定义一项（标签用中文字面量，不加 i18n 键）。

### 账号指纹测试

- **装配**（`wire_gen.go`）：建指纹库句柄（内置库，或 `KONG_FINGERPRINT_BANK` 所在目录里的现行库）与指纹测试器，直接给
  `AdminHandlers` 赋 `KongFingerprint` 字段。内置库解析失败只记日志、让这个管理功能不可用，不阻止网关启动；换库走管理接口，不重启。
- **前端**（`features/openai-fingerprint-test/`，文案在 feature 内）碰上游的只有两处各两行：
  `AccountActionMenu.vue`「测试连接」下方的菜单项组件与它的 import，`AccountsView.vue` 的弹窗宿主与它的
  import——弹窗不能挂在菜单里，菜单关闭时菜单组件随之卸载。

### OpenAI 账号消耗节奏

- **只挂在旧版选号的第 2 层，只改顺序不改候选**。钩子全在 `openai_gateway_scheduling.go` 的
  `selectAccountWithLoadAwareness` 里：进入第 2 层处 `kongPaceBegin` + `defer finish`、
  `shuffleWithinSortGroups` 之后 `reorder`（传入随后倍率排序用的 `rateOrder`）、抢槽循环前 `finalOrder`、两处
  抢到后 `acquired`、负载读取失败分支开头 `loadFailed`。rebase 时要复核的就是这几处；上游改动这个函数时，要确
  认 `reorder` 仍在同优先级内的随机打散之后、倍率排序与 compact 分层之前——放到后面会把上游的硬约束冲掉。第 1
  层（粘性）与第 3 层（兜底等待）刻意不接：粘性优先于短期均衡，兜底等待本就不挑号。过滤条件一概不碰，所以最坏
  情况也只是退回上游的顺序。
- **参数放数据目录下的 `openai-account-pace.yaml`，不进 `config.yaml`、也不走环境变量**。要在线调：环境变量每改一
  次都要重建容器、掐断进行中的流式响应，而组件每分钟检查一次文件，改完即生效；参数又是按套餐分组的嵌套结构，环
  境变量表达不了。不进 `config.yaml` 是因为上游的 `config.go` 是高频改动面，加字段就多一处 rebase 冲突。文件不
  存在即功能关闭，改坏时沿用上一份有效配置并在日志与 Redis 的 meta 里报错。
- **装配**（`wire_gen.go`）：建节奏组件，`SetKongOpenAIAccountPace` 注入网关服务，接好计划组件之后 `Start`；
  cleanup 里 `StopKongOpenAIAccountPace`。

### Codex 模型目录的上下文窗口折算

- **挂在 `writeCodexModelsResponse`**。上游目录的 `max_context_window` 在 codex 里是「配置覆盖允许的上限」，网关按
  它 × 比例抬高 `context_window`（只往上调），客户端就不必各自配 `model_context_window` 或钉本地目录。handler
  的固定账号、分组配置、调度三条分支、上游的本地兜底与版本存档都经这个函数写出，函数体换成收尾
  （`KongFinalizeCodexModelsManifest`）再写；传给上游构建函数的 If-None-Match 一律为空串，304 由它按折算后的 ETag
  判定——否则持有折算前 ETag 的客户端永远拿不到折算结果。rebase 时上游若新增不经这个函数的写出分支，或新增传
  If-None-Match 的构建函数，要一并接上。
- **不登记目录 ETag 的对应关系**：上游按分组记住"上游目录 ETag → 对外目录 ETag"，据此改写 WS 的 `codex.response.metadata`
  事件里的 `x-models-etag`，查不到就去掉这个头。本 fork 的对外目录由版本存档选出、又随 key 的设置不同，一个分组对不上一个
  ETag，所以原来登记的那行不保留，这个头总是被去掉，客户端按自己的目录缓存时限（5 分钟）刷新。
- **开关**：环境变量 `KONG_CODEX_CONTEXT_WINDOW_RATIO`，不设置为 1（取 max），0 关闭，写错则关闭并记错误日志。
- **按 key 的 Codex 客户端设置**（设计见 `DESIGN-codex-compact-limit.md`）：收尾函数按已认证 key 的 ID 取设置（`kong_codex_context.go`，
  表 `kong_api_key_codex_context`，迁移 913），决定这把 key 要不要抬窗口、以及按模型写死的 `context_window` / `auto_compact_token_limit`。
  没有设置或等于默认时结果与只抬窗口逐字节一致。key 由写出函数从请求上下文取，各分支不必传。
  其他平台分组的目录由 `GatewayHandler.CodexModels` 生成，不经收尾函数，本功能不接。
- **设置随新建、更新 key 的请求保存**：`api_key_handler.go` 的两个请求结构各多一个可选字段 `codex_context`，Create / Update 里
  各有一处校验（在原有保存之前）和一处写入（在原有保存之后），另有一条读取路由 `GET /keys/:id/codex-context`；rebase 时上游改这两个函数
  要保持这个次序。前端在 `KeysView.vue` 的 key 弹窗末尾加一节（`features/codex-context/`），提交时把改动并进同一次请求。
- **装配**（`wire_gen.go`）：目录存档之后建 `KongCodexContextStore`，`SetKongCodexContext` 分别给网关服务与 `apiKeyHandler`。

### Codex 模型目录的版本存档

- **挂在 `CodexModels` 的调度器分支**。函数开头一行记入口时刻（冷启动预算的起点）；循环之前一处 `kongServeCodexCatalog`：选得出对外版本就照原样合并、
  折算、写出（`handler/kong_codex_catalog.go`），选不出就把回退句柄交给循环；循环里的拉取换成
  `KongFetchCodexModelsManifest`，纳管账号（合格的 OAuth 账号）经组件的准入与任务，冷却中又没有观测时返回
  "排除"，循环排除它继续选号、不计换号次数，其余账号照原样拉取。上游的本地兜底目录（`writeLocalCodexModelsFallback`）
  在这次请求试过纳管账号时不用（`kongManaged`，冷启动问过的由 `ColdStarted` 带入），空目录也照样报错，理由见设计 §2.5。另有 `fetchCachedOpenAIModels` 函数头一行：
  上下文带任务标记时直接调用拉取函数，不查不写账号级缓存，任务的超时与取消才管得到真实请求。
- **资格口径复用旧版选号**：投票人与采样候选取 `listSchedulableAccounts` 经
  `resolveFreshSchedulableOpenAIAccountBeforeProfit`（空模型名、额度自动暂停上下文），再补分组归属
  （`openAIAccountMatchesSchedulingGroup`）与分组隐私要求两项，任务开始前用
  `recheckSelectedOpenAIAccountFromDBBeforeProfit` 复核再经 `schedulerSnapshot.hydrateSelectedAccount` 补全。上游改这几处的过滤时自动跟随；
  上游若在读库复核里新增检查项，候选筛选要同步补上，否则不合格账号会占据最高档。
- **rebase 时复核**：上游若在调度器分支新增拉取点或改了换号计数，要经同一个挂点；若给 `fetchCachedOpenAIModels`
  加了新的缓存层或后台刷新，确认任务标记仍让拉取直接打到上游；若开始改写 OAuth 账号的上游清单（现在是原样透传），
  确认存档存的仍是上游原文；若给目录请求新增了需要按账号改写清单的情形，要同步收窄合格账号的判断
  （`kongCodexCatalogEligible`）。漏接不报错，只会让那条路径绕过准入或存档。
- **装配**（`wire_gen.go`）：建组件，`SetKongCodexCatalog` 注入网关服务；cleanup 里 `StopKongCodexCatalog`
  取消并等待拉取任务，排在关库之前。
- **开关**：环境变量 `KONG_CODEX_CATALOG_CONSENSUS`，不设置为开，false 关闭，写错则关闭并记错误日志。

### 发往官方 ChatGPT 后端的请求体 zstd 压缩

- **挂在 `doOpenAIUpstream` 的发送处**。与票的观测同一个汇聚点，HTTP 调用点一并覆盖；原生 WS 不经过这里，它的帧由
  permessage-deflate 压缩。条件只看最终出站请求：发往 `chatgpt.com`（含子域）的 JSON POST、正文不小于 1 KiB、
  没有 `Content-Encoding`、账号不走插件（插件自带传输层）。入站的 `Content-Encoding` 在读入时已解码并删除，也
  不在转发头白名单里，所以客户端自己压缩上来的请求不影响判断。票的观测在压缩之前记下明文请求体的读取入口：收票
  要读明文里的 `model`。
- **插件判定只做一次**：压缩了的请求（连同明文重发）直接交 `httpUpstream.Do`，不经 `sendOpenAIUpstream`，否则插件
  绑定在两次判定之间切换时，压缩正文会落进插件——rebase 时上游若在 `sendOpenAIUpstream` 里加了逻辑，要看压缩路
  径是否也需要。
- **被拒时的回退**：上游像是不接受压缩（415，或 400 / 422 且错误正文是专指正文解码失败的写法）时用明文重发一次；明
  文通过了，才把该端点改发明文 24 小时，明文同样被拒说明与压缩无关、端点照旧压缩。普通业务错误不重发，错误正文
  原样交给调用方。每 10 分钟一行 `kong zstd: 周期计数` 日志给出压缩前后字节数。
- **压缩正文由持有者提供**（快速路径开关里的 `zstd_out` 项，见 `DESIGN-openai-request-body-memory.md` §2.2）：不再
  经 `GetBody` 复制一份明文；`Body` 与每次 `GetBody` 给出的 reader 读完或被 Close 就放掉正文，
  `kongSendOpenAIUpstreamCompressed` 返回时释放持有者，此后 `GetBody` 报错，明文重发用压缩前的 `GetBody`。rebase 时
  若 `HTTPUpstream` 或调用方开始在 `Do` 返回之后重读 `GetBody`（像 Grok 的回退那样），这条前提就不成立了。
- **与上游的按账号压缩并存**：上游在 `sendOpenAIUpstream` 里另有 `applyCodexRequestCompression`，由账号开关
  `extra.codex_request_compression` 打开（缺省关），只压 `/responses`，被拒不回退。本 fork 的压缩先执行并带上
  `Content-Encoding`，上游那处看到就跳过。**不要给账号开上游的开关**：端点被标记为改发明文的 24 小时里，它会照样压缩。
  上游的 `gateway.upstream_gzip_request_hosts`（缺省空）也不要加 `chatgpt.com`：它在最底层把明文压成 gzip，被拒后的明文重发
  会再次被压缩，逐请求字节数也会把它预读正文算成线上字节。
- **开关**：环境变量 `KONG_OPENAI_REQUEST_ZSTD`，不设置为开，false 关闭，写错则关闭并记错误日志。

### OpenAI 上游不声明压缩

- **为什么**：官方 Codex 发 `/responses` 不带 `Accept-Encoding`，Go 的 transport 却会在请求没有这个头时自动加 `gzip`
  并透明解压。chatgpt.com 的 SSE 不论声明什么都不压缩，去掉它对带宽没有影响（设计与实测见
  `DESIGN-openai-request-bytes.md` §6）。net/http 没有按单个请求关掉自动压缩的办法，所以做在按 profile 的连接池设置上。
- **挂点**：`repository/http_upstream.go` 六处单行——`poolSettings` 的 `kongDisableCompression` 字段；
  `applyProfilePoolSettings` 对 OpenAI profile 打开它；`buildPoolKey` 与 TLS 指纹路径的 `cacheKey` 追加
  `kongPoolKeySuffix`；两个 transport 构建函数设 `DisableCompression`。
- **覆盖范围是标了 `HTTPUpstreamProfileOpenAI` 的请求**（Responses 透传与转换、alpha search 等）。上游新增的 OpenAI
  请求不标这个 profile 就照旧带 gzip——不追求全部对齐，WS 握手、OAuth 账号拉模型目录（共享客户端）、刷新令牌等都不在
  范围内。
- **复核**：上游改了按 profile 取连接池的方式（`getClientEntry` / `getClientEntryWithTLS` 的缓存键与配置键）或新增
  transport 构建函数时，看开关是否仍然生效。TLS 指纹路径的缓存键不含 profile，后缀让两种压缩策略的连接池并存而不是
  互相替换；上游若把 profile 加进这个缓存键，这个后缀可以去掉。

### OpenAI 请求的逐请求字节数

- **挂点**（上游文件十一处单行）：`server/routes/gateway.go` 定义 `bodyLimit`、`textBodyLimit` 的两行包上
  `kongCountRequestBytes`（建计数容器、计入站原始字节）；`service/openai_plugin_transport.go` 的 `sendOpenAIUpstream`
  末行换成 `kongDoUpstreamCounted`、`handled` 分支加 `kongCountPluginSend`；`service/codex_video_read_bridge.go` 的
  `doOpenAIVideoDirectHTTP` 压缩前取明文长度、发送处换成 `kongDoUpstreamCounted`；`repository/http_upstream.go` 的
  `doUpstreamRequest` 在 `decompressResponseBody` 之前加 `KongCountUpstreamResponseBody`；`handler/openai_gateway_handler.go`
  的 `Responses` 读体之后 `KongRecordRequestBodyLen`、`submitResponsesUsage` 里 `KongMergeRequestBytes`；
  `handler/openai_alpha_search.go` 同样两处。压缩发送（`kong_openai_request_zstd.go`）在压缩之前取明文长度，`send()`
  也走 `kongDoUpstreamCounted`。
- **复核**：
  - 上游新增的 OpenAI 上游发送点要经 `doOpenAIUpstream`，直接调 `httpUpstream.Do` 的不计。
  - 新增的 OpenAI 用量提交点要合并字节数，且必须在异步提交之前同步取 `c.Writer.Size()`——handler 返回后 gin context
    会被回收复用。Messages、chat completions、图片、WS、cyber 拒绝行现在都不接（设计 §7）。
  - `bodyLimit` / `textBodyLimit` 改名、拆分或新增同类限制中间件时，要一并包上；中间件是幂等的，重复包不会重复计。
  - 上游改了 `doUpstreamRequest` 里解压的位置，或 `httpUpstream.Do` 的重放方式，复核 `down` 与 `up_wire` 的口径（设计 §3.3）。
  - `KongRequestFeatures.IsEmpty` 要连 `Bytes` 一起看，否则只有字节数的特征在写库与回读时会被当成空丢掉。

### 前端展示调整

- 代码在 `features/openai-usage-window/`、`features/usage-latency/`，碰上游的点分两类。**追加**：
  `AccountUsageCell.vue` 与 `UsageTable.vue` 各一行 import，`UsageTable.vue` 延迟列网格里的「速度」一行（接在
  上游的「输出 TPS」之后：上游是输出 token ÷ 总耗时，含排队与首字等待；这里除以去掉首字的生成时长，口径不同，
  两行并存），`i18n/locales/{en,zh}/dashboard.ts` 的 `usage` 段各两个键。**替换**：`AccountUsageCell.vue` OpenAI
  OAuth 分支 5h 进度条的 `v-if` 条件、管理员 `views/admin/UsageView.vue` 的 `ALWAYS_VISIBLE` 去掉 `user`。

### OpenAI 账号会话数上限

- **挂在旧版选号的三层与 WS 每轮入口，只登记与分段，不删除登记**。`selectAccountWithLoadAwareness` 里：第 1 层抢到
  槽与排队两处返回前 `kongSessionTouch`；候选判空之后 `kongSessionGateBegin`（传入节奏决策）；`available` 构造
  后 `preferRoomLoads`；负载读取失败分支 `preferRoomAccounts`；两处抢到槽后 `confirm`（在 `kongPace.acquired`
  与绑定粘性会话之前，不通过要释放槽）；第 3 层排序后 `roomFirst`、返回排队计划前 `confirm`。
  `openai_account_scheduler.go` 里续接与 guardian 命中处 `kongSessionTouch`，guardian 回退进入旧版选号前
  `KongWithSessionCountHash`。
- **各 OpenAI 入口都要把会话哈希放进请求上下文**：`openai_gateway_handler.go` 的 Responses、Messages、WS 与
  `openai_chat_completions.go` 在算出会话哈希后用 `KongWithSessionCountHash` 放进去，WS 的 ingress 每轮解析
  （ctx_pool 与 HTTP bridge 共用）与 passthrough 的首帧、每轮处 `kongSessionRenew` 从上下文取。上游新增 OpenAI
  入口时要一并接上。
- **显示侧**：`dto/mappers.go` 一行导出上限，`admin/account_handler.go` 列表与详情各一行查活跃数。
- **rebase 时复核**这些位置；上游改动三层结构时要保证第 3 层两段的并集仍是原候选——软上限不能新增拒绝。
- **装配**（`wire_gen.go`）：`SetKongSessionLimitCache` 注入上游的 `SessionLimitCache`，计数复用它。
- **不要加"请求失败就注销"**：同一会话会同时有多个请求在途，一个失败时别的可能还在原账号上执行，登记只刷新或按空闲
  超时过期。
- **前端**（`features/openai-session-limit/`）同样分两类。**追加**：`EditAccountModal.vue` 的两行 import、并发数网格里
  的输入框、`syncFormFromAccount` 里取值、提交前的 `applyOpenAISessionLimit`，
  `i18n/locales/{en,zh}/admin/accounts.ts` 的 `kongSessionLimit` 段。**替换**：`AccountCapacityCell.vue` 会话徽标
  的显示条件与满额提示。

### 账号级的 persistent 开关

账号 extra 的 `kong_persistent_enabled` 写成 `false` 时，GPT-6.3 的 persistent 请求不会选到这个账号；没有这个键的账号照常接。
逻辑都在 `service/kong_openai_persistent_switch.go`：handler 在选号前给请求 context 打标记，选号资格检查据此跳过不接的账号。

- **两处资格检查各一行，缺一不可**：`openai_gateway_scheduling.go` 的
  `openAICompatibleAccountEligibilityFailureReasonBeforeProfit`（旧版选号与抢槽后复核）和 `openai_account_scheduler.go` 的
  `isAccountRequestCompatibleReason`（高级调度器，以及旧版选号里按 `previous_response_id` 续接的那一层），都放在上游的
  `openAIImageSizeVetoReason` 之后。上游新增选号通路时，看它有没有经过这两处之一。
- **四个入口各打一次标记**：Responses、Messages（`openai_gateway_handler.go`）与 Chat Completions 在选号循环之前，WS 在外层
  选号循环里每次选号之前（换号重放时请求体可能已换档位，要按 `wsAttemptMessage` 重新判断）。上游新增能带推理档位的入口时要
  一并加 `KongWithPersistentRequest`。识别只看档位写法（`disabled` 或 `reasoning.experimental.persistent`）、不看模型名，
  模型名经渠道或账号映射才变成 GPT-6.3 的也能认出。
- **WS 连接中途切到 persistent**：连接绑定的账号换不了，`BeforeRequest` 末尾用 `KongWSPersistentTurnAllowed` 按账号当前的
  设置判断，不接就关连接让客户端重连重选。
- **开关对之后的选号生效**：已经选好账号的请求（含正在等槽位的）照常做完。
- **分组的档位上限先于开关**：分组设了 `max_reasoning_effort` 且超限降档时，请求在选号前已改成固定档位，按普通请求处理。
- **WS 按响应 ID 续接时的缺口**：逐轮检查看的是客户端这一轮发来的帧；persistent 是更早一轮用 `configuration_update` 切的、
  本轮只发增量时认不出来，连接会在原账号上继续，直到客户端重连。HTTP 请求每次带全量 input，没有这个问题。
- **只覆盖 OpenAI 平台的分组**：composite 跨平台账号池经通用网关选号，不看这个开关；影子账号只看自己的设置、不看母账号。
- **调度快照的投影**：候选过滤读的是 `scheduler_cache.go` 的 `filterSchedulerExtra` 裁剪后的 extra，开关键必须在清单里，漏了
  不报错、开关静默失效。
- **全都不接时**：Responses 入口回 400 并写明原因（`handler/kong_openai_persistent_switch.go`），不降档；有接的账号、只是此刻忙或限流时仍按
  容量不足处理。其余入口走通用的无可用账号报错。
- **前端**（`features/openai-persistent-switch/`）：`EditAccountModal.vue` 的两行 import、透传开关前的
  `OpenAIPersistentSwitchField`、`syncFormFromAccount` 里取值、提交前的 `applyPersistentSwitch`，
  `i18n/locales/{en,zh}/admin/accounts.ts` 的 `kongPersistentSwitch` 段。

### 输出审核的逐请求记录

设计见 `DESIGN-openai-output-review-record.md`。主体在 `service/kong_output_review.go` 与 `handler/kong_output_review.go`。

- **透传里五处单行**（`openai_gateway_passthrough.go`）：`doOpenAIUpstream` 之前 `kongStartOutputReview`（每次发送新建，不能提到循环外）；
  流处理返回错误后的第一行 `fail`；成功后 `kongWithOutputReview` 并入特征（只在流式分支）；读流函数里取出记录器，`observer.ObserveOpenAI`
  之后 `observe`（要在改写事件内容之前，用上游的原文）。
- **错误日志四处入队之前附加**：`ops_error_logger.go` 的一般失败、已恢复、带内错误三处 `kongAttachStreamAttempts`；`cyber_policy` 的在
  `openai_gateway_handler.go` 的 goroutine 里，先在请求里取好再传进去。一次尝试已经有错误事件的在这时才并上去（compact 回退的
  事件在流处理返回之后才登记），归属靠每次发送前记下的清单长度，所以上游不能改成往清单中间插。必须放在最后一步：`upstream_errors` 参与“要不要记、算谁的错”
  的判断，提前放进去会多记、错分类。
- **上游加的字段**：`OpsUpstreamErrorEvent.Kong` 一行，`KongRequestFeatures.Review` 与它的 `IsEmpty`。
- **复核**：透传以错误收尾时仍然不产生用量行（`handleErr != nil` 就 `return nil, …`），否则同一次尝试会在两边各记一份；上游新增输出类
  事件时看 `response.*.delta` 与 `output_item.added` 是否仍能覆盖第一个输出；`upstream_errors` 有没有新的按条数的统计。

### codex 响应的 `x-reasoning-included`

- **分两步写：handler 先写，Responses 各成功出口再按上游重写**。响应头可能在选定上游之前就提交——流式排队等槽的心
  跳、OpenAI 账号非透传流式在首输出前的 keepalive 都会先 Flush——所以 handler 的 `Responses` 在
  `acquireResponsesUserSlot` 之前、`ResponsesWebSocket` 在 `coderws.Accept` 之前各一行
  `KongApplyCodexReasoningIncluded(c, nil)`。之后透传三处、非透传四处各一行，上游带这个头时换成上游的值，并把
  白名单 `Add` 进来的那一份合成一份（接入点表见设计文档 §3）；HTTP→WS 与协议转换通路不转发上游的这个头，不用
  接。
- **rebase 时复核**：第 1 步仍在所有可能提前写出的点之前；上游若新增会转发上游响应头的 Responses 成功出口，要接第
  2 步，否则上游开始发这个头时会出现两份。
- **易错点**：OpenAI 账号的非透传流式要用 `kongApplyCodexReasoningIncludedUnstaged`，直接写 writer 并从暂存集合里
  删掉那一份，不能随暂存头提交——keepalive 之后暂存头全部作废。codex 只在成功响应上读这个头，错误响应带着无妨，
  不必为错误分支另做清除。
- **开关**：环境变量 `KONG_CODEX_REASONING_INCLUDED`，不设置为开，false 关闭，写错则关闭并记错误日志。

### OpenAI 请求体快速路径

- **接入点都是单行或函数头 3 行，门只判"跳过"**：handler 的 `Responses` 判空之后登记入站请求体，
  `normalizeCodexCallOutputBootstrap` 函数头、`prepareResponsesVideoRead` 预判之后；`forwardOpenAIPassthrough` 在指纹收敛之后登记、开始转发响应前注
  销（另有 `defer` 兜底）；service 里 `NormalizeCompactionTriggerInputOrder`、
  `normalizeOpenAIResponsesLiteToolsPayload` 的函数头，`sanitizeOpenAIResponsesInputItemIDsWithInput` 的字面量预判之后，
  `aliasOpenAIOAuthReservedToolNamesBody` 原字面量检查之后，`needsOrphanCleanup` 赋值处，schema 清洗两遍之
  间，OAuth 兼容处理的逐项元数据循环之前，空图片预判的字面量检查之后；另有几处
  `gjson.GetBytes(...)` 换成 `gjson.Get(kongBytesView(...))` 的同行替换。孤儿清理与 compaction trigger 两处上游自己也有
  只判"跳过"的预判，门与它写在同一行：孤儿清理处门在前（上游预检要完整校验一遍 JSON，门对登记过的请求体是现成结论）；
  compaction trigger 处上游预判在前（零分配，有上游用例守着），判不出再用门。
- **rebase 时先看主路径还经不经过挂点**：上游常把函数拆出 `…WithInput`、`…Validated` 一类的变体，让 `Forward` 直接调变体，
  挂在旧函数头上的门就不再执行，出站字节不变、用例也不报错，只有 `TestKongOpenAIBodyMemory` 的分配会上涨。
- **rebase 时复核三件事**：被门跳过的函数，改写条件与读取的字段有没有变（差分与守护测试能抓住大部分，抓不住的是上
  游新增读取的字段）；两个登记点之间有没有新增改写请求体的处理（只影响命中率，不影响正确性）；流水线上有没有新
  增原地修改请求体的写法（测试构建里注销时会校验并 panic）。rebase 之后先重录对照基准（见「本地验证的已知差
  异」），再跑三方对照。上游新增的处理若对普通请求也完整解码，`TestKongOpenAIBodyMemory` 的预热后分配会超阈值，
  照 `DESIGN-openai-request-body-fastpath.md` §3.1 的样子补门。
- **gjson 用 `backend/third_party/gjson` 的副本，由 `go.mod` 的 `replace` 引用**。副本是 v1.18.0 原样加一组查询钩
  子：`gjson.go` 里 `Get`、`Valid`、`ValidBytes` 三处标 `[kong]`，另有不经钩子的 `GetNative`、`ValidNative` 与
  `kong_hooks.go`。`replace` 会盖过上游 `go.mod` 里 require 的版本，**上游升级 gjson 时不会自动生效**。所以 rebase
  时要看 `go.mod` 里 `github.com/tidwall/gjson` 的 require 版本有没有变；变了就换副本：用
  `go mod download -json github.com/tidwall/gjson@<新版本>` 找到源码目录，覆盖副本，重新打上这几处改动；然后在
  副本目录跑 `go test -skip TestJSONString ./...`，再跑 `service` 的钩子差分测试
  （`TestKongGjsonHookMatchesNative`、`TestKongOpenAIBodyFastpathMatchesOriginal`）。两个 Dockerfile 都在
  `go mod download` 之前复制 `third_party/`：本地 `replace` 的模块在下载依赖时就要读得到。
- **开关**：环境变量 `KONG_OPENAI_BODY_FASTPATH`（不设置为开，false 全关，写错则全关并记错误日志）与
  `KONG_OPENAI_BODY_FASTPATH_OFF`（逗号分隔的项名，只关这几项）。

### OpenAI 请求体内存

- **接入点都是单行或函数头 3 行**：`sanitizeOpenAIResponsesInputItemIDsWithInput` 的判否门之后；
  `applyCodexAccountIdentityClientMetadataRaw` 两处 sjson 调用的同行替换（原来的 sjson 函数作为回落传进去，
  import 不动）；`httputil` 的 `readRequestBodyWithBudget` 里解压调用的同行替换。出站 zstd 的改动全在 fork 自己的文件里。
- **rebase 时复核**：
  - item id 清洗的快路径照抄原函数的遍历与取值、`replaceOpenAIRawInput` 的拼法，判定调用上游的两个函数。上游改了
    删除的字段、拼法或遍历方式要同步，`TestKongSpliceInputItemIDs*` 会对照原函数报错；
  - 身份改写：第二处原地写回的前提是 `changed` 为真时 `next` 是本函数刚分配的副本。两处调用的顺序或 `changed` 的
    含义变了，要重新确认；
  - `httputil`：快路径只替换 zstd 的解压，输出照原代码经 `readRequestBodyChunksWithBudget` 逐块记账，解码器窗口照原代码
    按 `maxRequestZstdWindowSize` 预留，出错或超限时交回 `decompressRequestBodyWithBudget`。上游改了它的解码选项、上限或
    预算记账要同步，`TestKongReadZstdRequestBodyMatchesOriginal`、`TestKongReadZstdRequestBodyBudget` 对照原读法；
  - 依赖升级：`kongSJSONDeleteTailItem`、`kongSJSONMustMarshalString` 照抄 sjson v1.2.5，`go.mod` 里 sjson 的版本变了
    要重新对照源码（`TestKongSJSONDeleteRangeMatchesSJSON`、`TestKongSetIdentity*` 守着）；klauspost 升级后跑
    `TestKongZstdStreamingMatchesOriginal`（`ReadFrom` 与整份 `Write` 的切块必须相同）与 `TestKongReadZstd*`。
- **开关**：快速路径的 `KONG_OPENAI_BODY_FASTPATH_OFF` 新增四个名字：`zstd_out`、`zstd_in`、`item_ids_splice`、
  `identity_splice`。`httputil` 不能引用 `service`，它的开关由 `service` 包初始化时注入。端到端对照除全关、全开
  之外，还把这四项逐项关掉各跑一遍。
- **内存量法**：`handler` 包的 `TestKongOpenAIBodyMemory` 断言请求持有的存活与预热后的分配，池子的保留只打印，
  量法见设计 §4。

### 按到期时间指定重置卡的用卡端点

- **只加文件，不改上游接口**。`kong-reset-quota` 的 handler 通过接口断言取服务层的 `KongResetCreditByExpiry`，不往
  上游的 `openAIQuotaService` 接口里加方法（那会连带改上游测试桩）。到期时间在服务层现查卡明细换成卡 ID，卡 ID
  仍不出服务层；`redeem_request_id` 由调用方稳定生成、原样交上游做幂等。碰上游的只有 `routes/admin.go` 一行。

### 请求存活续期

- **挂在 `ConcurrencyService` 的三个获取入口，会话跟着账号槽走**。`concurrency_service.go` 里账号槽（含不限并发的
  分支）、用户槽、API Key 占用返回的释放函数各包一层 `kongTrack`，结构体加一个可选字段；进程内一个续期器
  （`kong_request_liveness.go`）每 30 秒刷新在途占用，并发槽只刷新仍存在的成员
  （`repository/kong_concurrency_liveness.go`），会话只刷新已有的登记（上游 `RefreshSession`），释放时先注销、
  结束刷新交给续期器异步执行。账号槽的会话计数身份取自请求上下文，所以 handler 里新增的抢槽路径（重试、换号、
  借用）不必另接；但新增的 OpenAI 入口要在算出会话哈希后放进上下文（见会话数上限一节）。
- **rebase 时复核**：上游若新增不经这三个入口的占槽方式，要一并接上；若改了这三个入口的释放函数形状，`kongTrack`
  的包装位置要跟着调。
- **装配**（`wire_gen.go`）：建续期器，`SetKongRequestLiveness` 分别注入并发服务与网关服务，然后 `Start`；cleanup
  里 `StopKongRequestLiveness`。
- **不要让续期加入会话**：选号先抢槽、再确认名额，被拒的尝试不能被计入。

### 账号选择与 credits

设计见 `DESIGN-openai-plan-dispatch.md`。全部是单行 `[kong]` 挂钩，挂在旧版选号、生效上限、两条暂停路径、绑定
的复用与写入、WS 逐轮复核和额度写入处。新逻辑在 `kong_plan_*.go`、`kong_pool_capacity.go` 与 repository /
handler / routes 下的同名文件，另有几处在节奏与会话组件里（设计第 12 节）。

- **选号**（`openai_gateway_scheduling.go` 的 `selectAccountWithLoadAwareness`）：第 2 层入口 `kongPlanBegin`，过
  滤满并发账号之前 `keepLoads`（决策记录用）、会话分段处 `preferRoomLoads`、最终顺序处 `sequenceLoads`，主循
  环、负载读取失败、第 3 层三个尝试循环在每个位置开头 `next`、抢到槽后（第 3 层在返回等待计划之前）`confirm`，
  非批量分支入口的 `!kongPlanInEffect()` 条件（计划生效时绕开非批量分支、改走完整循环）与负载读取
  `kongPlanLoadBatch`（这时按负载读取失败处理），负载读取失败分支 `preferRoomAccounts`、第 3 层 `roomFirst`。
- **生效上限**：全部抢槽与等待计划的并发上限换成 `KongEffectiveConcurrency`（选号、续接、guardian），负载率的分母
  `kongEffectiveLoadFactor`，handler 的 WS 后续轮次与同账号重试用 `KongWSTurnConcurrency`。
- **暂停路径**：A 路径 `shouldAutoPauseOpenAIAccountByQuota` 两处 `kongPlanSkip7d`、B 路径
  `account_scheduling_threshold_eval.go` 一处 `kongPlanDrop7dCandidates`（credits 层去掉 7d 候选，判不出时只写
  短标记）。
- **绑定**：复用前粘性第 1 层、非批量粘性与 guardian 调 `kongPlanReuseSticky`，续接调 `kongPlanReuseResponse` 并用
  `kongPlanKeepResponseBindings` 包住绑定存储；会话绑定写入前 `kongPlanMarkSession`（在
  `openai_sticky_compat.go` 的共用绑定函数里，所有会话绑定都经它）、token 计数用的非批量选号在写绑定处加
  `!kongPlanInEffect()`（计划生效时只复用、不新绑）、利润门之后与生图尺寸溢出轮的绑定（`openai_image_size_routing.go` 的
  `bindOpenAIImageSizeSpilloverAccount`）`kongPlanReplaceBinding`，响应绑定的六个写入点
  前 `kongPlanMarkResponse`。
- **WS 与额度写入**：`openai_gateway_handler.go` 的 WS 建连 `KongPlanWSBegin`、每轮 `KongPlanWSTurnAllowed`；
  `openai_quota_service.go` 写额度快照前 `kongPlanLedger.Observe` 与 `kongQuotaUsageWrites`，
  `openai_quota_auto_reset.go` 两处同一个窗口转换，`account_usage_service.go` 范围化管理员密钥的用量读取一行交给
  `kongRestrictedOpenAIUsageProbe`（账号锁内查询、经窗口转换、同步落库，拿到读数时与上游主动刷新一样标 `Source = active`）；`handler.go` 一个字段、`router.go` 一行注册
  `/api/v1/pool`。
- **热账号限速与余额刷新**（设计第 13 节）：`handler/admin/openai_oauth_handler.go` 的 `RefreshQuota` 开头一行 `KongQuotaAccountLock`
  （范围化管理员密钥的刷新走 `custom_admin_key_openai.go` 的 `scopedOpenAIQuota`，那里刷新时同样加锁）、
  `openai_quota_reset_workflow.go` 的 `RunOpenAIQuotaResetPostProcess` 开头一行 `KongSerializeResetQuota`（同一账号的额度查询
  与写缓存串行）；`handler/gateway_helper.go` 等槽函数的每次重试、`openai_gateway_handler.go` 的 HTTP 与 WS 建连快速抢槽读
  `KongWaitConcurrency`；`openai_gateway_handler.go` 在排队满被拒、等待结束处 `kongHotNoteRequestWait`（同一请求只记一次），
  WS 建连与后续轮次抢不到槽处 `KongHotNoteWait`、同账号重试抢不到槽处 `kongHotNoteWSRetryBusy`（限速挤压计数，结果换算与
  这两个函数在 `handler/kong_hot_wait.go`）。
- **装配**（`wire_gen.go`）：存储与决策记录各自 `Start`，直接给 `AdminHandlers` 赋 `KongPlan` 字段，记账接到节奏组
  件与额度服务（`SetKongPlanLedger`），`SetKongPlanRuntime` 装上运行时，一行 `NewKongPlanBalanceRefresher(...).Start()`
  启动余额刷新协程。节奏组件的 `Start` 先同步跑一拍、读回热度名单，要在开始接请求之前调用（现有位置即是）。
- **实时占用**（`DESIGN-quota-gateway-reads.md`）：`GET /kong-plan/accounts` 每项带 `live`（并发、排队、活跃会话），给额度服务
  读；代码在 `kong_plan_live.go`，只改 fork 文件。负载走 `ConcurrencyService.GetAccountsLoadBatch`、会话走会话上限组件的
  `GetActiveSessionCountBatch`，上游改这两个函数的口径（计入哪些槽位、批量读取失败时返回什么）时要同步复核。
- **优先承接新会话**（工作区 `DESIGN-routing-priority.md`）：快照条目的 `first_until`、两轮排序的前置段与确认时改判、`/kong-plan/accounts` 的
  `routing`，只改 fork 文件（`kong_plan_contract.go`、`kong_plan_order.go`、`kong_plan_tier.go`，排序与 Rust 推演内核共用夹具）。`routing`
  的负载率分母与选号同为 `kongLoadFactorWith`，上游改负载率的口径时要同步复核。
- **按所需速度倾斜新会话**（`DESIGN-openai-account-pace.md` 第 2.7 节）：发布里的 `gateway_rules.tilt` 与快照条目的 `tilt`，算法在
  `kong_openai_account_tilt.go`，只改 fork 文件，与 Rust 推演内核共用夹具 `tilt_cases.json`。
- **rebase 时复核**：定层的"已到 7d 阈值"（`kongPlanReached7d`）与阈值（`windowThresholdPercent`）复刻了 A、B 两条
  暂停路径的判定，上游改这两处时要同步；上游新增的会话绑定写入要经那个共用函数、不经两轮排序、也不是续接命中的
  选号，不得在计划生效时写新绑定、新增的响应绑定写入点要先写续接标记、新增的选号循环要消费 `next` /
  `confirm`、新增的并发上限读取点要用生效上限；漏接不报错，只会让计划输入在那条路径上失效。热账号限速另有三项：上游
  新增的等槽重试点、抢槽点要经 `KongWaitConcurrency`（否则排队中的请求按入队时的旧上限获准，限速在那条路径上放宽），新增的
  排队结束点要记限速挤压（HTTP 用 `kongHotNoteRequestWait`）；上游新增的"查额度并写缓存"路径要加账号锁（否则较早的查询可能
  晚于较新的落库，观测倒退）。

### 用量页的 API 密钥使用分布

- **后端只加文件，筛选条件照抄统计卡片**。查询端点 `GET /api/v1/usage/dashboard/kong-api-key-stats` 复用
  `parseUserUsageFilters`（只统计当前用户），查询是 `UsageService` 经接口断言取的可选仓库方法，不加进上游的
  `UsageLogRepository` 接口；碰上游的只有 `routes/user.go` 一行。
- **rebase 时复核**：仓库里的 `kongUsageLogFilterConditions` 照抄 `GetStatsWithFilters` 的条件构造（上游没有可复用
  的函数），上游若给统计卡片加了筛选项或改了条件写法，要同步过来——漏了不报错，只会让各 key 的合计与统计卡片对
  不上。
- **前端**（`features/api-key-distribution/`）碰上游的点分两类。**追加**：普通用户 `views/user/UsageView.vue` 两行
  import、一行取数声明、`applyFilters` 与 `refreshData` 各一行加载，`i18n/locales/{en,zh}/dashboard.ts` 的
  `usage` 段各一个键。**替换**：同一视图第二行图表里 `TokenUsageTrend` 换成新图表，趋势图移到下面单独占一行。管理
  员用量页不接。

### API Key 项目统计页

设计见 `DESIGN-api-key-project-stats.md`。

- **后端只加文件**：`kong_usage_api_key_projects*.go`（handler、service、repository），查询是 `UsageService` 经接口断言取的
  可选仓库方法。碰上游的只有 `routes/user.go` 一行。筛选条件复用 `kongUsageLogFilterConditions`，上一节的复核项覆盖这里。
- **rebase 时复核**：`kongUsageBucketTimezone` 照抄 `timezone.ParseInUserLocation` 的回退规则，上游改那里要同步，否则日期筛选与
  时间桶的时区对不上。查询内层的 `MATERIALIZED` 决定计划，不要删，缺了不报错、只是慢一倍。档位归类与
  `serviceTierCostMultiplier` 一致，上游加新档位时同步查询里的 `CASE` 和前端的 `PROJECT_TIER_LABELS`。
- **前端**（`features/api-key-projects/`，文案在 feature 内）碰上游的点全是**追加**：`router/index.ts` 一条路由、`AppSidebar.vue` 的
  `buildSelfNavItems` 一行。`TokenUsageTrend` 原样复用，它的 props 或 `TrendDataPoint` 字段变了要同步 `aggregate.ts`。

### OpenAI 账号降档哨兵

设计见 `DESIGN-account-downgrade-guard.md`。新逻辑在 `kong_downgrade_guard*.go`（service、repository、handler、
routes）与 `features/openai-downgrade-guard/`，主动探测加在 `kong_fingerprint_upstream.go`。账号被上游限制的处理（设计第 8 节）在
`kong_downgrade_guard_restrict.go`，判据取用量行的 `first_token_ms` 与 `duration_ms`：上游改这两列的口径（什么时候算首个 token、总时长含不含
等待）时要同步复核。碰上游的点：

- **迁移 910 的触发器**：`accounts` 上一个 BEFORE UPDATE、一个 BEFORE INSERT。`extra` 里的 `kong_downgrade_guard_hold`
  与 `kong_schedulable_rev` 只有设置了 `kong.guard_write` 的哨兵事务能写，其他写入还原成原值、新建时去掉；`schedulable`
  变化或状态变为 error 时版本加一，不是哨兵的写入时同时删掉持有记录。上游改动 `schedulable` 的写入点靠它统一覆盖，
  不逐个挂钩。迁移 911 替换这两个函数：`extra` 不是 JSON 对象（上游的测试会这样直接写库）时，不牵涉哨兵状态就原样
  放行，会丢掉持有记录或版本、或者要记版本时报错拒绝。以后再改触发器逻辑同样只能追加迁移、`CREATE OR REPLACE` 函数，
  910 已应用，改它校验和就对不上。
- **账号仓储三处**（`account_repo.go`）：`SetSchedulable` 开头、`BulkUpdate` 执行更新语句之前（它自己的事务里，与写入
  一起提交或回滚）各一处 3 行的 `kongExplicitSchedulable`，失败时让这次操作失败。它在一条语句里撤销哨兵的所有权并写入
  人给的 `schedulable`（人把已关的账号再设一次 false 时 `schedulable` 不变，触发器察觉不到；连同值一起写，撤销与写入
  之间没有空隙），上游随后的写入写的是同一个值；单个开关时它自己开事务，连调度变更通知一起提交；`updateLockedAccount`
  的 `schedulable :=` 换成 `kongEditSchedulable`（编辑期间开关被动过就沿用库里的值）。
- **WS 每轮复核**：`openai_gateway_handler.go` 的 `kongTurnAllowed` 依次调 `KongPlanWSTurnAllowed` 与 `KongWSTurnSchedulable`。
  每轮在 `BeforeTurn` 开头查，
  后续轮拿到用户槽之后再查一次（等槽可能长达一分钟），同账号重试前也查；原生 passthrough 的首帧不经过 `BeforeTurn`；
  账号已关调度就要求重连；`openai_gateway_service.go` 一个字段持有哨兵，只为退出时停止它。
- **管理端点**：`handler.go` 一个字段（空行隔开，不重排上面的对齐），`routes/admin.go` 一行
  `registerKongDowngradeGuardRoutes`。
- **装配**（`wire_gen.go`）：模式不是 `off`、配置合法且指纹测试器可用时建哨兵并 `Start`，`SetKongDowngradeGuard` 交给网关
  服务；直接给 `AdminHandlers` 赋 `KongDowngradeGuard` 字段（哨兵没启动时两个端点返回 503）；cleanup 里
  `StopKongDowngradeGuard`。
- **前端**（`features/openai-downgrade-guard/`）碰上游的只有 `AccountsView.vue`：状态列的一行组件、
  `updateSchedulableInList` 里一行 `dropDowngradeGuardHold`（开关操作成功后去掉本地行里失效的标记），以及两行 import。
- **rebase 时复核**：上游新增"显式设可调度"的入口（不经 `SetSchedulable` / `BulkUpdate`）时要接
  `kongExplicitSchedulable`；上游改 `updateLockedAccount` 的 `schedulable` 写法时，挂钩要留在状态为 error 的覆盖之前；
  上游的到期自动暂停若改为也扫已关调度的账号，哨兵每轮的到期接管（`TakeOverExpired`）可以去掉。新增的普通写入点不用管，
  触发器覆盖。
- **开关**：环境变量 `KONG_DOWNGRADE_GUARD`（缺省 `observe`：判定、探测、测指纹、记事件，不关调度；`on` 才关；`off` 不启动），
  服务分组 `KONG_DOWNGRADE_GUARD_GROUP_ID` 不设时只判定、记录。其余参数见设计第 7 节。

### 指纹巡测

设计见 `DESIGN-openai-fingerprint-monitor.md` 与 `DESIGN-openai-fingerprint-subversion.md`。新逻辑在 `kong_fingerprint_monitor*.go`（service、repository）、
`kong_fingerprint_handler.go` 的只读端点（`/monitor`、`/monitor/slots`、`/monitor/episodes`、`/records` 含 `?ids=...` 回查）与 `admin_kong_fingerprint.go` 路由，迁移 912 与 915（`kong_fingerprint_monitor_meta`、`kong_fingerprint_monitor_identities` 及测试表 `context` 索引）；指纹库支持可选 `unreleased_families`、测试器升级 `rule_version = "3"` 并落库 `context.completion_summary`、巡测新增跨轮子版本定型与读路径守卫，均在 fork 自己的文件内。碰上游的点：

- **装配**（`wire_gen.go`）：没设 `KONG_FINGERPRINT_MONITOR=off`、配置合法且指纹测试器可用时建巡测并 `Start`；
  `SetMonitor` 交给指纹 handler（巡测没启动时状态端点返回 `enabled: false`，导出端点照常）；cleanup 里
  `StopKongFingerprintMonitor`，与哨兵等其他组件并行停止，都在关库之前完成。
- **借用上游额度服务的内部件，不改它**（`kong_fingerprint_monitor_quota.go`）：`OpenAIQuotaService` 的
  `privacyClientFactory`、`buildCodexCommonHeaders`、`chatGPTUsageURL`、`openaiQuotaUpstreamTimeout`、`CacheCreditsSnapshot`，
  加上 fork 的 `KongQuotaAccountLock`。巡测用账号存着的 access token 读用量，不经 token provider（那条路在令牌过期又没有刷新
  令牌时会把账号置为错误）。
- **rebase 时复核**：上游改用量接口的地址、请求头或响应结构（`OpenAIQuotaUsage`）时，巡测的额度读取跟着走同一份；上游改
  `CacheCreditsSnapshot` 的写回内容时，确认它仍只写读数与 credits 余额、不触发用卡。
- **开关**：环境变量 `KONG_FINGERPRINT_MONITOR`（缺省 `on`，`off` 关闭），其余参数见设计第 8 节。

### 额度用尽时 Codex 认得的回包

Responses 端点（`/v1/responses` 及其子路径，HTTP 与长连接）上，key 的总额度与 5 小时 / 日 / 7 天限额、用户按平台的日 / 周 /
月额度、订阅的日 / 周 / 月限额用完时，回与上游账号额度用完同一类型的 429：`error.type` 是 `usage_limit_reached`，`error.code`
一律是网关已有的 `USAGE_LIMIT_EXCEEDED`，带窗口长度 `limit_window_minutes`（两种月额度都是 30 天滚动窗口，记 43200），错误里
带着恢复时刻的（用户按平台额度）再带 `resets_at`、`resets_in_seconds` 与 `Retry-After`。Codex 按 `type` 认出“用量已用完”：不
重试，这一轮结束并显示恢复时刻；上游原来的写法（`insufficient_quota`、`rate_limit_exceeded`、`billing_error` 403、长连接直接
以 1008 关闭）它要么看不出是额度，要么没有恢复时刻。余额不足、其他端点与其他协议不变。主体在 `service/kong_usage_limit.go`
（认错误、拼回包）与 middleware、handler 各自的 `kong_usage_limit.go`。

- **`code` 为什么不用 `usage_limit_reached`**：Codex 只拿 `code` 区分 `spend_limit_reached`；运维错误日志则按 `type` / `code`
  归类，认得 `USAGE_LIMIT_EXCEEDED`（归为本地业务限制、P3），不认得 `usage_limit_reached`（会落成 `api_error`、P1）。
- **中间件两处短守卫**（`api_key_auth.go`）：`abortWithAPIKeyQuotaError` 开头、订阅限额拒绝的 `AbortWithError` 之前。
- **handler 六处**：`openai_gateway_handler.go` 里 HTTP 的额度检查与在途预留被拒时 `billingErrorDetails` 之前各一个短守卫；长连接
  建立时的额度检查与在途预留、简易模式每轮的额度检查，关闭连接（或返回关闭错误）之前各一行先发错误事件（带 `status: 429`，
  Codex 按 HTTP 429 的同一套规则认）。`openai_gateway_count_tokens.go` 里 `/responses/input_tokens` 的额度检查一个短守卫。
- **响应已经开始流式输出时不用新回包**（排队心跳、compact 保活先提交了响应头）：照旧以原来的写法在流里结束。Codex 在流内的
  `response.failed` 里本来也不认这个类型；它重试，重试的请求不必排队时在开始输出前被拒，拿到新的 429。
- **恢复时刻**：只取错误里已有的 `window_resets_at`（用户按平台额度带着它；已经过去的不给）。key 限额与订阅限额的判限处不往错误里
  带窗口起点（鉴权快照里也没有），这两类只给窗口长度。真要给，得在 `billing_cache_service.go` 判限返回处附上窗口起点。
- **改到的上游测试**：`api_key_auth_test.go` 里 Responses 端点 key 额度用完的类型与错误码断言；`openai_gateway_handler_test.go`
  的长连接用例结构多一个 `kongUsageLimitEvent` 字段，两处关闭断言前先读掉错误事件，简易模式每轮复查的两个用例打开它。
- **rebase 时复核**：上游在 Responses 的 HTTP 或长连接入口新增额度检查的位置、或给额度类错误新增种类时，要接上同样的守卫；上游
  改了这几类错误的定义（`ErrAPIKeyQuotaExhausted`、`ErrAPIKeyRateLimit*`、`ErrUserPlatform*QuotaExhausted`、订阅的
  `Err*LimitExceeded`）时看分类还认不认得；运维错误日志改了按 `code` 归类的规则时看 `USAGE_LIMIT_EXCEEDED` 还落在业务限制；上游
  自己改用 `usage_limit_reached` 时去掉这一定制。

### 给受保护方留额度

设计见工作区 `DESIGN-work-reserve.md`（第 3.1、3.5 节）。两件事：

**计划规则暂停的账号只作兜底**（`service/kong_plan_rule_pause.go`）。快照条目多一个 `paused_by`（只许 `rule`、只随 `paused` 为真，
省略时指纹不变；`kong_plan_contract.go` 的解析与校验）。两轮排序本来就把暂停的条目排进计划暂停段，次序不改；补上已绑定的会话：
- `kongPlanReuseSticky`（`kong_plan_binding.go`）开头：账号被计划规则暂停、而分组里有正常账号能接（同组 OpenAI OAuth、可服务、定层为
  第一层或 credits 层、条目不暂停、会话与并发有余量；不看模型）时不复用，按入层换号同一套记下旧账号，最终准入后条件替换绑定。
- 长连接每轮请求前的钩子（`openai_gateway_handler.go` 的 `BeforeRequest`，persistent 复核之后一个短守卫）：非首轮、所用快照条目被计划
  规则暂停、输入里没有 `*_output` 项、有正常账号能接时以“请重连”关闭（先看条目，绝大多数轮次不读账号、不看输入）。
- “有正常账号能接”与选号同一口径看负载：启用批量负载时要求在途加排队除以负载因子不到 100%，关闭时只看并发上限。
- 账号视图的 `routing.paused_by` 给出所用快照条目暂停的来由（额度页据此区分计划规则与热度暂停）。
- **部署顺序**：网关先于边车。旧网关不认 `paused_by`，带它的发布会被拒。

**其他用途共用的放行额度**（`service/kong_dispatch_budget.go`，表 `migrations/914_kong_dispatch_budget.sql`，仓储
`repository/kong_dispatch_budget_repo.go`，管理端点 `GET` / `PUT /api/v1/admin/kong/dispatch-budget`）。主会话整体替换一份设置（状态
allow / pause / off、美元额度、起算时刻、预计下次评估时刻、评估时刻、豁免的 key）；评估时刻不比当前的新时 409（同一轮改设暂停可以
盖过放行，完全相同的重发按成功；金额取到 6 位小数、时刻取到微秒，与库里一致）。设置与累计在同一个原子快照里；发布只在短锁里换快照，累计查询
另一把锁串行、不挡发布（写回前设置换过就丢掉）；设置只往新的方向换（迟到的旧设置、读到的空结果不覆盖）。后台每 20 秒按编号
增量累加 `usage_logs.total_cost`，每 5 分钟再整段重算、与增量结果取大（同一份设置下只增不减，明细被清理也不回落；进程重启后按
剩下的明细重算）。金额按百万分之一美元比较，额度为 0 的放行一律拒绝；恢复时刻往后取整到秒。拒绝的错误
（`ErrKongDispatchExhausted` / `ErrKongDispatchPaused`）带 `window_resets_at`（预计下次评估，已过去时取此刻加 30 分钟），由上一节的
回包写成 `usage_limit_reached`。碰上游的点：
- `billing_cache_service.go` 的 `CheckBillingEligibility` 第一行：HTTP 各端点与长连接建立时都经它。
- `openai_gateway_handler.go` 长连接每轮请求前的钩子（persistent 复核与计划规则暂停的复核之前一个短守卫，额度用完时先回额度事件，
  不让它们抢先以“请重连”关闭）：标准模式下后续轮次不再经过计费检查，这里单独查。
- 装配（`wire_gen.go`）：建组件并 `Start`、管理端点、退出时在 `requestSupportSteps` 调 `StopKongDispatchBudget`（保证排空期间仍拦截请求）；`handler.go` 一个字段；`routes/admin.go` 一行注册。
- **rebase 时复核**：`CheckBillingEligibility` 仍是各生成端点与长连接建连的必经检查；长连接后续轮次的钩子位置没变。

### 单进程运行与优雅停机阶段（`main.go`、`wire_gen.go`）

fork 的节奏账本、计划存储、余额刷新器、指纹巡测与降档哨兵均以单进程独占为前提，容器部署采用整容器替换而非进程内蓝绿双 worker 重载：

- `cmd/server/main.go`：默认不启用上游 Unix 蓝绿监督器（`os.Getenv("KONG_ALLOW_SUPERVISOR") == "1" && graceful.ShouldSupervise()`），确保线上始终单进程运行。
- `cmd/server/wire_gen.go`：后台周期任务（`KongFingerprintMonitor`、`KongPlanBalanceRefresher`）挂在 `backgroundSteps`，请求支撑与准入组件（`KongTicketObserver`、`KongOpenAIAccountPace`、`KongRequestLiveness`、`KongCodexCatalog`、`KongDowngradeGuard`、`KongDispatchBudget`）挂在 `requestSupportSteps`，两者均在 `infraSteps` 关闭 Redis / Ent 之前完成。

### 上游安全拒绝默认不计入自动封号

上游将非生图 OpenAI 安全拒绝（含模型层 `refusal`）、`cyber_policy`、`claude_safeguard` 默认计入用户自动封号计数。自用号池不希望偶发上游拒答误封自己的账号，本 fork 将该选项默认关闭（仅留证，不计入封号）：

- `backend/internal/service/content_moderation.go`：`defaultContentModerationConfig()` 中 `CyberPolicyExcludeFromBanCount` 默认 `true`；`parseContentModerationConfig` 先构造默认配置再反序列化，空配置或不含该键的旧 JSON 均保持 `true`，显式配置为 `false` 时才计入封号。
- `frontend/src/views/admin/RiskControlView.vue`：表单初始值与缺省回退同步为 `true`。
- 测试：`content_moderation_kong_test.go` 守住空配置与旧 JSON 默认不封号；上游的 `claude_safeguard_audit_test.go`、`content_moderation_cyber_test.go`、`content_moderation_test.go`、`gateway_claude_safeguard_test.go` 对应断言已对齐。

## 本地验证的已知差异

⚠️ **判断测试是否通过只看 `go test` 自己的退出码或完整的 FAIL 计数。** 上游测试会往 stderr 打
大量日志（`[Billing] Using fallback pricing...` 之类），所以
`go test ./... | grep -v '^ok' | head -20` 这种写法会被日志噪音占满前几十行、把 FAIL 行整段切掉，
而管道的退出码来自 `head` 不是 `go test`——两头都在骗人，结果是"全绿"的假象。

`go test -tags=unit ./internal/service/` 在 Windows 上会有一个上游测试失败：
`TestOllamaProbeCallback_StaleLongDoesNotOverrideNewShort`（`stale long callback must not pass
the CAS`）。**它在纯上游基线 tag 上同样失败**，与本 fork 的定制无关，CI（Linux）也是绿的——
属平台或时序相关。遇到时不要顺着它排查，先在 `git worktree add <tmp> <base tag>` 的纯上游树上
复现一次，确认是上游自带的再放过。

`TestCommandCodeGatewayPassesThroughCatalogProtocols` 在 Windows 上时过时不过（纯上游代码上实测 40 次失败 31 次）：
它用 `time.Now().UnixNano()` 拼唯一地址，Windows 时钟粒度粗，相邻两次调用会拿到同一个值、撞上同一个缓存键。
遇到时同样先在纯上游树上复现。

gjson 副本的 `TestJSONString` 在 Go 1.27 下失败，原版 v1.18.0 同样失败，与副本的改动无关。跑副本的测试时用
`go test -skip TestJSONString ./...`。副本是嵌套 module，父模块的 `go test ./...` 不会跑到它，要单独跑。

请求体快速路径的对照基准 `backend/internal/handler/testdata/kong_openai_body_fastpath_golden.json`
**必须在不含快速路径的代码上录制**，否则就失去了"原版本"的意义。步骤：
`git worktree add <tmp> <功能后端提交>^`；把 `kong_openai_body_fastpath_e2e_test.go` 与 `internal/pkg/kongcorpus/`
复制过去，再放一份测试构建的桩 `internal/service/kong_testhooks_unit.go`（`KongSwapOpenAIRequestZstdForTest` 照抄，
`KongSetOpenAIBodyFastpathForTest` 与 `KongSetOpenAIBodyFastpathItemsOffForTest` 写成空操作）；在那里用
`KONG_BODY_FASTPATH_GOLDEN=update` 跑 `TestKongOpenAIBodyFastpathGolden`，把生成的基准拷回来；回到当前代码不带这个
变量再跑一遍，全关、全开与四项逐项关闭这六个子测试都要通过。新增 e2e 用例之后也要这样重录。

**`-race` 下上游测试套整体不干净**，这不是本 fork 的问题：每次都报十几个竞态、几十个连带失败的用例，
并且每次不一样。竞态全在上游的测试写法上——测试桩不加锁、并行用例各自 `gin.SetMode`、改包级变量时上一个
用例的后台协程还在跑、构造器起了 worker 之后测试再改字段；碰到生产文件的几处（`account.go` 的模型映射缓存、
`grok_free_quota_gate.go`、`email_service.go`）也都是测试自己制造的共享。另有两个用例在 race 构建下变慢而失败：
工具 Schema 的分配次数守卫、16MiB WS 首帧超时。这些噪声由 `kong-race.yml` 的分诊脚本 `.github/kong/race_triage.py`
判定，不逐个去修；上游代码的缺陷让测试程序崩溃、或让一类竞态反复出现时，就按可提给上游的修复来修（排在定制清单
最前，同时给上游提 PR）。修复改的行相对基线算本 fork 的代码，之后经过这些行的竞态都会判红，所以要修到这一类不再
出现为止。分诊分两遍跑：
第一遍只跑本 fork 的用例（`kong_*_test.go` 与 `*_kong_test.go` 里定义的，`-run` 按用例名选），包没跑完、本 fork 的
用例失败且不只是因为检测到竞态、或竞态的调用栈里有本 fork 的代码时红；第二遍跑全量，抓上游用例走到本 fork 代码时的
竞态，规则相同，只是包没跑完（崩溃、中途退出）只在崩溃栈里有本 fork 的代码时才红——上游用例偶尔会让整个包的测试
程序崩溃（例如测试用 `timezone.Init` 改全局 `time.Local` 时，别的用例遗留的后台协程正在读，读到被撕裂的值后段错误），
本 fork 的用例已在第一遍完整跑过，不必因此判红。本 fork 的代码按两样认：`kong_*.go` 文件，以及相对上游
基线（最近的 `base/*` tag）新增的行——接入点在上游名字的文件里，只认 `kong_*.go` 会漏掉它们。唯一例外是两次访问都在
gin 的全局模式上的竞态：并行用例 `gin.SetMode`，调用栈常经过 zstd 发送的接入点，但与本 fork 无关。上游噪声（含崩溃）
列在运行摘要里，不影响结论。

`kong-race.yml` 在推 `main` 且改了后端时自动跑，也可以手动触发（可指定包与 `-run`，指定了 `-run` 时只跑那一遍、按
第一遍的口径判）；缺省跑所有含 `kong_*.go` 的包。分诊规则改动后，拿历次运行的日志回放一遍（`gh run view <id> --log`，去掉每行的
`race\tRace detector\t<时间> ` 前缀即是 go test 的原始输出）。要在纯上游基线上复现作对照：从 `base/*` tag
建临时分支、只把 `.github/workflows/kong-race.yml` 与 `.github/kong/` 加进去、push 后
`gh workflow run kong-race.yml --ref <该分支> -f packages='<要比的包>'`（基线上没有 `kong_*.go`，缺省的包
清单是空的，必须显式指定，如 `./internal/service/`），比完删分支（`workflow_dispatch` 要求 workflow 文件
存在于被指定的 ref 上，所以必须建分支）。

## 版本号与发布

发布 tag 形如 `v<上游基线版本>-kong.<n>`。序号在同一上游基线内递增，跟进新基线时归 1
（`v0.2.5-kong.7` → `v0.2.6-kong.1`）。

`-kong.<n>` 后缀参与版本比较（见 `update_service.go` 的 `parseVersion`），所以序号必须是
数字；精确的上游基线 SHA 记在 tag message、release body 与镜像 OCI label 里。

两份 GoReleaser 配置的 `prerelease` 固定为 `false`：上游的 `auto` 按 SemVer 把带后缀的 tag 标成预发布，
而版本检查查的是 `/releases/latest`、回滚候选也排除预发布——那样本 fork 的每个正式发布都对它们不可见。

镜像发布到 GHCR：**`ghcr.io/someonekong/sub2api`**。注意**不是** `sub2api-kong`——镜像名写死在
`.goreleaser.yaml` 的 `image_templates` 里（`<owner>/sub2api`），只有 owner 取自环境变量，与仓库名
无关。改名要动那个上游文件，多一处 rebase 冲突面，而 namespace 已经足够区分，所以保持现名。
推 `v*` tag 即触发
`.github/workflows/release.yml` 构建发布，镜像名由 `github.repository` 推导，无需配置。

发布行为由**仓库变量 `SIMPLE_RELEASE=true`** 控制：只出 x86_64 的 GHCR 镜像，跳过多架构
qemu 与其它产物。部署目标只有 amd64，这样省掉大半构建时间。用仓库变量而不是改 workflow，
是为了不增加 `release.yml` 的 rebase 冲突面——上游本就留了 `vars.SIMPLE_RELEASE` 这个入口。
未配 Docker Hub / Telegram secrets 时，相应步骤自带守卫会跳过。

**发布镜像的底座。** 镜像由 `.github/release-tools/release-images.sh` 用 `Dockerfile.goreleaser` 构建，不传构建参数，
用的就是 ARG 默认值。本 fork 把 `ALPINE_IMAGE` 从上游的 `alpine:3.21`（2026-11-01 停止维护）改成 `alpine:3.23`，并在装
运行时依赖之前加一行 `apk upgrade --no-cache`：官方底座镜像自带的包（CA 包、libssl 等）会落后于源里的安全更新，而
`apk add` 不升级已装的包。底座用浮动 tag、不钉 digest：回滚用的是 GHCR 上已有的镜像和冷备，从不重新构建旧版本，钉住
只会让底座拿不到更新。`pg_dump`、`psql` 与 libpq 是从 `postgres:18-alpine` 复制来的，它的 Alpine 版本与运行时底座不同，
换底座时在构建出的镜像里跑一下 `pg_dump --version`、`psql --version`。上游自己升了 `ALPINE_IMAGE` 时这一行会冲突，取较新
的那个。

**Go 版本。** 发布的二进制由 goreleaser 编译，Go 取自 `backend/go.mod` 的 `go` 行（各 workflow 的 `setup-go` 都用
`go-version-file`）。标准库有影响服务端的漏洞（Security Scan 的 govulncheck 会报）而上游还没升时，本 fork 先把这一行升到修复
版本，连同根目录 `Dockerfile` 的 `GOLANG_IMAGE`（golang 官方镜像设了 `GOTOOLCHAIN=local`，版本低于 go.mod 会直接编译失败）与
`backend-ci.yml`、`security-scan.yml`、`release.yml` 里 "Verify Go version" 步骤写死的版本号。上游升到同一版本或更高时这几行会
冲突，取上游的、去掉 `[kong]` 注释。

版本号无需在开发时维护：打 tag 即决定。`release_matrix.py plan` 把 tag 版本写进工作区的
`VERSION` 文件（`go:embed` 进二进制）；上游要求被打 tag 的提交里 `VERSION` 已等于 tag 版本，本 fork 改成与去掉
`-kong.<n>` 后缀的版本核对，基线版本写错仍会被拒。手工构建则走 `--build-arg VERSION`（ldflags 优先级
最高）。**裸 `go build` 不传参时自报仓库里 `VERSION` 的值，即上游版本号，属预期**——该文件
刻意不跟随本 fork 的版本。

## 与上游同步

当前基线：`git tag -l 'base/*' --sort=-creatordate | head -1`（按时间排，不能按字典序——
`base/v0.2.10` 会排在 `base/v0.2.7` 前面）。跟进新基线：

```bash
git fetch upstream --tags
git tag -a base/<版本>-<sha8> <sha> -m "上游基线：<sha>"
git push origin base/<版本>-<sha8>
git rebase <新 base>          # 重放 base..main；上游已合并的修复提交在这一步丢掉
```

冲突只会出现在定制触及的文件上。要知道是哪些：

```bash
git diff --name-only $(git tag -l 'base/*' --sort=-creatordate | head -1)..HEAD
```

重放之后按「各定制的挂点与 rebase 复核」逐节核对上游在这些位置的改动。
