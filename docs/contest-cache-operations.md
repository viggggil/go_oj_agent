# Contest 排行榜缓存运维

MySQL 保存提交事实、题目结果和用户汇总；Redis 保存可重建的查询投影。缓存允许短暂投递延迟，单次页面的总数、排名和各题内容在一个 Lua 读取内保持一致。不同页面请求仍使用实时榜单。

## 启用和升级

默认本地配置和 Compose 配置均设置 `leaderboard_cache.enabled: true`。没有 Redis 连接时 Contest 仍可启动、消费结果和通过 MySQL 返回排行榜。缓存开关不控制 RabbitMQ 消费者；关闭缓存不会停掉成绩更新。

已有安装应按以下顺序升级：

1. 暂停全部 Contest 实例和比赛提交，保留 RabbitMQ，待处理结果仍在持久队列中。
2. 备份 Contest 数据库。使用部署使用的迁移流程确认 `000001`、`000002` 已应用，再应用 `000003_create_leaderboard_outbox` 和 `000004_index_cache_lag`。初始化 SQL 挂载仅处理新 MySQL 卷，已有卷不能通过重新启动自动补迁移。
3. 在消费者暂停期间回填已有题目结果。该命令按用户提交事务，可安全重跑，不重置已存在的用户版本：

   ```bash
   CONTEST_MYSQL_DSN='.../oj_contest?parseTime=true' \
     go run ./services/contest/cmd/leaderboard-backfill
   ```

4. 更新 Judge 和 Contest。比赛提交请求携带比赛窗口信息；Judge 与 Contest 服务需部署兼容版本后再恢复比赛提交。普通题库提交无此字段要求。更新调用 `UpdateContest` 的客户端，使其原样携带详情中的 `updated_at` 到 `expected_updated_at`。
5. 确认 Redis 地址、密码、DB、namespace 和超时配置，启动 Contest。访问一个已授权比赛的排行榜，首次缺失回源 SQL，后台登记比赛并重建。仅报名、尚无结果的用户仍不上榜。
6. 观察命中率、SQL 回源、Outbox 积压和最老事件年龄。冷启动没有活动代次时 relay 会重试；首次访问触发重建后恢复投递。没有启动时全量扫描全部比赛，以免大量历史比赛同时消耗数据库。

迁移顺序为 `000001` → `000002` → `000003` → `000004`。升级所需的业务表由对应 Contest migrations 管理。新安装在 Compose 初始化流程中应用全部迁移。不得清空业务事实或数据库卷来完成升级。

禁用缓存：将 `leaderboard_cache.enabled` 设为 `false`，或使用 `KRATOS_LEADERBOARD_CACHE_ENABLED=false` 覆盖配置，然后按正常部署流程重启 Contest。此时 relay/maintenance 不启动，排行榜直接查询 MySQL，结果事务继续生成 Outbox。重新启用后首次访问触发重建，保留的 pending 事件继续重试。

应用回滚时优先关闭缓存，保留 `000003` 的用户版本和投递状态。删除派生表会丢失版本栅栏和投递进度，再升级需要回填并重建全新的 Redis 代次；不能重置单个用户版本后继续使用原代次。`000004` 的 down 仅删除索引。

## 运行观测

`server.metrics_address` 控制独立运维端口，空字符串禁用。默认本地监听 `127.0.0.1:9105`；Compose 内部监听 `:9105`，可由同一网络中的监控服务抓取 `contest-service:9105/metrics`，不映射公网端口。

```bash
curl http://127.0.0.1:9105/metrics
curl http://127.0.0.1:9105/debug/vars
```

端口仅暴露进程级数值，不包含用户/比赛 ID、源码或默认的 pprof handler。`/metrics` 是 Prometheus 文本格式；`/debug/vars` 是相同计数的 JSON。进程重启后计数归零，多实例分别抓取后聚合。

