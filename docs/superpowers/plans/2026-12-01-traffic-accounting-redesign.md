# 流量统计重建 Implementation Plan

> 2026-12-01 审阅后的可执行版本。下文覆盖同日初稿里与现码冲突的步骤。从 Task 1 开始，按编号做，不要跳。

**Goal:** 把流量统计收成「2 张不可变流水 + 5 个物化计数 + 1 条写入路径」，做到不丢、不重、不错归属、可对账、可重建。用户流量只有一种算法。

**Architecture:** agent 报内核累计值和 `hop_key`，面板持有游标并算差分，上报因此幂等。归属按 `hop_key` 查 `hop_map`，端口复用不再串账。计费只认末跳，写入 `traffic` 时冻住用户、规则和出口。周期是 `cycle_start` 时间戳。物化计数只服务配额热路径，可从流水重建。

**Tech Stack:** Go 1.26 + chi + SQLite（`internal/db`，迁移从 `0074` 起）+ coder/websocket（`internal/wsproto`）；React 19 + Vite（`web/`）。本机没有 Go 时，测试用 `docker run --rm -v <repo>:/src -w /src golang:1.26-bookworm`，容器内 `export PATH=/usr/local/go/bin:$PATH`。

## 已锁决策

| # | 决策 |
|---|---|
| 1 | 倍率只在用户级。删除节点倍率和组合节点倍率。它们今天不进用户配额，删除时不迁移历史 |
| 2 | 单向只在用户级。删除节点单向之前，先出报告，人工确认后再写。现码是「用户单向或末跳节点单向」 |
| 3 | 线路配额、出口配额保持原始字节。线路记该逻辑段首跳自己看到的上+下，不把末跳字节倒记到入口。出口记末跳上+下 |
| 4 | 规则 owner 必填和 `is_system` 不挡这次重建。删 `username <> 'admin'` 会让概览变大，单独做 |

准确的定义：面板字节 = 内核 nft 计数器字节。含重传和协议头，不等于下载文件大小。

方向不变量：内核 `original` = 上行，`reply` = 下行。userspace relay 里客户端到上游 = 上行。禁止为了「看起来像下载量」对调。

## 硬约束

- 线上协议只增不改。新 agent 在旧路径删除前同时发累计值和 `up`/`down`。老 agent 只发增量时必须继续可用。
- 累计路径用显式标记识别（`CumUp`/`CumDown` 用指针，或单独的 `cumulative` 布尔）。不要用 `omitempty` 的字段是否出现来判断：零值会被省略，和老帧分不清。
- `hop_key` 参与 `computeRev`。`RuleName` / `OwnerName` 仍从哈希中剥离。
- Task 2 和 Task 3 必须进同一次发版。只上 Task 2 会让所有节点重下发并 flush 内核计数器，而 agent 还不会用旧 key 保住 flush 前的字节。
- 归属查询只按 `hop_key`。唯一例外是 Task 11 的老帧临时兜底，按 `(node, proto, port)` 查 `hop_map`，并单独计数。影子比对不把这些节点算进切换门槛。
- `enqueueCounters` 不得按 `proto/port` 把累计值相加。同一跳留最新累计值。增量帧和累计帧不进同一个槽。
- 不新增 counters ack 帧。现有协议里 counters 是单向推送。agent 每次上报内核绝对累计，面板用 `counter_cursor` 做差。写成功不等于字节已落库，下一次累计上报会把缺口补上。
- 老 agent 还在发增量时，不删 `pendingCounters` / `reAddCounters`。
- `applySerialized` 在 flush 之前采样，这批字节必须打上旧 `hop_key`，然后再换内存里的 key 表。
- 计费只认 `is_last` 的末跳。每一跳都记的只有 `traffic_node`。
- 线路配额记段首跳观察到的字节，始终上+下。单向用户的线路进度会因此变大，迁移说明要写明。
- 倍率用千分位整数 + 余数进位。禁止对每批 `round(chargeable × floatRate)` 累加。
- 前端不得出现 `× rate`。`billed` 由后端算好下发。v0.19.3 的本期/累计上下行保留，从 `traffic.up` / `traffic.down` 汇总，展示原始字节。配额进度用 `billed`，旁边标单位。
- 周期物化计数只累加 `hour >= cycle_start` 的批次。迟到批次进流水，不进新周期计数。分桶用现成的 `hourKey()`，固定 Asia/Shanghai，按面板收到的时间。协议里没有采样时间，不做 `sampleAt` 钳制。
- 归不了属的字节进 `traffic_unattributed` 并告警。空 `hop_key` 不是身份。
- 统计 SQL 里删除 `WHERE username <> 'admin'` 是单独任务，不挡流水。没有测试流量功能，不在这次加 `is_system`。
- 迁移从 `0074` 起，每个迁移只做一件事。
- 代码注释只解释 WHY 与不变量，不写任务编号、方案代号、审阅轮次。
- 每个任务结束 `go vet` 相关包且 `go test` 相关包全绿。前端任务再加 `cd web && npm run build`。
- 不删 `user_nodes.rate_mbps` 和授权带宽字段。那是限速，不是计费倍率。
- 新表 `traffic` 接入现有小时保留，默认 30 天（`--traffic-hourly-retention-days`）。90 天仍待定，但不能没有清理。
- 命令入口是 `nft-server` 子命令，沿用已有的 `export` / `import`。不要加启动参数 `--verify-traffic`。
- 这次不发版，不推 Docker Hub，不改线上容器。

