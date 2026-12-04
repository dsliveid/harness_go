-- 主库 0016：可发布制品目录（工具分发的「发布侧」）
-- 依据 docs/系统内置工具可安装性与多端协同.md §4.1（制品 manifest）与 §4.3（建议数据表）。
--
-- 🔴 与 0004 的 tool_packages 的**本质区别（改动前必读，勿合并两表）**：
--   - tool_packages：**本机已安装状态**。一包一行，只存当前启用版本
--     + previous_version 回滚指针（见 0004_market.sql:38-52）。
--   - artifacts（本表）：**可发布制品目录**。粒度 (kind, name, version)，
--     天然支持**多版本并存**——客户端可能还停在旧版，需要能下载历史版本。
--
--   举例：某包发布了 1.0 / 1.1 / 1.2，本机当前装 1.1。
--   ⇒ artifacts 有 3 行（目录），tool_packages 只有 1 行（当前状态）。
--   若把两者合并成一张表，要么丢失「可下载的历史版本」，要么丢失「回滚指针」。
--
-- 数据流向是**单向派生**：包产物（internal/market 的 pkg.zip）→ 登记到本表。
-- 禁止反向：本表不参与「本机装了什么」的判定（那是 tool_packages 与设备
-- capabilities 投影的职责）。
--
-- 铁律：已发布的迁移文件永不修改，只能追加新文件。

-- ============ 可发布制品目录 ============
CREATE TABLE IF NOT EXISTS artifacts (
  id               TEXT PRIMARY KEY,                  -- 服务端生成 ID
  kind             TEXT    NOT NULL,                  -- plugin | mcp | tool | skill（对齐 toolapi.Kind）
  name             TEXT    NOT NULL,                  -- 制品的稳定名（跨版本不变，差量计算的连接键）
  version          TEXT    NOT NULL,                  -- 语义版本
  risk             TEXT    NOT NULL DEFAULT '',       -- readonly | write | command | danger
  install_mode     TEXT    NOT NULL DEFAULT '',       -- 随包内置 | 按需下发（文档 §2.3）
  deps_json        TEXT    NOT NULL DEFAULT '[]',     -- 客户端依赖（JSON 数组：fs / shell / node>=18 …）
  entrypoint       TEXT    NOT NULL DEFAULT '',       -- 包内可执行文件相对路径
  content_hash     TEXT    NOT NULL DEFAULT '',       -- sha256（幂等键的一半，见文档 §2.5）
  signature        TEXT    NOT NULL DEFAULT '',       -- ed25519（缺失默认拒绝安装，文档 §2.6）
  origin           TEXT    NOT NULL DEFAULT '',       -- builtin | market | extension
  min_host_version TEXT    NOT NULL DEFAULT '',       -- 最低宿主版本（不满足则安装置 blocked）
  created_at       INTEGER NOT NULL,
  updated_at       INTEGER NOT NULL
);

-- 同一制品的同一版本只能登记一次；不同版本必须能共存（这就是本表存在的理由）。
CREATE UNIQUE INDEX IF NOT EXISTS idx_artifacts_kind_name_version
  ON artifacts(kind, name, version);

-- 按名查（差量计算：拿某工具的「全部可发布版本」与设备已装版本比对）
CREATE INDEX IF NOT EXISTS idx_artifacts_name ON artifacts(name);

-- 按类目查（列表页：只看插件 / 只看技能）
CREATE INDEX IF NOT EXISTS idx_artifacts_kind ON artifacts(kind);