| 指标（前缀均为 `contest_leaderboard_`） | 含义 |
| --- | --- |
| `cache_hits`、`cache_misses`、`cache_errors` | API Repository 缓存命中、回源请求、Redis 非结构错误；cooldown 中的请求计为 miss |
| `sql_fallbacks` | 实际 SQL 回源次数，经过 singleflight 合并；短期 SQL 页面复用不重复计数 |
| `outbox_backlog`、`outbox_dead` | pending/dead 队列数量及 dead 数量，15 秒刷新一次 |
| `outbox_oldest_microseconds` | 数据库 UTC 时间计算的最老 pending/dead 年龄；空队列为 0 |
| `outbox_observed_at_seconds`、`observation_errors` | 上次成功刷新时间及刷新失败次数，用于识别保留旧 gauge 的监控故障 |
| `outbox_applied`、`outbox_failures` | 成功确认次数；sink 重试、dead、claim 和确认失败次数 |
| `update_microseconds_total` | 已成功确认事件从数据库 created_at 到应用/确认的累计延迟，除以 applied 增量可观察平均延迟 |
| `rebuilds`、`rebuild_failures`、`rebuild_microseconds_total` | 实际重建尝试、失败及累计耗时；争抢租约得到 busy 不计尝试/失败 |
| `transaction_retries` | MySQL 死锁/锁等待超时的完整事务重试次数 |

结构不完整、dirty、签名变化、代次切换和过期均触发回源；Redis 连接错误另外触发 5 秒 cooldown。判题写入不等待 Redis。维护线程只处理被请求过的比赛，最多并行两项；每场比赛每 5 秒检查，代次 TTL 为 10 分钟，周期对账年龄为 5 分钟。超过 30 秒或最老未投递事件造成的可接受陈旧窗口会拒绝缓存读取。

## 故障处理

- **Redis 断开或 key 丢失**：先看 `cache_errors`、`sql_fallbacks` 和 pending backlog。成绩仍写入 MySQL。恢复 Redis 后后台重新从一致性 SQL 快照构建新代次；不能仅重放未确认事件恢复已被淘汰的已确认成绩。重建失败采用退避。
- **缺少汇总**：日志出现 `leaderboard summaries missing; run migration backfill` 时，确认迁移和回填已执行。暂停消费者完成回填后再恢复，不清空事实。
- **dead 事件**：查看 `contest_cache_outbox.last_error`、payload schema 和版本，修正产生错误快照的代码或数据损坏原因，再使用受控运维流程恢复该事件投递。不要将坏消息盲目改为 applied；dead 会使榜单无法维持可信的新鲜度，安全行为是 SQL 回源。
- **进程在 claim 后退出**：30 秒租约到期后新实例可领取。旧 token 无法确认新租约；Redis 已写入但确认失败时完整快照安全重放，版本不会回退。
- **多实例重建冲突**：busy 是正常结果。旧 owner 不能续租、激活或清理新 owner 的代次。不要只删除活动指针或单个用户版本来强制更新；等待维护重建完整代次。
- **管理员编辑冲突**：`ABORTED` 表示更新时间令牌已过期，重新读取详情并让管理员确认最新配置。不要自动把原请求用新的令牌重发，避免覆盖他人编辑。

诊断 SQL 仅读 Contest 自有派生数据：

```sql
SELECT status, COUNT(*) FROM contest_cache_outbox GROUP BY status;
SELECT id, contest_id, user_id, result_version, retry_count,
       lease_until, last_error, created_at
FROM contest_cache_outbox
WHERE status IN ('pending', 'dead') ORDER BY created_at, id LIMIT 50;
```

## 可重复验证和性能记录

```bash
make test-integration
go test -race ./services/contest/internal/biz \
  ./services/contest/internal/data ./services/contest/internal/server
```

Docker runner 使用独立 project 和测试卷、随机端口；测试创建/删除随机 MySQL schema，Redis 只操作测试 namespace。MySQL 测试账户需要建库权限。Runner 结束时只删除测试 project，不接触当前业务容器。