## 数据模型补充

`hop_map` 在设计稿的列之外，写入时还要冻住这些字段，否则规则一删就无法入账：

```text
user_id, via_node_id, exit_host, exit_port, is_last, position
```

编辑规则只在 `rule_hops` 上换新 `hop_key`。旧 key 留在 `hop_map`，给在途批次用。`rule_hops.hop_key` 的唯一索引是部分索引：`WHERE hop_key <> ''`。测试夹具和尚未改过的直插 SQL 可以省略该列，默认空串不会互撞。

五个物化计数：`users.cycle_billed`、`users.total_billed`、`users.cycle_carry`、`user_nodes.cycle_raw`、`user_landing_exits.cycle_raw`。

配额改读这些列之前，必须先从现有计数回填，否则切换瞬间所有人进度归零。

## 任务顺序

| 任务 | 内容 | 依赖 |
|---|---|---|
| 1 | `rule_hops.hop_key` | 无 |
| 2 | `hop_key` 进入 `computeRev` | 1 |
| 3 | agent 打标并持久化；flush 前用旧 key | 2，与 2 同发版 |
| 4 | 协议累计字段 + 队列分流 | 3 |
| 5 | `counter_cursor` 与面板侧差分 | 4 |
| 6 | 流水表、带冻结列的 `hop_map`、未归属表、保留任务接线 | 1 |
| 7 | 写入 `hop_map` | 6 |
| 8 | 用户千分位倍率、`cycle_start`、carry | 无，须在 10 之前 |
| 9 | `cycle_raw` 列 | 无，须在 10 之前 |
| 10 | `applyLedger` | 5、7、8、9 |
| 11 | 双写；老帧端口兜底只作为临时例外 | 10 |
| 12 | 从旧计数回填五个物化计数 | 8、9、11 |
| 13 | 配额改读物化计数 | 12 |
| 14 | 周期重置收口到一处 | 13 |
| 15 | 节点单向迁移报告（只出报告，不自动写） | 14 |
| 16 | `nft-server verify-traffic` | 10 |
| 17 | `nft-server reconcile-traffic`，新的只读 WS 拉计数 | 5、7 |
| 18 | 仿真 harness | 10 |
| 19 | 前端改读后端算好的值，删节点倍率与节点单向入口 | 13、15 的报告已落地 |
| 20 | 影子比对，只统计已带 `hop_key` 的节点 | 11 |
| 21 | `traffic_ledger_only` 停写旧字段 | 20 的差额能解释 |
| 22 | `exit_bytes` 总额回填，再删旧列旧表 | 21 稳定一个版本，且 15 已人工确认 |

发版边界：Task 2 和 Task 3 之间不打 tag。Task 13 之前不让配额去读仍为 0 的新列。Task 19 删节点单向 UI 之前，Task 15 的报告必须已经能跑。

---

### Task 1: 为每一跳生成 `hop_key`

**Files:**
- Create: `internal/db/migrations/0074_rule_hop_key.sql`
- Modify: `internal/db/queries.go`、`internal/db/rules.go`
- Test: `internal/db/rule_hop_key_test.go`

**Produces:**
- `RuleHop.HopKey string`（json `hop_key`）
- `NewHopKey() string`：8 字节随机数的 16 位小写 hex，建跳时调用

- [x] **Step 1: 写下失败测试**

`TestRuleHopKeyRegeneratedOnEdit`：同一规则连续两次 `RegenerateRule`，两次 `hop_key` 都是 16 位且不同；旧 key 不得再出现在 `rule_hops`。只查这张表。

- [x] **Step 2: 运行确认失败**

`go test ./internal/db/ -run TestRuleHopKeyRegeneratedOnEdit -count=1`

