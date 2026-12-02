# Blob 台账、对账与迁移操作手册

## 部署边界

- `APP_STORAGE_MODE=local` 与 `APP_RATE_LIMIT_BACKEND=local` 都是默认值；任一配置仍为 `local` 时，生产部署必须保持后端 `replicas: 1`。
- `APP_STORAGE_MODE=shared-filesystem` 已覆盖同一 MySQL 与共享根目录下的双实例交叉读写及故障接管测试；MySQL 共享 limiter 也已通过双 Router 并发验收。横向扩容必须同时设置 `APP_RATE_LIMIT_BACKEND=mysql`，并在目标共享卷上复验。
- `storage_blobs`、`system_storage_quotas.used_bytes/reserved_bytes` 和 `storage_cleanup_jobs` 是配额与 Blob 生命周期的事实来源，不要在服务运行时人工重置计数。

### 数据库版本与升级

对象键使用的 `utf8mb4_0900_bin` 排序规则需要 MySQL 8.0.17 或更高的 8.x 版本。升级前停止所有后端实例，成对备份 MySQL 和 Blob 卷。在已有数据库中执行以下只读查询，核对迁移版本和基线来源。

```sql
SELECT version, dirty FROM schema_migrations;
SELECT table_name FROM information_schema.tables
WHERE table_schema = DATABASE() AND table_name = 'storage_blobs';
```

| 数据库状态 | 升级路径 |
|---|---|
| 全新空库 | 启动后依次应用 `000001_init`、v13 和 v14，创建运行时表和配额、限流单例，完成卷身份绑定与对账。 |
| 合并基线 v1，状态 clean | 该基线已包含 `storage_blobs`。启动后应用 v13 和 v14，保留既有对象及其键名。 |
| v13，状态 clean | 启动后应用 v14，为 `storage_blobs.staging_path` 添加索引。回退到 v13 只删除该索引。 |
| 历史迁移链 v1（无 `storage_blobs`）或 v2 至 v12 | 这条迁移链早于合并基线。保留原版本，先在独立环境将历史数据迁移到当前结构，核对对象数、回收站、Blob 引用与配额后再切换服务。手工修改版本号会跳过必要的结构变化。 |
| dirty | 按本文“Dirty migration”一节核对并修复实际结构，再启动服务。 |

v13 使用二进制排序规则比较对象键。例如，`Docs/Résumé.txt` 和 `docs/resume.txt` 可以在同一桶内共存。降级到 v1 会恢复 `objects` 表的默认排序规则。两条键在该规则下重名时，MySQL 会拒绝 DDL 并保留数据，而迁移工具会留下 dirty 标记。计划降级时，在备份副本上指定目标版本 v1，全量 down 还会执行 v1 的删表脚本。副本出现键冲突时，先在仍处于 clean v13 或 v14 的原库处理重名键，重新备份并验证，再降级。如果实际降级已进入 dirty 状态，先按本文“Dirty migration”流程恢复。

### 静态站点路径与 v13

从合并版 v1 启动本版后端时，服务在执行 v13 前，按 `objects.object_key` 的原排序规则核对每个站点的根目录、首页和已配置的错误页。唯一匹配的路径会改成对象的实际拼写；找不到的文档保留其配置，便于日后上传。多个文件的旧目录别名若对应不同的实际前缀，服务会报告站点 ID 和冲突路径，回滚本次所有站点修改并保留 clean v1。先在备份副本上确定该站点应发布哪些成员，统一相关对象的目录拼写或重新组织站点，再升级。

以下命令在 `backend` 目录执行。`check` 输出计划，`apply` 在一个事务内更新配置，两者均不启动 HTTP 服务、不升级数据库。检查和执行时应停止写入站点与对象的实例。

```sh
go run ./cmd/server -repair-site-paths=check
go run ./cmd/server -repair-site-paths=apply
```

已升级到 v13 或 v14 的库按精确对象键运行，正常启动会保留其站点绑定。如果曾直接执行迁移 SQL，或在此修复之前升级过，请先运行 `check`，确认列出的旧别名确实应修复后再运行 `apply`。此模式按 `objects` 表的默认排序规则推断合并版 v1 的旧比较方式，精确匹配优先，存在多个旧别名候选或首页与错误页要求不同的根目录时会中止。对于人为修改过原表默认排序规则的部署，请对照备份核实。任意外部网址、页面中的链接和客户端持有的旧别名不会被这些命令改写。

### 共享文件卷契约

启用共享模式时设置：

```env
APP_STORAGE_MODE=shared-filesystem
APP_STORAGE_ROOT=/data/storage
```

