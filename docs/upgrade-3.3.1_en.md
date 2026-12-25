# Upgrading a managed site to GEOFlow 3.3.1

[简体中文](upgrade-3.3.1.md) | English

For sites that GEOFlow Updater already manages. The paired release is Core `3.3.1`, Updater `0.6.0` and release sequence `5`. An upgrade from 3.2.1 (sequence `4`) applies 11 new migrations and needs a maintenance window. For unmanaged sites, start with the [Core 3.3.1 upgrade instructions](https://github.com/yaojingang/GEOFlow/blob/main/docs/deployment/GEOFLOW_V3_3_1_UPGRADE_en.md).

## New services

| Service | Purpose | Default state |
|---|---|---|
| `generation-queue` | Generates articles, titles and topics | 2 containers, each limited to 384 MB. Set the number with `GEOFLOW_TASK_GENERATION_CONCURRENCY`; the minimum is 1 |
| `ai-quality-deadlines-queue` | Handles AI quality inspection deadlines | 1 container, limited to 192 MB |
| `harness` | Optional AI workspace runtime | The container runs idle; the feature is off |

## Steps

1. **Install Updater 0.6.0 first**, as described in the [README](../README.md#install-and-enroll). Updater 0.5.0 also receives 3.3.1, but it lacks the checks below that run before the site stops, and it does not start and stop `harness` in the right order. If `.env.prod` sets `COMPOSE_PROJECT_NAME`, as the Core example file does, upgrading a site that is already blue-green with 0.5.0 stops the web services of the new version in the last step: the upgrade is reported as successful, but the site is down. Updater 0.6.0 fixes this, and the setting can stay.

   ```bash
   sudo geoflow-updater version
   sudo geoflow-updater doctor --instance primary --json
   ```

2. Create the plan. The preview does not stop the site or change its data.

   ```bash
   sudo geoflow-updater update --instance primary --dry-run --json
   ```

   If the preview is rejected, the command gives the reason. See [Rejected previews](#rejected-previews). The administrator update center only reports that the preview failed, so use the command line for the reason.

3. Check the pending migrations in the plan, note `plan_sha256`, and run the upgrade in the maintenance window.

   ```bash
   sudo geoflow-updater update --instance primary \
     --plan-sha256 PLAN_SHA256_FROM_DRY_RUN --allow-maintenance
   sudo geoflow-updater verify --instance primary
   ```

   While the site is stopped, and before the recovery point, the Updater gives UID 33 every file in `storage/` that the application does not own. The application can then keep writing to logs that earlier versions wrote as root.

   This upgrade also replaces the database and Redis containers once, on the same data directories: PostgreSQL moves to 18.7 (16.16 for the 16 series) and Redis to 8.12.2 (7.4.12 for the 7 series). No export, import or index rebuild is needed. Restoring the recovery point from before the upgrade brings the earlier versions back as well.

4. Start a task and confirm that it generates an article.

## Rejected previews

If a step fails after a maintenance upgrade has created its recovery point, the updater restores the data but leaves the site **read-only with background work held**, and the site cannot be upgraded again from that state. See the [recovery contract](recovery-contract.md). The problems below must therefore be solved before the site stops.

Run the `php artisan` commands in this section inside the app container:

```bash
APP=$(sudo docker ps -q --filter label=com.docker.compose.service=app | head -n 1)
sudo docker exec -u 33:33 "$APP" php artisan geoflow:security-audit
```

### `GEOFLOW_OUTBOUND_PRIVATE_TARGETS` is set

Sites set this to reach services such as a model on the internal network. The `security_audit` step in the signed plan accepts no private exceptions.

1. Confirm that each exception is still needed, and keep a copy of the value.
2. Clear the setting in `.env.prod`. Running containers keep the old value, so the site is not affected yet.
3. Preview again and upgrade. After the upgrade, tasks that use the internal addresses fail until you restore the value.
4. After the upgrade succeeds, put the value back and create a backup. The backup recreates every container, which applies the value and keeps the mounts that recovery needs. The site stops briefly while it runs.

   ```bash
   sudo geoflow-updater backup --instance primary
   ```

Do not apply the value with `docker compose up`. That drops the mounts that recovery needs.

### A replica count is zero

`GEOFLOW_TASK_GENERATION_CONCURRENCY` and `AI_QUALITY_QUEUE_REPLICAS` must be positive whole numbers.

### Tasks have no usable knowledge base chunks

This corresponds to `retrieval_backfill`. Run `php artisan geoflow:backfill-ai-quality-retrieval` first; it completes every task that can be handled automatically. If it still reports `tasks_deferred`, repair the chunks of the knowledge bases that those tasks use, then preview again.

### Managed image records are incomplete

This corresponds to `managed_images`. Run `php artisan geoflow:managed-images:readiness`, resolve the images it still reports, then preview again.

### The security audit has other findings

This corresponds to `security_audit`. The preview lists the codes and counts. Run `php artisan geoflow:security-audit` to see how to resolve each one.

## Enabling the AI workspace runtime

`harness` is off by default and the upgrade does not change that. To enable it once the site runs 3.3.1:

1. Fill in the four settings in `.env.prod` that the Core [deployment guide](https://github.com/yaojingang/GEOFlow/blob/main/docs/deployment/DEPLOYMENT.md) (Chinese) lists under “启用 AI 管家运行时”.
2. Create a backup to apply them. On a managed site this replaces the `up` command in the Core guide, for the reason given [above](#geoflow_outbound_private_targets-is-set). The site stops briefly while it runs.

   ```bash
   sudo geoflow-updater backup --instance primary
   ```

3. Check the runtime log. `listening on http://0.0.0.0:3081` means it started; `standing by idle` means it found no secret.

   ```bash
   sudo docker logs --tail 5 "$(sudo docker ps -q --filter label=com.docker.compose.service=harness | head -n 1)"
   ```

4. Ask a question in the AI workspace and confirm that it answers.

`harness` needs no private outbound exception. Leave it out of `GEOFLOW_OUTBOUND_PRIVATE_TARGETS`; enabling it does not affect later previews. It calls the application back on port 8081 of the `web` container. That port is for the container network only, so do not publish it on the host.

## If the upgrade fails

- Before the site stops: the site keeps running the old version. Solve the problem and preview again.
- After the recovery point exists and before traffic moves: the updater restores the data, and the site is read-only with background work held. Keep the site as it is, save the output of `sudo journalctl -u geoflow-updater`, and work through the [recovery contract](recovery-contract.md) before taking further action.
- After traffic moves: the updater does not overwrite data on its own. Restoring needs a separate authorization.