- [x] **Step 3: 加列、回填、部分唯一索引**

```sql
ALTER TABLE rule_hops ADD COLUMN hop_key TEXT NOT NULL DEFAULT '';
UPDATE rule_hops SET hop_key = lower(hex(randomblob(8))) WHERE hop_key = '';
CREATE UNIQUE INDEX idx_rule_hops_hop_key ON rule_hops(hop_key) WHERE hop_key <> '';
```

空串不是身份。全量唯一索引会让省略该列的测试插行在第二个空串上失败。

- [x] **Step 4: 接入结构与写入路径**

`ruleHopCols` 末尾加 `hop_key`，`scanRuleHop` 同步。`RegenerateRule` 的 INSERT 传入 `NewHopKey()`。直插 SQL 的测试夹具可以继续省略该列。

- [x] **Step 5: 全绿**

`go test ./internal/db/ ./internal/server/ -count=1`

- [x] **Step 6: Commit**

```bash
git commit -m "feat(db): give every rule hop a stable hop_key"
```

---

### Task 2: `hop_key` 参与 `computeRev`

**Files:** `internal/nft/nft.go`、`internal/server/server.go`、`internal/server/rev_test.go`

- [x] 改名不改变 rev。只改 `HopKey` 必须改变 rev。
- [x] `computeRev` 清零 `RuleID` / `RuleName` / `OwnerName` 时不清 `HopKey`。
- [x] 所有构造 `nft.Rule` 的路径填入 `HopKey`。
- [x] 内容相同且 `HopKey` 未变的 reconcile 用例仍跳过下发。
- [x] 不在此任务单独发版。

---

### Task 3: agent 侧打标与持久化

**Files:** `internal/daemon/handlers.go`、`internal/daemon/counters.go`、`internal/daemon/agentmeta.go`、`internal/daemon/state.go`

- [x] `AgentMeta.HopKeys map[string]string`，键为 `proto/port`，随 `state.json` 持久化。
- [x] `applySerialized` 成功后才用新规则集替换这张表。
- [x] flush 前的采样用替换前的表打标，再进入 `pendingCounters`。
- [x] 表里没有的样本留空 `hop_key`。面板按空 key 归入未归属，不按端口猜。
- [x] 重启后 `LoadState` 恢复该表。
- [x] 此任务与 Task 2 一起才允许发版。

---

### Task 4: 协议累计字段 + 队列分流

**Files:** `internal/wsproto/messages.go`、`internal/server/hub_counters.go`

- [x] `CounterSample` 增加 `HopKey`、`CumUp *int64`、`CumDown *int64`，或等价的显式累计标记。老字段 `up` / `down` / `bytes_delta` 保留。
- [x] 新 agent 同时发累计值和增量，直到 Task 21 停写旧路径。
- [x] `enqueueCounters` 按身份分槽：累计样本留最新值，不与增量相加。
- [x] 帧里同时有累计标记和 `up` 时，只走累计路径。
- [x] 现有 `traffic_accounting_test.go` 仍发增量帧，必须继续通过。

---

### Task 5: `counter_cursor` 与面板侧差分

**Files:** `internal/db/migrations/0075_counter_cursor.sql`、`internal/db/counter_cursor.go`、`internal/server/hub_counters.go`

- [x] 表结构按设计稿。主键 `(node_id, hop_key)`。
- [x] `cum >= last` → `cum - last`。`cum < last` → `cum`，并记一次 discontinuity 审计。无游标 → `cum`。
- [x] 同一份累计值连发三次，第二次起 delta 为 0。
- [x] 不在此任务删除 agent 的 pending 队列。

---

### Task 6: 流水表

**Files:** `internal/db/migrations/0076_traffic_ledger.sql`

- [x] 建 `traffic`、`traffic_node`、`hop_map`、`traffic_unattributed`。
- [x] `hop_map` 含冻结列：`user_id`、`via_node_id`、`exit_host`、`exit_port`、`is_last`、`position`。
- [x] 把 `traffic` / `traffic_node` 接上 `internal/db/retention.go` 的小时清理，默认 30 天。

---

### Task 7: 写入 `hop_map`

**Files:** `internal/db/rules.go`、下发规则集的路径

- [x] `RegenerateRule` 成功后为新 key 插入 `hop_map`。不删除该规则的旧 key。
- [x] `is_last` 按该次重建的最大 position 冻结。`via_node_id` 用段首逻辑节点。出口用当时的 `exit_host` / `exit_port`。`user_id` 用当时的 `owner_id`。
- [x] 规则删除不删 `hop_map`。在途样本仍能入账。
- [x] 空 `hop_key` 不写入 `hop_map`。