| 行为 | 验证位置 |
| --- | --- |
| 并发编辑冲突、报名/归档顺序、令牌严格递增 | `contest_concurrency_integration_test.go` |
| 提交授权等待配置事务完成，再依据数据库时钟和已提交配置检查 | `contest_concurrency_integration_test.go` |
| 精确开始/结束边界，以 MySQL statement clock 验证 | Judge `contest_deadline_integration_test.go` |
| 同用户结果并发、事务 rollback、旧消息/乱序/失效 | `leaderboard_outbox_integration_test.go`、结果消费者和 E2E 测试 |
| Redis 写后确认失败、新 relay 接手、重复消费不加版本 | `leaderboard_failure_integration_test.go` |
| 两个 Repository 争抢重建、旧 owner 失效 | `leaderboard_failure_integration_test.go`、generation 测试 |
| 构建期间更新、排序并列/ID 2 与 10、空榜分页、部分 key/全丢失 | `leaderboard_rebuild_integration_test.go`、generation/Redis 测试 |
| 真实 socket 断开、成绩继续入库、连接恢复后 SQL 重建 | `leaderboard_failure_integration_test.go`（MySQL + 独立 miniredis）；真实 Redis Lua 另有集成覆盖 |
| 归档权限、命中不读 SQL、回源合并/取消 | biz leaderboard access 测试、`leaderboard_cache_test.go` |
| 100 用户/10 题的混合读写负载、分页逐项 SQL 对比、丢失后恢复 | `leaderboard_load_integration_test.go` |
| 1000 用户/10 题的 MySQL 与 Redis 查询对照、冷读回源、逐页结果一致性 | `leaderboard_query_integration_test.go` |

运行独立负载测试（地址指向专用测试依赖，不能指向生产实例）：

```bash
CONTEST_TEST_MYSQL_DSN='.../oj_contest?parseTime=true' \
CONTEST_TEST_REDIS_ADDR='127.0.0.1:6379' \
  go test -count=1 -v ./services/contest/internal/data \
  -run TestLeaderboardLoadAndRecoveryProfile
```

测试日志记录 OS/架构、CPU 线程数、参赛人数、题目数、写入速率、刷新 QPS、命中率、SQL 回源、P95/P99、relay 时间、重建与缓存丢失后的恢复耗时。样本为 100 用户、10 题、page_size=20、8 个读 worker 共 400 次请求、4 个写 worker 共 20 个结果。SQL 基线是 100 次单线程 Repository 查询；Redis 样本为混合并发，不能把两者 QPS 比值当成固定加速倍数。它衡量 Repository 路径，尚不包含 Gateway、认证、公网延迟和生产规模容量。

2026-10-05 的完整集成本地实验（Linux amd64、Ryzen 7 8845H、16 线程、Docker MySQL 8.4/Redis 7.4）：热读约 1124 QPS、命中率 100%、回源 0、P95 9.70 ms/P99 16.99 ms；SQL 单线程约 19.2 QPS、P95 60.11 ms/P99 70.05 ms；混合窗口结果写入约 56.2 条/秒，relay 处理 20 个事件约 436 ms；初次重建约 131 ms，key 全丢失后的 SQL 重建约 132 ms。生产性能目标需要在实际参赛人数、题目数和刷新负载下再次测量，本实验只提供可重复的基线与正确性验收。

三项千人榜单实验的基线、逐轮结果和原始日志汇总见 [千人比赛排行榜实验报告](reports/contest-leaderboard-2026-12-04/REPORT.md)。

## 实验 A：千人排行榜查询对照

使用独立 MySQL 和 Redis 实例。测试为每次运行创建独立的 MySQL schema 和 Redis namespace。

