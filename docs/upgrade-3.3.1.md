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

1. **先安装 Updater 0.6.0**，方法见 [README](../README.md#install-and-enroll)。0.5.0 也能收到 3.3.1，但缺少下面的停站前检查，也不会按正确顺序启停 `harness`。如果 `.env.prod` 里有 `COMPOSE_PROJECT_NAME`（Core 的示例文件带有这一项），用 0.5.0 升级已经是蓝绿部署的站点，会在最后一步停掉新版本的网页服务：升级显示成功，站点却无法访问。0.6.0 已修复，这一项不需要删除。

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

   这次升级还会更换一次数据库和 Redis 容器，数据目录不变：PostgreSQL 换到 18.7（16 系列为 16.16），Redis 换到 8.12.2（7 系列为 7.4.12）。不需要导出导入，也不需要重建索引。恢复到升级前的恢复点时，会一并换回原来的版本。

4. 启动一个任务，确认文章能够生成。

## 预检被拒绝

维护升级建立恢复点之后，如果某一步失败，Updater 会恢复数据，但站点会停在**只读状态，后台任务保持暂停**，之后也不能再次升级，见[恢复契约](recovery-contract.md)。因此下面的问题必须在停站之前解决。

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

`harness` 默认关闭，升级不会改变这一点。升级到 3.3.1 之后，可以这样启用：

1. 按 Core [生产部署说明](https://github.com/yaojingang/GEOFlow/blob/main/docs/deployment/DEPLOYMENT.md)的“启用 AI 管家运行时”，在 `.env.prod` 中填写四项设置。
2. 创建一次备份，让新设置生效。受管站点用这条命令代替 Core 文档中的 `up` 命令，原因见[上文](#设置了-geoflow_outbound_private_targets)。备份期间站点短暂停止。

   ```bash
   sudo geoflow-updater backup --instance primary
   ```

3. 查看运行时日志。出现 `listening on http://0.0.0.0:3081` 表示已启动，出现 `standing by idle` 表示没有读到密钥。

   ```bash
   sudo docker logs --tail 5 "$(sudo docker ps -q --filter label=com.docker.compose.service=harness | head -n 1)"
   ```

4. 在 AI 工作台提问，确认能够回答。

`harness` 不需要内网例外，不要把它写入 `GEOFLOW_OUTBOUND_PRIVATE_TARGETS`，启用后也不影响以后的升级预检。它通过 `web` 容器的 8081 端口回调应用，这个端口只在容器网络内使用，不要发布到宿主机。

## 升级失败

- 停站前失败：站点保持原版本运行，处理后重新预检。
- 恢复点建立之后、切流之前失败：Updater 自动恢复数据，站点只读，后台任务暂停。保留现场和 `sudo journalctl -u geoflow-updater` 的日志，按[恢复契约](recovery-contract.md)核对后再处理。
- 切流之后失败：Updater 不会自动覆盖数据，需要另行授权恢复。