---

### Task 8: 用户级计费字段

**Files:** `internal/db/migrations/0077_user_billing_fields.sql`

- [x] 加 `billing_rate_milli`、`cycle_start`、`cycle_carry`、`cycle_billed`、`total_billed`。
- [x] `billing_rate <= 0` 的用户写成 1000，与现码「小于等于 0 当 1」一致。
- [x] `chargeBilled(chargeable, rateMilli, carry)` 满足 `Σ billed == round(Σ chargeable × rate)`。

---

### Task 9: 线路与出口的原始流量列

**Files:** `internal/db/migrations/0078_cycle_raw_counters.sql`

- [x] `user_nodes.cycle_raw`、`user_landing_exits.cycle_raw`。
- [x] 语义写进注释：线路是段首跳观察到的上+下；出口是末跳上+下。都不乘倍率，也不吃单向开关。

---

### Task 10: `applyLedger`

**Files:** `internal/server/ledger.go`

单事务六步：按 `hop_key` 归组 → 查 `hop_map` → 用 Task 5 算 delta → 末跳写 `traffic`，所有跳写 `traffic_node` → upsert 流水和物化计数 → 提交。失败整单回滚。

- [x] 未知 key 或空 key 进 `traffic_unattributed`，其余样本继续入账。
- [x] 账号 `cycle_billed` 只在末跳、且 `hour >= cycle_start` 时增加。
- [x] 线路 `cycle_raw` 只在该跳是段首时，加上这一跳自己的上+下，记到 `via_node_id`。
- [x] 出口 `cycle_raw` 只在末跳且出口键命中时增加。
- [x] `billed` 走千分位 + carry。单向只认 `hop_map` 冻住的用户单向，不读节点单向。
- [x] 用户已删除时仍用 `hop_map.user_id` 入账。

---

### Task 11: 双写

- [x] 累计帧走新路径，并双写旧计数，供影子期对照。
- [x] 老增量帧仍走 `applyAccounted`。双写进流水时若没有 `hop_key`，按 `(node, proto, port)` 查 `hop_map`，记 `legacy_fallback`。
- [x] 不要求新旧总额在单向、端口兜底、舍入方式不同时相等。

---

### Task 12: 回填物化计数

在 Task 13 之前执行：

- `cycle_billed` / `total_billed` 从现有 `traffic_used_bytes` 与 `billing_rate` 回填，口径与 `userBillableTraffic` 一致。
- `user_nodes.cycle_raw` 从 `user_nodes.traffic_used_bytes` 回填。这一步沿用旧的单向口径；回填之后的新字节才改成始终上+下。说明里写清这个断点。
- `user_landing_exits.cycle_raw` 从 `used_bytes` 回填。
- `cycle_start` 用该用户当前周期起点。没有起点的用现在。

---

### Task 13: 配额改读物化计数

- [x] 账号配额比 `cycle_billed`。线路和出口比 `cycle_raw`。
- [x] 倍率 5 的用户撞账号配额时，线路配额仍按原始字节。
- [x] 此任务合入前，Task 12 的回填必须已经在迁移里完成。

---

### Task 14: 周期重置收口

- [x] `CheckAndResetTrafficCycle` 前移 `cycle_start`，清零 `cycle_billed`、`cycle_carry`、两列 `cycle_raw`。保留 `total_billed` 和流水。
- [x] `ResetAllUserTraffic` 额外清 `total_billed`，仍不清流水。
- [x] 不再新增任何清 `rules.exit_bytes` 的路径。该字段等到 Task 22 才删。

---

### Task 15: 节点单向迁移报告

- [x] 列出「在单向节点上有规则、且自身未设单向」的用户。只打印，不写库。
- [x] 人工确认前，不删 `nodes.unidirectional`，不删节点详情上的方向按钮。
- [x] 确认后的写入是另一次显式操作，不放进面板启动迁移。

---

### Task 16: `nft-server verify-traffic`

- [x] 子命令，不是启动参数。沿用 `export` / `import` 的解析方式。
- [x] 从 `traffic` 按 `cycle_start` 重算用户的 `cycle_billed`、`total_billed`、`cycle_carry`。`--fix` 只写这三个。线路和出口的 `cycle_raw` 只列出，不回算。
- [x] 漂移报告按用户和线路列出。

---

### Task 17: `nft-server reconcile-traffic <node>`

- [x] 新增一条只读 WS 请求，让节点返回当前内核累计和它的 `hop_key` 表。
- [x] 不复用 probe 或 logs。
- [x] 与 `counter_cursor` 比对。差额写入报告，不自动改游标。

