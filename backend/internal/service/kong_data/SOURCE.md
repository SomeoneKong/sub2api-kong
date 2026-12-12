# 账号指纹测试的文本指纹库

`gpt_text_bank.json` 用于账号指纹测试的模型归因（设计见仓库根 `DESIGN-openai-fingerprint-test.md`）。
它由工作区的 `sub2api-probe-lab/fingerprint/library.py build` 生成，原样复制进来，不手改。

当前版本：sub2api-probe-lab/fingerprint 的 `library/gpt-text-v7.json`，`built_at` 2026-12-12T02:13:45Z。11 个已发布的 GPT 模型加
未发布类 sol-1201：gpt-6.3-astra 约 40 份，其余 10 个约 100 份（11-18 三批与 12-12 两批），sol-1201 75 份，都是合并挑战，推理
强度 low，instructions 为网关的默认 instructions。
之前各版本的文件保留在 sub2api-probe-lab/fingerprint 的 `library/` 下，各版本的样本、验收与替换原因见那里的 `README.md`。

库里有：
- 模型列表，去掉未发布类就是指纹测试可选的目标；
- 合并挑战的题目全文与各题的名字；
- 建库时的推理强度与 instructions 摘要；
- 每个模型在每道题上的用词与词对计数；
- 两层判定的参数（阈值、最多份数、第一层温度、第二层的 w / m / cap）；
- 未发布类名单 `unreleased`（可选）：还没发布、只有暂定名的模型，照常参与判定但不能当测试目标。

加载时逐项校验（`kongParseFingerprintBank`）：计数缺一个模型、题目与计数对不上号时，评分照样会算出
看起来正常的分数，而不是报错。instructions 摘要必须等于网关当前的默认 instructions：两者不同，
模型的写法就和库里的样本不可比。luna 档（gpt-5.6-luna、gpt-6-luna）必须在库里且不是未发布类；未发布类
不能在难分的一对里。

**换库不必重新构建镜像**：外部库放在环境变量 `KONG_FINGERPRINT_BANK` 所在的目录里，经管理接口换上，不重启
（设计见仓库根 `DESIGN-openai-fingerprint-test.md` §3）。内置的这份是没设外部库、显式回到内置、或启动时外部库坏掉时用的库。
每一份探测记录都带着当时所用库的内容摘要、来源、未发布类名单与判定规则版本，换库后历史结论仍能复核，也能凭存下的回答原文重算。

## 换外部库的步骤

1. 在 sub2api-probe-lab/fingerprint 补采数据并建库（未发布的模型用 `library.py build --unreleased <暂定名>` 标出），按那里
   `library/README.md` 的"发布一份库之前"验收：交叉验证、跨批次留出、序贯模拟；`ood.py check --library <候选>` 在网关现行的
   novelty 阈值下通过；方法字段（挑战、推理强度、instructions 摘要、阈值、最多份数、第二层最少份数、难分的一对）与本目录的内置库
   一致。把完整摘要、未发布名单与验收结果记进那里的库表。
2. 把库文件传到外部库目录（`KONG_FINGERPRINT_BANK` 指向其中的 `bank.json`）的 `bank.next.json.tmp`，同目录 `mv` 成 `bank.next.json`。
3. `POST /api/v1/admin/kong/fingerprint/bank/reload`（省略请求体等于 `{"source": "candidate"}`；有请求体时只能是这个形式，写错返回 400）。
   库本身无效（校验不过、超过 16 MiB）返回 422，文件与现行库都不变。
4. 核对返回的 `after.digest` 与库表一致、`after.unreleased` 是预期的名单、`consumers` 里巡测与哨兵是 `running`（`waiting` 表示这份库
   测不了它配置的模型，`reason` 写明缺什么：巡测跳过那个目标，哨兵不凭票关闭、不测指纹）。巡测状态接口 `GET /api/v1/admin/kong/fingerprint/monitor` 的
   `library` 一块随时可看现行库、目录里的候选与上一版、最近一次换库。
5. 回滚：`{"source": "prev"}` 回到上一版（`bank.prev.json`；重试返回 `unchanged`，不会把撤下的库换回来），`{"source": "embedded"}`
   回到内置库；更早的版本从库表取存档文件，按第 2、3 步当作候选换上。

宿主上的路径与命令见工作区 `sub2api-ops/sub2api.md` 的"换指纹库"。

## 换内置库的步骤

1. 在 sub2api-probe-lab/fingerprint 补采数据并建库，先通过 `sub2api-probe-lab/fingerprint/STRATEGY.md` 里的验收（交叉验证、跨批次留出、序贯模拟）。
2. 把新库文件原样复制为 `backend/internal/service/kong_data/gpt_text_bank.json`，再更新本说明里的版本。
3. 重算 golden：在工作区的 `sub2api-probe-lab/fingerprint/` 下运行
   `python export_golden.py --library library/<新库> --data data/<含全部模型的一批> --out <本仓库>/backend/internal/service/testdata/kong_fingerprint_text_golden.json`
   （当前 golden 用的是 `--library library/gpt-text-v7.json --data data/pk10.jsonl data/sol-1201-d1.jsonl`）。它重写 golden：库文件的摘要、各份回答的分段
   与得分、判定序列。不给 `--out` 时写到工作区的 `sub2api-kong`。
4. 在 `backend/` 下跑 `go test -tags=unit -run '^TestKong' ./internal/service/`：golden 测试先核对摘要与内置库一致，
   再逐项比对 Go 与 Python 的分段、得分与判定。
5. 换题就是换库：题目全文在库里，代码不存题目。网关默认 instructions 变了也要重建库。

外部库只用来换同一方法下的新样本，网关加载时强制检查：题目、推理强度、instructions、阈值、最多份数、第二层最少份数与难分的那一对
都是方法的一部分，管理端弹窗与文档按它们写成了固定说明，与内置库不同的外部库一律拒绝。要改其中任何一项，是改方法，要随代码一起
发布：换内置库，并同步弹窗文案与设计文档。