```bash
CONTEST_TEST_MYSQL_DSN='...@tcp(127.0.0.1:23306)/oj_contest?parseTime=true' \
CONTEST_TEST_REDIS_ADDR='127.0.0.1:26379' \
  go test -count=1 -v ./services/contest/internal/data \
  -run '^TestLeaderboardQueryProfile$' | tee leaderboard-query-profile.log
```

固定 1000 名上榜用户、10 题和每页 20 人。MySQL 基线使用关闭缓存的 Repository，Redis 热读使用已建好代次的 Repository。每轮每组先用同样的 40 次请求预热连接，再由 8 个并发 worker 各发 50 次请求。50 页每轮各读 8 次，两组使用同一套请求分配，并逐个校验总人数和条目内容。三轮的执行顺序为 MySQL → Redis、Redis → MySQL、MySQL → Redis。测量窗口无成绩写入，计时覆盖 Repository 调用。百分位采用最近秩法，汇总百分位使用每组 1200 个样本，汇总 QPS 为请求总数除以三轮测量窗口的总时长。

冷读在 Redis 榜单构建前单独测量。每轮用新的 Repository 实例向尚无活动代次的 Redis 发起 8 个并发首页请求，MySQL 数据已由参考榜单查询预热。这里的 SQL 回源次数是服务指标 `sql_fallbacks` 的增量。按当前 SQL 实现，一个完整的 20 行查询执行 22 条 SELECT（总数、排名页和每名用户各一条题目明细），事务控制语句另计。MySQL 基线的 1200 个请求均直接读 SQL；热读的 1200 个请求均命中 Redis，排行榜请求内执行 0 条 SELECT。

### 2026-12-03 实测

测试代码提交 `5f94716`。Linux amd64（WSL2），Ryzen 7 8845H，16 逻辑 CPU，WSL 内存约 7.4 GiB，Go 1.26.0，Docker Desktop Engine 29.7.2。MySQL 8.4.11 和 Redis 7.4.11 使用项目 Compose 配置，未单独设置容器 CPU 或内存上限。客户端通过本机映射端口连接，测量范围为 Contest Repository。

| 路径 | 轮次 | 请求数 | QPS | P50 (ms) | P95 (ms) | P99 (ms) | 命中 / 未命中 | 实际 SQL 回源 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| MySQL | 1 | 400 | 215.78 | 36.03 | 40.96 | 42.94 | — | — |
| MySQL | 2 | 400 | 213.38 | 36.93 | 42.36 | 47.90 | — | — |
| MySQL | 3 | 400 | 220.32 | 35.62 | 40.35 | 41.97 | — | — |
| MySQL | 汇总 | 1200 | 216.45 | 36.22 | 41.01 | 44.32 | — | — |
| Redis 热读 | 1 | 400 | 2539.00 | 2.92 | 4.61 | 6.77 | 400 / 0 | 0 |
| Redis 热读 | 2 | 400 | 2862.01 | 2.65 | 3.91 | 4.34 | 400 / 0 | 0 |
| Redis 热读 | 3 | 400 | 2816.43 | 2.62 | 4.15 | 5.09 | 400 / 0 | 0 |
| Redis 热读 | 汇总 | 1200 | 2731.44 | 2.72 | 4.28 | 5.36 | 1200 / 0 | 0 |
| Redis 冷读 | 1 | 8 | 245.66 | 32.30 | 32.54 | 32.54 | 0 / 8 | 1 |
| Redis 冷读 | 2 | 8 | 245.02 | 32.51 | 32.55 | 32.55 | 0 / 8 | 1 |
| Redis 冷读 | 3 | 8 | 252.77 | 31.48 | 31.61 | 31.61 | 0 / 8 | 1 |

热读汇总 P95 从 41.006028 ms 降至 4.283961 ms，以 MySQL 为基准下降 **89.55%**。所有轮次的总人数、排序、分页及逐题结果均与 MySQL 参考结果一致。

## 实验 B：Outbox 更新可见延迟

使用独立 MySQL 和 Redis 实例。每轮使用独立 MySQL schema 和 Redis namespace。

