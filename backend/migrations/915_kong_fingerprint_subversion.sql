-- 指纹巡测跨轮子版本定型支持表：全局有效基线世代号（baseline_seq / last_active_baseline）与各本地账号最近可信上游身份
-- （last_known_identity），与既有巡测表完全向后兼容。全部语句幂等，可重入。

CREATE TABLE IF NOT EXISTS kong_fingerprint_monitor_meta (
    key        TEXT        PRIMARY KEY,
    value      JSONB       NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS kong_fingerprint_monitor_identities (
    account_id BIGINT      PRIMARY KEY,
    identity   TEXT        NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS kong_fingerprint_monitor_episodes_started_idx
    ON kong_fingerprint_monitor_episodes (started_at, id);
