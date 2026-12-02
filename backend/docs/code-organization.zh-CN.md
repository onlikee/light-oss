# 后端代码组织约定

后端保持单体部署和单 Go module，不为拆文件而引入额外 package。运行时依赖方向固定为：

```text
handler -> service -> repository -> MySQL
                   -> BlobStore  -> filesystem
```

同一领域内共享事务辅助函数时，优先在原 package 中按职责拆文件。只有形成可独立复用、依赖方向清晰的能力时，才新增子 package。

## Handler

- `router.go`：构造 Gin、全局中间件和限流器，不承载业务 handler。
- `routes.go`：集中注册路由，并按 Bucket、Explorer、Object、Recycle、Site、System 分组。
- `bucket_object.go`、`explorer.go`、`recycle_bin.go`、`site*.go`、`system.go`：分别负责请求解析、响应映射和调用 service。
- handler 不直接拼业务 SQL，也不拥有跨仓储事务。

## Service

- `object_service.go`：对象上传、读取、列表、删除和可见性等主用例。
- `object_service_helpers.go`：对象游标、Content-Type 规范化、回收站模型映射等共享辅助逻辑。
- `explorer.go`、`explorer_folder.go`、`explorer_cursor.go`、`explorer_path.go`：分别负责 Explorer 列表、文件夹命令、游标排序和路径规则。
- `recycle_bin_service.go`、`recycle_bin_actions.go`、`recycle_bin_grouping.go`：分别负责批量用例编排、单项恢复/永久删除和逻辑目录分组。
- `blob_lifecycle_service.go`、`blob_batch_lifecycle.go`、`blob_publish_lifecycle.go`、`blob_abort_lifecycle.go`：分别负责单 Blob staging、批量 staging、元数据发布和失败补偿。

一次发布把新 Blob 激活、业务元数据写入和旧引用释放放进同一事务。业务回调只使用传入的 `PublishMetadata` 仓储视图。提交结果不明确时，持久化层在新事务中检查台账；回调不重放。物理文件的暂存、传输和清理各有独立的生命周期。

对象读取返回相同版本的元数据和已打开的句柄。首次打开遇到路径消失时，在读事务内重新选取当前版本并打开，再释放事务。调用方负责关闭成功返回的句柄。ZIP 通过一次有界查询选定整个清单，预留进程容量，再打开所有入选文件。此时遇到已回收的旧版本会在成功响应前返回 409。成功返回的归档持有可跨 unlink 读取的句柄，传输期间无需数据库连接或事务。每个文件读完即关闭；放弃归档或请求失败时关闭剩余句柄并归还容量。

## Repository

- `object_repository.go`：仓储类型、事务入口和创建/覆盖写入。
- `object_query_repository.go`、`object_command_repository.go`：对象查询与删除/更新命令。
- `storage_blob_repository.go`：Blob 仓储入口、advisory lock、staging 创建和基础查询。
- `storage_blob_ledger_repository.go`、`storage_blob_release_repository.go`：配额预留/激活与引用释放。
- `storage_blob_reconciliation_repository.go`、`storage_blob_audit_repository.go`：恢复状态迁移与全量台账一致性校验。
- `storage_cleanup_job_repository.go`：清理任务的入队、租约、失败重试和完成。

对象存在冲突、外键约束和记录缺失通过稳定的仓储错误向上传递，调用方用 `errors.Is` 判断。`blob_publish.go` 负责发布事务和提交结果确认。目录、回收站等其他多仓储事务仍在服务层编排。

## 扩展存储与对账

新存储实现按不透明键报告内容的存在状态和字节数，通过 `VisitManaged` 分页枚举键和大小。访问错误需与缺失区分，列举遇到取消或回调失败应立即停止。对账先核对活动对象，再登记孤儿，最后在同一数据库快照中核对引用、清理任务和配额。数据库聚合会随数据规模消耗资源；应用按页消费库存，不保留全库清单。

## 测试文件

路由测试按 `security_health`、`object`、`object_batch`、`explorer`、`bucket_folder`、`recycle_bin`、`site`、`storage_quota` 等能力拆分。共享的 Router、SQLite、Blob 生命周期和 HTTP 构造辅助函数集中在 `router_test_support_test.go`，避免每个测试文件重复搭建环境。

新增功能时应落入已有领域文件；当单文件同时出现两个独立变化原因，或超过约 400 行且能形成清晰职责边界时，再按上述方式拆分。