```bash
CONTEST_TEST_MYSQL_DSN='...@tcp(127.0.0.1:23306)/oj_contest?parseTime=true' \
CONTEST_TEST_REDIS_ADDR='127.0.0.1:26379' \
  go test -count=1 -v ./services/contest/internal/data \
  -run '^TestLeaderboardFreshness(Profile|ReplayAndOrdering)$' | tee leaderboard-freshness.log
```

- **负载。** 每轮预建 1000 人、10 题的 Redis 榜单。4 个并发写入者每 200 ms 提交一批成绩，共 96 个用户各新增一次 AC，目标写入速率 20 条/秒。更新后用户进入前 96 名，读取端每 20 ms 轮询前 5 页，每页 20 条。
- **投递。** 使用真实成绩投影事务、MySQL Outbox、`biz.CacheRelay` 和 Redis Lua。测试驱动沿用服务的轮询策略，每轮最多领取 32 条，随后等待 1 秒。正常和 relay 延迟启动 2 秒的积压场景各执行 3 轮。
- **计时。** 起点为成绩事务内的 Outbox `created_at`，终点为 Redis 榜单读首次返回该用户第 10 题 AC 且解题数变为 5 的时刻。MySQL 与 Go 的时间差用往返时间最短的 SQL 采样校正。首次读到的时刻含探测等待和读取耗时，日志记录同页实际最大探测间隔。若 Redis 因新鲜度校验拒读，探针记录该次拒读，重新校验活动代次后继续等待可见结果。统计采用最近秩法，每个场景合并三轮的 288 个延迟样本。
- **积压。** 每 50 ms 采样 pending 数量和最老 pending 年龄，表中报告采样峰值。写入速率按负载启动至最后一次写入返回计算，确认速率按负载启动至首次观察到全部 applied 计算。排空耗时是最后一次写入返回至首次观察到全部 applied 的时间，分辨率为队列采样间隔及查询耗时。
- **一致性。** 每轮要求 96 个样本均有可见结果、96 条 Outbox 均为 applied，并在结束后将全部 50 页的排名、罚时和各题结果与 MySQL 逐项比较。另用一场独立比赛让 v3 作废结果先于 v2 生效，再模拟 v3 写后确认失败、relay 重启重放 v3 和迟到的 v2。验收 Redis 始终保留 v3，重复进入成绩事务的事件也只产生原有两条 Outbox 记录。

### 2026-12-03 实测

测试代码提交 `1a66833`。Linux amd64（WSL2），Ryzen 7 8845H，16 逻辑 CPU，约 7.4 GiB 内存，Go 1.26.0，Docker Desktop Engine 29.7.2，MySQL 8.4.11 / Redis 7.4.11。两实例使用项目 Compose 配置，容器未单独设置 CPU 或内存上限。计时范围从 Contest 的 Outbox 产出到 Redis 榜单读取，判题执行、RabbitMQ、Gateway 和浏览器刷新在计时范围之外。

| 场景 | 轮次 | 样本 | P50 (ms) | P95 (ms) | P99 (ms) | 写入/秒 | 确认/秒 | 峰值 pending | 最老 pending (s) | 排空 (s) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 正常 | 1 | 96 | 626.66 | 1041.87 | 1073.09 | 20.75 | 18.28 | 21 | 1.038 | 0.625 |
| 正常 | 2 | 96 | 568.04 | 1003.68 | 1043.20 | 20.75 | 18.42 | 21 | 1.031 | 0.586 |
| 正常 | 3 | 96 | 600.51 | 1003.00 | 1040.06 | 20.76 | 15.35 | 21 | 1.029 | 1.629 |
| 正常 | 汇总 | 288 | 606.03 | **1021.64** | 1055.50 | — | — | — | — | — |
| 积压 | 1 | 96 | 1272.22 | 1882.55 | 2040.17 | 20.75 | 18.42 | 41 | 2.028 | 0.584 |
| 积压 | 2 | 96 | 1287.79 | 1882.45 | 2044.90 | 20.76 | 18.42 | 41 | 2.034 | 0.589 |
| 积压 | 3 | 96 | 977.24 | 1864.75 | 2046.39 | 20.76 | 18.42 | 41 | 2.033 | 0.588 |
| 积压 | 汇总 | 288 | 1171.19 | **1882.45** | 2044.90 | — | — | — | — | — |