---

### Task 18: 仿真 harness

- [x] 1000 组随机种子。注入 flush、重启、重发、丢帧、乱序、端口复用、规则重建。
- [x] `Σ 被接受的 delta == Σ 真实生成的字节`。
- [x] `Σ billed == round(Σ chargeable × rate)`。
- [x] 未归属字节等于注入的未知 key 字节。

---

### Task 19: 前端

改这些文件，不只有初稿点名的四个：

- `web/src/lib/fmt.js`
- `web/src/pages/users/List.jsx`
- `web/src/pages/users/Detail.jsx`
- `web/src/pages/Dashboard.jsx`
- `web/src/pages/NodeRepo.jsx`
- `web/src/pages/my/Subscribe.jsx`（含 `WeekTraffic`）
- `web/src/components/RulesTable.jsx`
- `web/src/pages/users/LandingSourceCard.jsx`
- `web/src/components/ui.jsx`
- `web/src/pages/nodes/List.jsx`
- `web/src/pages/nodes/Detail.jsx`

- [x] 用量展示读后端下发的 raw 上下行。配额进度读 `cycle_billed`。出口和线路进度读 `cycle_raw`，标签写「原始流量上限」。
- [x] 删除节点新建、组合节点、节点列表上的倍率与单向入口。节点详情的方向按钮等 Task 15 确认后再删。
- [x] `show_rate_to_user` 这次不动。
- [x] 用户详情去掉「最后一跳节点若是单向」这句，改成只认用户开关。并写明精确到小时的统计从迁移日开始。
- [x] `cd web && npm run build`。列表、详情、订阅页的配额读 `cycle_billed`；规则表和出口列读原始字节，不乘倍率。

---

### Task 20: 影子比对

- [x] 只比较已经带 `hop_key` 上报的节点。
- [x] 老口径是 `round(traffic_used_bytes × billing_rate)`，新口径是 `cycle_billed`。差额只记日志，不相等也不切换。
- [x] `legacy_fallback` 计数单独列出，不混进差额门槛。

---

### Task 21: 停写旧字段

- [x] 配置 `traffic_ledger_only`，默认 false。
- [x] 为 true 时停止写 `users.traffic_*`、`rule_hops.total_bytes` / `billed_bytes` / `last_bytes*`、`rules.exit_bytes`、`node_raw_traffic`、`daily_*`、`hourly_raw_traffic`。
- [x] 打开后累计样本只进账本，`verify-traffic` 用户漂移为 0。由测试覆盖。生产库的开关不在这里打开，页面数字由账本重算，不会回退到已删除的列。

---

### Task 22: 删旧列与旧表

- [x] 迁移先把日流量、小时流量、节点原始流量和 `exit_bytes` 折进 `traffic` / `traffic_node`。节点单向冻到已有 `hop_map.one_way`，只冻用户自己没开单向的行。
- [x] 删除 `nodes.rate_multiplier`、`nodes.unidirectional`、`node_hops.traffic_multiplier`、`rule_hops.billed_bytes`、`rule_hops.last_bytes*`、`rules.exit_bytes`、`node_raw_traffic`、`daily_node_raw_traffic`、`daily_user_traffic`、`hourly_raw_traffic`、`users.traffic_used_bytes`、`total_traffic_used_bytes`、`traffic_up/down_bytes`、`total_traffic_up/down_bytes`、`users.billing_rate`。
- [x] 不删 `rate_mbps`。落地 `used_bytes` 保留，但样本不再写它，配额读 `cycle_raw`。
- [x] 节点详情去掉计费方向。倍率只写在用户的 `billing_rate_milli`。精确到小时的统计从迁移日开始，更早的只有总额。
- [x] 小时清理保留 `1970-01-01T00`。日保留天数不再另删同一张账本。

生产库不在这里回填，也不在这里改线上开关。升级后的面板用自己的迁移完成折算。

## 验收

1. `Σ traffic.billed (按 user) == users.total_billed`
2. `Σ traffic` 里 `hour >= cycle_start` 的 raw = 该用户本期实际流量
3. `round(Σ chargeable × rate) == Σ billed`
4. `Σ traffic.up/down (hour)` = 该小时曲线
5. 每个节点上 `Σ traffic_node >=` 该节点末跳进入 `traffic` 的字节
6. `Σ traffic_unattributed == 0`，或与已知不可归属样本一致且已告警
7. `nft-server verify-traffic` 漂移为 0
8. 100 MiB 单跳传输后，`raw` 增量与内核计数器增量一致
