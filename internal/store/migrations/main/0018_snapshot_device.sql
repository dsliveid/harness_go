-- 0018 快照归属设备：区分「服务端本地快照」与「设备本地快照」。
--
-- 背景（2026-12 实测事故，会话 d9763577）：
--   端侧（desktop）执行的每一次 write_file / edit_file / delete_file 都会在
--   **用户机器本地盘**落快照，但服务端完全不知情。实测数据：
--     · 该会话有 14 次成功的端侧写操作（edit_file 10 + write_file 4）
--     · 主库 snapshots 表中该会话记录数 = 0
--     · 现有 120 条快照全部来自三个服务端本地执行的旧会话
--   后果：UI 的「快照与回滚」面板看不到端侧改动，RollbackService.Revert
--   也无行可依 —— 端侧改动事实上无法通过界面回滚。
--
-- 🚨 为什么是「加列」而不是复用 kind
--   kind 表达的是**时序语义**（before / after / checkpoint），是回滚算法的
--   判据（revert 找 before、reapply 找 after）。把「来源」塞进 kind 会让
--   两个正交概念耦合：判来源要解析字符串，且将来加一种来源就得改 kind 取值
--   集合，容易与既有 revert/reapply 分支互相污染。加一列，两个维度各自纯净。
--
-- 🚨 为什么空串表示「服务端本地」（不做回填）
--   存量 120 条快照全部由服务端本地执行产生，空串恰好就是它们的真实归属。
--   因此**无需任何 UPDATE 回填**，旧数据天然语义正确、天然向后兼容；
--   只有新增的端侧快照才会写入非空 device_id。
--
-- 铁律（迁移规范，见 0008 与 0015 文件头）：
--   1. 已发布的迁移文件**永不修改**，任何变更只能追加新的 NNNN_xxx.sql；
--   2. 本文件由 applyMigrations 在**独立事务**内执行，SQL 内严禁出现 BEGIN/COMMIT；
--   3. ALTER TABLE ... ADD COLUMN 不可重复执行，仅靠版本号保证只跑一次。

ALTER TABLE snapshots ADD COLUMN device_id TEXT NOT NULL DEFAULT '';

-- 按设备检索快照（阶段 A/B：列出某设备产生的快照、校验恢复归属）。
-- 与 idx_snapshots_session 互补：那个按会话列，这个按设备列。
CREATE INDEX IF NOT EXISTS idx_snapshots_device ON snapshots(device_id, created_at);
