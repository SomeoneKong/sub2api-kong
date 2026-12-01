-- 指纹巡测（fork 专有）：测试记录加来源、指纹结论与开测快照，各份加 novelty，另建巡测自己的状态、异常段、平时时隙与
-- 额度读取四张表。设计见仓库根的 DESIGN-openai-fingerprint-monitor.md。只加可空列与新表，旧版本的代码不读不写它们。
-- 全部语句幂等，可重入。

ALTER TABLE kong_fingerprint_tests
    -- manual（管理后台）/ guard（降档哨兵）/ monitor（巡测）；旧记录为空，来源未知
    ADD COLUMN IF NOT EXISTS origin TEXT,
    -- 指纹自己的结论：两层判定给出结论时它指向的候选，回报名对不上时也照记；没给出结论时为空
    ADD COLUMN IF NOT EXISTS decided TEXT,
    -- 开测时的账号快照与巡测的时隙信息；巡测的归类在状态提交时补进来
    ADD COLUMN IF NOT EXISTS context JSONB;

CREATE INDEX IF NOT EXISTS kong_fingerprint_tests_origin_idx
    ON kong_fingerprint_tests (origin, started_at, verification_id);
CREATE INDEX IF NOT EXISTS kong_fingerprint_tests_pair_idx
    ON kong_fingerprint_tests (account_id, target_model, started_at);

ALTER TABLE kong_fingerprint_probes
    -- 这一份不像库内任何模型的程度（ood.py 的 novelty）；拆不出题的份为空
    ADD COLUMN IF NOT EXISTS novelty DOUBLE PRECISION;

-- 每个（账号, 模型）的巡测状态：到期时刻、当前时隙、追踪、连续正常次数、进行中的段等，整行按最新状态覆盖。
CREATE TABLE IF NOT EXISTS kong_fingerprint_monitor_pairs (
    account_id   BIGINT      NOT NULL,
    target_model TEXT        NOT NULL,
    state        JSONB       NOT NULL,
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (account_id, target_model)
);

-- 每段异常一行：从一次异常开始，到连续两次正常、停止巡测或未能复查为止。
CREATE TABLE IF NOT EXISTS kong_fingerprint_monitor_episodes (
    id           UUID        PRIMARY KEY,
    account_id   BIGINT      NOT NULL,
    target_model TEXT        NOT NULL,
    started_at   TIMESTAMPTZ NOT NULL,
    -- 开始显示的时刻；只在"复查中"就结束的段为空
    shown_at     TIMESTAMPTZ,
    ended_at     TIMESTAMPTZ,
    -- recovered / stopped / unverified
    end_reason   TEXT,
    detail       JSONB       NOT NULL,
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS kong_fingerprint_monitor_episodes_pair_idx
    ON kong_fingerprint_monitor_episodes (account_id, target_model, started_at);
CREATE INDEX IF NOT EXISTS kong_fingerprint_monitor_episodes_open_idx
    ON kong_fingerprint_monitor_episodes (ended_at);

-- 每个平时时隙一行。纳入巡测时建第一个时隙，移出时以 removed 结束，所以纳入区间由它推出。
CREATE TABLE IF NOT EXISTS kong_fingerprint_monitor_slots (
    id              UUID        PRIMARY KEY,
    account_id      BIGINT      NOT NULL,
    target_model    TEXT        NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL,
    planned_at      TIMESTAMPTZ NOT NULL,
    -- 开测时绑定的测试
    verification_id UUID,
    ended_at        TIMESTAMPTZ,
    -- tested / interrupted / skipped / removed；未结束时为空
    outcome         TEXT,
    detail          JSONB       NOT NULL DEFAULT '{}'::jsonb
);

CREATE INDEX IF NOT EXISTS kong_fingerprint_monitor_slots_pair_idx
    ON kong_fingerprint_monitor_slots (account_id, target_model, planned_at);
CREATE INDEX IF NOT EXISTS kong_fingerprint_monitor_slots_planned_idx
    ON kong_fingerprint_monitor_slots (planned_at);
CREATE INDEX IF NOT EXISTS kong_fingerprint_monitor_slots_open_idx
    ON kong_fingerprint_monitor_slots (ended_at) WHERE ended_at IS NULL;

-- 每个账号最近一次巡测额度读取：成功时带准入快照，两个目标模型与 1 小时内的重启都用它。
CREATE TABLE IF NOT EXISTS kong_fingerprint_monitor_reads (
    account_id BIGINT      PRIMARY KEY,
    read_at    TIMESTAMPTZ NOT NULL,
    ok         BOOLEAN     NOT NULL,
    error      TEXT,
    snapshot   JSONB
);