- `APP_STORAGE_ROOT` 必须在启动前挂载；共享模式不会自动创建缺失目录，以免挂载失败后误写节点本地磁盘。
- 所有实例必须看到完全相同的 `objects/` 与 `staging/` 命名空间，并具备读、写、创建目录、原子 rename 和删除权限。
- 卷必须提供 RWX、跨实例一致可见，以及同一文件系统内原子 rename；`staging/` 与 `objects/` 不得跨文件系统或通过异步同步工具拼接。
- 共享卷须支持打开的版本在另一节点删除路径后仍可读取。在节点 A 下载多文件 ZIP，收到首批数据后暂停客户端读取；在节点 B 覆盖一个尚未传输的成员、永久删除另一个并运行清理。恢复下载后校验 ZIP 中两个成员都保留原字节。
- 根目录 `.storage-id` 是卷的持久身份哨兵，并与 MySQL `system_storage_quotas.storage_id` 绑定；不要删除、复制或手工修改。连接同一数据库但误挂另一空目录的实例会在启动时失败。
- readiness 会在当前实例执行“写入并同步 -> rename -> 读取校验 -> 删除”探针，但不能单独证明跨节点一致性。上线前必须从实例 A 上传、实例 B 读取和覆盖、再由实例 A 读取，并验证 cleanup lease 到期后可由另一实例接管。
- Docker 本地 named volume、节点本地 `hostPath` 或最终一致的文件同步目录不构成多实例共享卷；默认 Compose 因此继续固定 `replicas: 1`。

Linux 在最后一个打开的句柄关闭后才释放已 unlink 文件占用的数据块。对象配额在持久删除名称后结算；一个慢速 ZIP 可能暂时保留多个已删除文件的数据块。按本机并发预算和对象大小留出磁盘余量，并监测文件系统可用空间。服务为每次 ZIP 响应写入设置 60 秒的套接字期限，写完即清除。客户端停读导致写入超时后，服务结束这次传输并释放归档容量。客户端取消下载时，服务立即关闭已经打开的文件句柄。如果共享卷上的系统调用暂时无法中断，本次请求占用的归档名额会在该调用返回、清单释放后归还。

**写入持久性。** 本地卷和共享卷均应先持久化存储根目录。上传时服务先同步暂存文件。在 Unix 上，重命名后还会同步最终文件的父目录及其到存储根目录的各级目录，并同步暂存文件所在目录。同步出错会中止发布。Windows 使用同卷的 `MoveFileEx(MOVEFILE_WRITE_THROUGH)`。实际断电恢复能力取决于卷、共享文件服务器和设备是否兑现同步请求，验收时应在目标存储上核对已确认上传的对象能否在故障接管后读取。

**首次初始化。** 服务先同步含完整 UUID 的临时文件，再原子发布 `.storage-id`。Linux 使用禁止覆盖的 rename，卷或内核缺少该操作时改用硬链接。其他 Unix 系统使用硬链接，Windows 使用禁止覆盖的写穿移动。共享卷需支持相应操作，且各节点应立即读到同一 UUID。

**旧版卷身份损坏。** 若启动报 `storage identity is invalid`，服务会保留原文件并退出。停掉使用该卷的所有实例，保留损坏文件副本，并核对挂载卷的设备或卷标识。从该卷对应的备份恢复原 `.storage-id`，与 `SELECT storage_id FROM system_storage_quotas WHERE id = 1` 的既有绑定核对后，按下文流程执行全量对账。无法确认卷身份时应先核实数据库和卷的备份配对关系，避免把错误的卷绑定到已有对象元数据。

### 共享限流契约

启用多实例共享限流前，先确保 `000001_init` 已成功应用，然后让所有副本使用同一 MySQL 与完全一致的限流预算：

```env
APP_RATE_LIMIT_BACKEND=mysql
APP_RATE_LIMIT_CACHE_TTL_SECONDS=600
```

- `local` 后端使用进程内 TTL + LRU 有界缓存；`mysql` 后端通过 `rate_limit_capacity` 单例行在事务内维护全局条目数。两种模式都受 `APP_RATE_LIMIT_CACHE_MAX_ENTRIES` 硬上限约束，所有副本必须使用相同配置。
- `mysql` 后端按 `global-ip`、`public`、`management`、`upload`、`sign`、`health` 六个稳定命名空间保存 token bucket，并对组合 key 做 SHA-256，不把客户端 IP 或身份 scope 原文写入数据库。
- 每次令牌判定使用数据库 UTC 时钟和单行原子 upsert；不同实例争用同一行，因此新增副本不会新增 burst。数据库写入、读取或提交结果失败时请求返回 `503 / rate_limit_unavailable`，不会 fail open。
- `APP_RATE_LIMIT_CACHE_TTL_SECONDS` 是共享桶的空闲过期时间；进程会分批清理到期行并原子释放容量。容量已满且没有过期行时，新 key 返回 429，不创建无界状态，也不驱逐已有活跃桶。可用以下只读 SQL 检查规模和过期积压：

