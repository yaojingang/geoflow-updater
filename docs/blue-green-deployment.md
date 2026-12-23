# 蓝绿部署与签名升级计划

updater 是宿主机部署执行器，统一管理安装、预检、迁移、切流和恢复。先按现有 README 中的信任引导步骤安装签名 updater 包；以下命令由主机管理员执行。

```sh
# 全新空目录安装
geoflow-updater install --instance primary --root /opt/geoflow --url https://geo.example

# 查看计划，记录 JSON 中的 plan_sha256
geoflow-updater update --instance primary --dry-run --json

# 在线计划执行；维护计划显式追加 --allow-maintenance
geoflow-updater update --instance primary --plan-sha256 <plan_sha256>

# 查看实例状态
geoflow-updater doctor --instance primary --json

# 应用回切保留当前数据库
geoflow-updater switch-back --instance primary

# 指定完整恢复点的数据恢复
geoflow-updater rollback --instance primary --recovery-point <point_id>

# 恢复后站点仍为只读时：先预览，再按摘要确认
geoflow-updater reopen --instance primary --dry-run
geoflow-updater reopen --instance primary --plan-sha256 <plan_sha256>
```

Updater `0.6.0` 配套 GEOFlow `3.3.1`，发布序列为 `5`。已受管的 3.2.1 站点先安装 Updater 0.6.0，再确认维护计划，步骤见[受管站点升级到 3.3.1](upgrade-3.3.1.md)。未受管站点先按 [3.3.1 升级说明](https://github.com/yaojingang/GEOFlow/blob/main/docs/deployment/GEOFLOW_V3_3_1_UPGRADE.md)维护升级至当前签名发布匹配的 Core 版本，再运行 `enroll --instance-id primary --instance-root /opt/geoflow`。

初次从单套布局转换为蓝绿需要维护窗口；同序列转换只接受新接管时记录的完整相同签名发布身份。首次安装生成的管理员凭据仅写入站点 `install-credentials.txt`；相同安装参数可在中断后重试，保留原密钥与已有数据。

稳定的 PostgreSQL、Redis 与入口由 infra Compose 管理，blue/green 拥有各自的 web、PHP、Reverb、AI 工作台运行时、全部队列和调度器。AI 工作台运行时与 web、PHP 一起在切流前启动，排空时最先停止；它只接入本槽位的应用网络，不接触数据库网络和站点文件。槽位间共享业务存储与会话身份，编译视图和应用网络分别隔离。旧请求、队列和调度子进程通过优雅排空交接；排空未完成时保留旧槽位并报告恢复待处理。

应用升级、首次初始化、队列及调度进程以 UID 33 读写共享存储。部署器为新目录设置明确权限，运行进程关闭重复权限扫描和自动缓存优化；每个槽位的视图缓存由切流前的升级步骤预热。生产入口优先使用已注入的 APP_KEY，容器继续只读挂载受保护的 `.env.prod`。

在线更新要求签名计划声明允许来源与数据库、队列、缓存、存储兼容性。默认计划为 maintenance。在线失败执行应用切回并保留新写入；开放流量后需要恢复数据时，通过单独的数据恢复操作处理。在线数据库快照仅覆盖 PostgreSQL，完整恢复点在维护停写阶段创建。

恢复服务之前，updater 先持久记录可能重新接受业务写入的边界。恢复服务或验收失败后，有新版明确边界记录的操作会自动重试服务恢复和验收；再次覆盖数据需要发起新的 `rollback --recovery-point` 操作。旧操作即使已有 resume/verify 记录，也可能曾再次回灌并中途崩溃，实例保留 `recovery_required`，由主机管理员核对数据及恢复点后启动明确恢复。此规则同时覆盖手工恢复、维护升级的失败恢复和蓝绿源版本恢复。在线应用切回继续保留当前数据。

数据恢复完成后，如果能证明恢复点之后站点没有运行过，updater 自动恢复正常运行；否则站点保持只读，由主机管理员预览并确认后恢复，见[恢复后的站点怎样重新开放](reopen-after-restore.md)。

宿主机预检最多 25 分钟；管理后台通过实例 token、分操作授权码和预检摘要调用受限 socket API。网站的应用回切与数据恢复使用不同授权范围。

发布采用 schema 3 并签名 `releases/<version>/upgrade-plan.json`。维护计划要求协议 3，在线计划要求协议 4。候选工作流校验 GEOFlow 的迁移文件清单；`planned-acceptance.yml` 在两种原生架构执行容器检查及完整安装、升级恢复和在线机制演练，覆盖数据库还原、中断恢复、登录、任务交接和 Reverb 行为。每个正式候选需要自己的完整验收及发布审批，见[主机验收说明](planned-host-acceptance.md)。上线前根据新旧应用并存峰值核实主机容量。
