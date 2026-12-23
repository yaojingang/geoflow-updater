# 受管站点升级到 GEOFlow 3.3.1

简体中文 | [English](upgrade-3.3.1_en.md)

适用于已由 GEOFlow Updater 管理的站点。配套版本为 Core `3.3.1`、Updater `0.6.0`、发布序列 `5`。从 3.2.1（序列 `4`）升级执行 11 项新增迁移，需要维护窗口。未受管站点先看 [Core 3.3.1 升级说明](https://github.com/yaojingang/GEOFlow/blob/main/docs/deployment/GEOFLOW_V3_3_1_UPGRADE.md)。

## 新增的服务

| 服务 | 作用 | 默认状态 |
|---|---|---|
| `generation-queue` | 生成文章、标题和选题 | 运行 2 个容器，每个内存上限 384 MB。用 `GEOFLOW_TASK_GENERATION_CONCURRENCY` 调整数量，最小为 1 |
| `ai-quality-deadlines-queue` | 处理 AI 质检的截止时间 | 运行 1 个容器，内存上限 192 MB |
| `harness` | AI 工作台的可选运行时 | 容器运行但处于空闲，功能默认关闭 |

## 升级步骤

1. **先安装 Updater 0.6.0**，方法见 [README](../README.md#install-and-enroll)。0.5.0 也能收到 3.3.1，但缺少下面的停站前检查，也不会按正确顺序启停 `harness`。

   ```bash
   sudo geoflow-updater version
   sudo geoflow-updater doctor --instance primary --json
   ```

2. 生成预检计划。预检不停站，也不修改数据。

   ```bash
   sudo geoflow-updater update --instance primary --dry-run --json
   ```

   预检拒绝时，命令会说明原因，按[预检被拒绝](#预检被拒绝)处理。后台更新中心只显示预检失败，具体原因以命令行为准。

3. 核对计划中的待执行迁移，记下 `plan_sha256`，在维护窗口内执行。

   ```bash
   sudo geoflow-updater update --instance primary \
     --plan-sha256 PLAN_SHA256_FROM_DRY_RUN --allow-maintenance
   sudo geoflow-updater verify --instance primary
   ```

   停站后、建立恢复点之前，Updater 会把 `storage/` 中不属于应用的文件改为归 UID 33 所有。旧版本以 root 写入的日志因此可以继续写入。

4. 启动一个任务，确认文章能够生成。

## 预检被拒绝

维护升级建立恢复点之后，如果某一步失败，Updater 会恢复数据。Updater 0.6.0 恢复后会让站点停在**只读状态，后台任务保持暂停**，之后也不能再次升级；更新的版本会自动恢复正常运行，但这次停站仍然白费。因此下面的问题应在停站之前解决。

下文的 `php artisan` 命令都在应用容器内执行：

```bash
APP=$(sudo docker ps -q --filter label=com.docker.compose.service=app | head -n 1)
sudo docker exec -u 33:33 "$APP" php artisan geoflow:security-audit
```

### 设置了 `GEOFLOW_OUTBOUND_PRIVATE_TARGETS`

连接内网模型等服务的站点会设置这一项。签名升级计划中的 `security_audit` 不接受任何内网例外。

1. 逐项确认例外仍有必要，保存原值。
2. 把 `.env.prod` 中的这一项清空。运行中的容器仍使用原值，站点不受影响。
3. 重新预检并升级。升级后，访问内网地址的任务会失败，直到恢复原值。
4. 升级成功后写回原值，再创建一次备份。备份会重建全部容器，让新值生效，并保留恢复所需的挂载。备份期间站点短暂停止。

   ```bash
   sudo geoflow-updater backup --instance primary
   ```

不要直接运行 `docker compose up` 让新值生效，这样会丢掉恢复所需的挂载。

### 副本数为 0

`GEOFLOW_TASK_GENERATION_CONCURRENCY` 和 `AI_QUALITY_QUEUE_REPLICAS` 必须是正整数。

### 有任务没有可用的知识库分块

对应升级计划中的 `retrieval_backfill`。先运行 `php artisan geoflow:backfill-ai-quality-retrieval`，它会补齐能够自动处理的任务。仍有 `tasks_deferred` 时，先修复这些任务所用知识库的分块，然后重新预检。

### 受管图片记录不完整

对应 `managed_images`。运行 `php artisan geoflow:managed-images:readiness`，处理它仍然报告的图片，然后重新预检。

### 安全审计有其他发现

对应 `security_audit`。预检会列出代码和数量。运行 `php artisan geoflow:security-audit` 查看每一项的处理方法。

## 启用 AI 工作台运行时

`harness` 默认关闭，升级不会改变这一点。启用方法以 Core 文档为准。它需要的内网例外会使以后的升级预检被拒绝，届时按上面的步骤处理。

## 升级失败

- 停站前失败：站点保持原版本运行，处理后重新预检。
- 恢复点建立之后、切流之前失败：Updater 自动恢复数据。先保存 `sudo journalctl -u geoflow-updater` 的日志。Updater 0.6.0 会让站点保持只读；安装更新的版本后，可以[重新开放站点](reopen-after-restore.md)。更新的版本会自动恢复正常运行，处理失败原因后即可重新预检。
- 切流之后失败：Updater 不会自动覆盖数据，需要另行授权恢复。恢复后站点只读，由主机管理员[确认后重新开放](reopen-after-restore.md)。