```sql
SELECT COUNT(*) AS rate_limit_buckets FROM rate_limit_buckets;
SELECT COUNT(*) AS expired_rate_limit_buckets
FROM rate_limit_buckets
WHERE expires_at <= UTC_TIMESTAMP(6);
SELECT entry_count, expired_evictions, capacity_rejections
FROM rate_limit_capacity
WHERE id = 1;
```

- `GET /api/v1/system/metrics` 的每类 limiter 指标包含 `backend`、`entries`、`max_entries`、`expired_evictions`、`capacity_rejections`、`rejected_requests` 和 `store_errors`；MySQL 模式从共享容量行读取全局计数。

## 启动和对账

应用启动会先执行带 MySQL advisory lock 的 migration，并创建或读取根目录 `.storage-id`，再与数据库中的持久身份做只写一次的原子绑定。`reconciled_at` 为空的首次新版本启动会在独立的存储对账 advisory lock 保护下扫描当前受管的 `objects/` 与 `staging/` 命名空间；readiness 探针文件会被显式排除。已存在完成标记时，常规启动先校验当前挂载卷身份，再跳过全量文件扫描，避免新副本启动期间把其他副本同时置为 unready。显式对账仍会清空 marker，并由该锁覆盖物理扫描和最终校验：

对账按目录分批读取。待扫描的目录超过 128 个时，服务在操作系统临时目录（Unix 使用 `TMPDIR` 或 `/tmp`）暂存多出的路径。扫描很宽的目录树时应保证临时目录可写且有可用空间。

从仍写入 `tmp/` 的旧版本升级时，应先停止旧实例，人工检查并备份或清理该目录。新版本不再把 `tmp/` 视为受管命名空间，数据库迁移也不会修改物理存储。

- 未被台账引用的受管文件登记为 `orphaned` 并计入 `used_bytes`；
- active 台账缺少物理文件时启动失败；
- orphan 只登记和告警，不自动删除；
- 对账成功后写入 `system_storage_quotas.reconciled_at`，readiness 才会通过。

只执行 migration 与强制全量对账、不启动 HTTP 服务。该命令运行期间共享 marker 会暂时为空，因此先摘流量并停止所有服务实例：

```powershell
cd backend
go run ./cmd/server -reconcile-storage-only
```

查看清理积压和 staging 状态：

```sql
SELECT COUNT(*) AS cleanup_backlog FROM storage_cleanup_jobs;
SELECT id, storage_path, size, staging_lease_expires_at, created_at
FROM storage_blobs
WHERE status = 'staging'
ORDER BY staging_lease_expires_at, created_at;
SELECT id, storage_path, size, created_at
FROM storage_blobs
WHERE status = 'orphaned'
ORDER BY created_at;
```

不要直接删除 orphan 文件或台账行。确认其不再需要后，停止后端写流量，并按 Blob ID 将单个 orphan 原子转为 `pending_delete`、写入持久化清理任务：

```powershell
cd backend
go run ./cmd/server -enqueue-orphan-cleanup-id '<storage_blobs.id>'
```

该命令只接受 `orphaned`（或已经进入 `pending_delete` 的同一任务）且引用数为 0 的 Blob，入队后退出，不直接删除文件。随后正常启动后端，由具备 lease、退避和幂等删除语义的 cleanup worker 执行物理回收；可通过 metrics 或 `storage_cleanup_jobs` 确认完成情况。

## 回收站删除组

- 每次删除一个顶层文件或目录都会生成独立 `delete_group_id`；目录 marker 与该次删除包含的后代共享同一组，单次批量选择中的多个顶层项仍保持不同组。
- 回收站列表、目录恢复和永久删除都以 `delete_group_id` 为精确边界。即使两个重叠前缀在同一时间删除，也不会把另一操作的条目误恢复或误删。
- 不要手工复用、清空或改写 `delete_group_id`。排障时先按组查询：

```sql
SELECT delete_group_id, bucket_name, object_key, deleted_at
FROM recycle_bin_objects
WHERE delete_group_id = '<group-id>'
ORDER BY id;
```