六轮记录到的同页最大探测间隔为 27.91 ms，时钟采样最大半往返时间为 0.23 ms。六轮均无 relay 错误或 Redis 拒读，576 条更新全部可见，pending 和 dead 均归零，逐页比较通过。独立重放场景验证了 1 次成绩事件重复、1 次 v3 Outbox 重放和 1 次 v2 晚到，Redis 保留 v3，两个 Outbox 均完成确认。

## 实验 C：缓存故障降级与代次重建

使用独立 Docker MySQL 和 Redis。Redis 断连场景会终止并重启专用容器，关闭持久化以模拟空缓存恢复。在线丢键场景只删除当前比赛在随机测试 namespace 下的键。

```bash
MYSQL_PORT=23306 docker compose -p leaderboard-c -f deploy/compose/compose.yaml up -d --wait mysql
docker run -d --name leaderboard-c-redis --label oj.experiment=leaderboard-c \
  -p 127.0.0.1:26379:6379 redis:7.4-alpine \
  redis-server --save '' --appendonly no

set -o pipefail
benchmark_password=$(docker compose -p leaderboard-c -f deploy/compose/compose.yaml \
  exec -T mysql printenv MYSQL_ROOT_PASSWORD)
CONTEST_TEST_MYSQL_DSN="root:${benchmark_password}@tcp(127.0.0.1:23306)/oj_contest?parseTime=true" \
CONTEST_TEST_REDIS_ADDR=127.0.0.1:26379 \
CONTEST_TEST_REDIS_FAULT_CONTAINER=leaderboard-c-redis \
  go test -count=1 -v ./services/contest/internal/data \
  -run '^TestLeaderboardRecoveryProfile$' | tee leaderboard-recovery-profile.log

docker rm -fv leaderboard-c-redis
docker compose -p leaderboard-c -f deploy/compose/compose.yaml down --volumes
```

- **负载。** 每种故障各 3 轮，每轮建立 1000 人、10 题的榜单。每 100 ms 并发发起 8 次首页请求，每页 20 人。故障确认后，每轮通过真实成绩投影事务写入 8 条 AC 和对应 Outbox，写入间隔 60 ms。榜单读写经过 Contest Repository。
- **SQL 合并。** 请求窗口从故障确认开始，断连场景截止 Redis 首次 PING 成功，在线丢键场景截止维护完成代次重建。统计完整落在窗口内的全部波次。以每次请求执行一次 MySQL 全页查询为基准，差额来自 Singleflight 和 250 ms 内 SQL 页复用。首个有实际回源的全未命中波次单列，回源数采用紧贴 SQL 入口的 `sql_fallbacks` 增量。每次全页回源查询执行 22 条 SELECT，事务控制语句另计。
- **恢复计时。** 起点为发起故障注入，断连场景确认 PING 失败后固定等待 2 秒再重启。首次 PING 成功记为 Redis 可连接。在线丢键场景以删键后的 PING 确认 Redis 仍在线。维护沿用 1 秒周期及 Repository 的 5 秒冷却，不清除冷却状态。重建耗时来自服务的重建指标，起点由维护完成时间减重建耗时估计。
- **恢复判定。** 确认新代次已发布、全榜 50 页逐条与故障写入后的 MySQL 对照一致，且 Repository 至少已完成一轮 8 路全 Redis 命中。恢复耗时包含全榜校验和观察到命中的时间。恢复后继续用真实 relay 对账，确认 Outbox 无 pending/dead。故障期间还校验 SQL 页复用过期后的回源内容，以确认新成绩已可读。
- **适用范围。** 本实验覆盖 Repository、本机 Docker 及其调度开销。HTTP、Gateway、判题执行、多实例部署和带持久化的 Redis 重启在测量范围之外。

