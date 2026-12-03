-- API key 的 Codex 客户端上下文设置（fork 专有）：是否扩大上下文窗口、按模型单独设置的窗口与自动压缩位置。
-- 设计见仓库根的 DESIGN-codex-compact-limit.md。没有行 = 默认设置。只加表，旧版本的代码不读不写它。全部语句幂等，可重入。

CREATE TABLE IF NOT EXISTS kong_api_key_codex_context (
    api_key_id BIGINT      PRIMARY KEY,
    settings   JSONB       NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
