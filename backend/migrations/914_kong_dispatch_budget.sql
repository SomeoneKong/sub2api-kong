-- 其他用途共用的放行额度（fork 专有）：主会话设的状态、美元额度、起算时刻、预计下次评估时刻、评估时刻与豁免的 key。
-- 设计见工作区 DESIGN-work-reserve.md 第 3.1 节。只有一行（id = 1）；没有行 = 功能关闭。只加表，旧版本的代码不读不写它。
-- 全部语句幂等，可重入。

CREATE TABLE IF NOT EXISTS kong_dispatch_budget (
    id             SMALLINT       PRIMARY KEY CHECK (id = 1),
    state          TEXT           NOT NULL,
    budget_usd     DECIMAL(20, 6) NOT NULL,
    start_at       TIMESTAMPTZ    NOT NULL,
    next_eval_at   TIMESTAMPTZ    NOT NULL,
    evaluated_at   TIMESTAMPTZ    NOT NULL,
    exempt_key_ids BIGINT[]       NOT NULL DEFAULT '{}',
    updated_at     TIMESTAMPTZ    NOT NULL DEFAULT now()
);