### 2026-12-04 实测

测试代码提交 `a0775dc`。Linux amd64（WSL2），Ryzen 7 8845H，16 逻辑 CPU，约 7.4 GiB 内存，Go 1.26.0，Docker Desktop Engine 29.7.2，MySQL 8.4.11、Redis 7.4.11。容器未设单独的 CPU 或内存上限。实测 MySQL 映射端口为 3306，Redis 为 26379。原始输出见 [实验 C 日志](reports/contest-leaderboard-2026-12-04/experiment-c.log)。

| 场景 | 轮次 | 成功/请求 | 错误 | 请求 P95 (ms) | 实际 SQL 回源 | 首波回源/请求 | 窗口回源减少 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Redis 断连并空实例重启 | 1 | 208/208 | 0 | 35.17 | 9 | 1/8 | 95.67% |
| Redis 断连并空实例重启 | 2 | 200/200 | 0 | 32.28 | 9 | 1/8 | 95.50% |
| Redis 断连并空实例重启 | 3 | 208/208 | 0 | 36.78 | 9 | 1/8 | 95.67% |
| 在线丢失榜单键 | 1 | 128/128 | 0 | 53.05 | 16 | 1/8 | 87.50% |
| 在线丢失榜单键 | 2 | 128/128 | 0 | 53.13 | 16 | 1/8 | 87.50% |
| 在线丢失榜单键 | 3 | 128/128 | 0 | 51.17 | 16 | 1/8 | 87.50% |

每轮请求 P95 按最近秩法计算。断连场景合计 616 次请求，执行 27 次全页 SQL 查询，降幅 95.62%。在线丢键合计 384 次请求，执行 48 次全页 SQL 查询，降幅 87.50%。六轮首个全未命中的回源波次均将 8 个请求合并为 1 次全页 SQL 查询。

| 场景 | 轮次 | 故障确认 (s) | Redis 可连 (s) | 重建开始 (s) | 重建耗时 (s) | 全榜恢复 (s) | PING 至全榜恢复 (s) | 写入后 pending / 重试总次数 | 排空时刻 (s) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Redis 断连并空实例重启 | 1 | 1.553 | 4.100 | 5.560 | 0.683 | 6.397 | 2.298 | 8 / 16 | 6.399 |
| Redis 断连并空实例重启 | 2 | 1.525 | 4.068 | 5.530 | 0.605 | 6.299 | 2.231 | 8 / 8 | 6.752 |
| Redis 断连并空实例重启 | 3 | 1.552 | 4.104 | 5.560 | 0.690 | 6.399 | 2.295 | 8 / 16 | 6.400 |
| 在线丢失榜单键 | 1 | 0.001 | 0.001 | 1.008 | 0.694 | 1.797 | 1.795 | 8 / 0 | 1.798 |
| 在线丢失榜单键 | 2 | 0.002 | 0.002 | 1.008 | 0.687 | 1.796 | 1.794 | 8 / 0 | 1.798 |
| 在线丢失榜单键 | 3 | 0.002 | 0.002 | 1.006 | 0.649 | 1.797 | 1.795 | 8 / 0 | 1.798 |

各时刻以故障注入开始为零点。六轮共 48 条成绩写入成功，每轮重建 1 次且无失败。故障期 600 个回源结果与写入后的 MySQL 首页一致，恢复后 6 份全榜均通过 50 页逐项对比，最终 pending 和 dead 均为 0。以断连场景最慢一轮作为本地恢复指标，榜单在 **6.4 秒内**恢复，其中 Redis 首次可连至全榜恢复最长 **2.30 秒**。