## 故障恢复

- 请求失败时会同步补偿 staging；补偿失败会写入持久化 cleanup job。
- staging 创建时即在同一数据库事务内写入初始 lease；单上传使用一个 heartbeat，批量上传共享一个 heartbeat，并持续覆盖 Stage 到 Publish 的完整窗口。续租和过期判断都使用数据库 UTC 时钟。
- cleanup 与对账只会接管 lease 已到期的 staging；正在慢速上传的另一实例即使运行时间超过 TTL，也会因 heartbeat 续租而受到保护。进程中断后 heartbeat 停止，staging 才会在 `APP_STORAGE_STAGING_TTL_SECONDS` 到期后进入清理队列。
- worker 以数据库时间为 lease 时钟抢占任务；lease 到期后其他实例可以接管，节点墙钟偏差不会提前窃取或延后接管。
- 每次抢占使用唯一 fencing token；物理删除超过一个 lease 周期时会定期续租，旧 worker 不能完成已被新 owner 接管的任务。
- 物理删除幂等；只有物理删除成功后，worker 才扣减 `used_bytes` 或 `reserved_bytes` 并删除台账。
- 如果 MySQL `COMMIT` 响应丢失，应用使用带行锁的当前读等待原事务定局。只有全部 Blob 仍是 `staging` 时才会在同一确认事务中封存并入队；超时、缺行、混合状态或已激活状态都保留物理文件，不做盲目补偿。
- `DB_CONNECT_TIMEOUT_SECONDS` / `DB_READ_TIMEOUT_SECONDS` / `DB_WRITE_TIMEOUT_SECONDS` 为连接、读响应和写请求设置有界网络等待；生产环境调整时要同时考虑大表 migration 的最长执行时间。
- `GET /api/v1/system/metrics` 可查看 cleanup backlog、失败数、reservation 失败和连接池等待。

## Migration 验证

对符合上述版本要求的临时 MySQL 实例执行 `up -> down -> up`，不要在包含业务数据的数据库上运行 down 测试：

```powershell
cd backend
$env:MYSQL_TEST_DSN = 'root:test-password@tcp(127.0.0.1:3306)/mysql?charset=utf8mb4&parseTime=true&loc=UTC&multiStatements=true'
go test ./integration -run '^TestMySQL(MigrationsUpDownUp|ObjectKeyMigrationPreservesExistingData)$' -count=1
go test ./integration -run '^TestMySQL(ConcurrentMigrationStartupUsesLock|ServerMigrationLineage)$' -count=1
go test ./integration -run '^TestMySQLAtomicQuotaReservationAcrossInstances$' -count=1
go test ./integration -run '^TestMySQLSharedRateLimitDoesNotScaleWithRouterCount$' -count=1
go test ./integration -run '^TestMySQLSharedRateLimitHasGlobalCapacityAndExpiry$' -count=1
go test ./integration -run '^TestMySQLSharedFilesystemCrossInstanceLifecycleAndTakeover$' -count=1
go test ./integration -run '^TestMySQLStorageIdentityRejectsDifferentSharedRoot$' -count=1
go test ./integration -run '^TestMySQLStagingHeartbeatPreventsCrossInstanceCleanup$' -count=1
```

测试会创建带 `light_oss_test_` 前缀的隔离数据库，并在结束时删除；DSN 用户必须具有创建和删除测试数据库的权限。

## Dirty migration

服务检测到 dirty migration 时会输出失败版本并立即退出，不会调用 `Force`。恢复步骤：

1. 停止所有后端实例并备份数据库与 Blob 根目录。
2. 检查 `schema_migrations` 的版本和 dirty 标记，对照对应的 `migrations/*.up.sql` 确认已执行到哪一条语句。
3. 人工完成或回滚失败 DDL，并核对对象、回收站、Blob 台账和配额计数。
4. 只有确认 schema 与目标版本完全一致后，才人工修复 migration 状态并重新启动一个实例。
5. readiness、对账和清理积压均正常后再恢复流量。

## 回滚到旧写路径前

回滚 SQL 只能人工执行。旧版本不理解 Blob reservation，回滚二进制前必须确认：

```sql
SELECT COUNT(*) FROM storage_blobs WHERE status = 'staging';
SELECT COUNT(*) FROM storage_cleanup_jobs;
SELECT reserved_bytes FROM system_storage_quotas WHERE id = 1;
```

三项必须均为 `0`，并应先备份数据库与物理存储。否则继续运行新版本完成恢复，不能直接降级。
