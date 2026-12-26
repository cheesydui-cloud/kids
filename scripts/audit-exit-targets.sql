-- 存量出口盘点（v0.25.15 目的地守卫上线前/后各跑一次）
--
-- 用法：在面板数据目录对 panel.db 执行
--   sqlite3 panel.db < scripts/audit-exit-targets.sql
--
-- v0.25.15 起转发规则的出口目标按创建者分级拦截：
--   * 回环 / 链路本地（含 169.254.169.254 云元数据）/ 组播 / 未指定：
--     任何人的规则都会被拦（保存时拒绝；已存量规则在 Agent 侧被扣住不生效）
--   * 内网段（10/8、172.16/12、192.168/16、100.64/10、fc00::/7）：
--     普通用户（含无主规则）被拦；管理员自有规则放行
-- 本查询列出所有「字面 IP 命中上述段」的存量规则，供逐条处置：
--   * 回环出口：改用该机内网地址（管理员规则）或迁走本机服务
--   * 普通用户的内网出口：改为公网目标，或由管理员评估后以管理员规则重建
-- 域名型出口无法用 SQL 盘点：它们在 Agent 每 60 秒重解析时按同一守卫复验，
-- 翻进被拦段的域名会被自动扣住并出现在节点状态的「未解决目标」里，
-- 升级后请逐节点检查该状态。

SELECT r.id        AS rule_id,
       r.name      AS rule_name,
       r.exit_host AS exit_host,
       r.exit_port AS exit_port,
       COALESCE(u.username, '(无主)') AS owner,
       COALESCE(u.role, 'user')       AS owner_role,
       CASE
         WHEN r.exit_host LIKE '127.%'
           OR r.exit_host LIKE '169.254.%'
           OR r.exit_host IN ('0.0.0.0', '::1', 'localhost')
           THEN '全员拦截：回环/链路本地/元数据，必须改'
         ELSE '内网段：普通用户被拦，管理员放行'
       END AS disposition
FROM rules r
LEFT JOIN users u ON u.id = r.owner_id
WHERE r.exit_host LIKE '127.%'
   OR r.exit_host LIKE '169.254.%'
   OR r.exit_host LIKE '10.%'
   OR r.exit_host LIKE '192.168.%'
   OR r.exit_host LIKE '100.64.%' OR r.exit_host LIKE '100.65.%'
   OR r.exit_host LIKE '100.66.%' OR r.exit_host LIKE '100.67.%'
   OR r.exit_host LIKE '100.68.%' OR r.exit_host LIKE '100.69.%'
   OR r.exit_host LIKE '100.7_.%' ESCAPE '\'
   OR r.exit_host LIKE '100.8_.%' ESCAPE '\'
   OR r.exit_host LIKE '100.9_.%' ESCAPE '\'
   OR r.exit_host LIKE '100.1__.%' ESCAPE '\'
   OR r.exit_host LIKE '172.16.%' OR r.exit_host LIKE '172.17.%'
   OR r.exit_host LIKE '172.18.%' OR r.exit_host LIKE '172.19.%'
   OR r.exit_host LIKE '172.2_.%' ESCAPE '\'
   OR r.exit_host LIKE '172.30.%' OR r.exit_host LIKE '172.31.%'
   OR r.exit_host IN ('0.0.0.0', '::1', 'localhost')
   OR r.exit_host LIKE 'fe80:%'
   OR r.exit_host LIKE 'fc__:%' ESCAPE '\'
   OR r.exit_host LIKE 'fd__:%' ESCAPE '\'
ORDER BY disposition, r.id;
