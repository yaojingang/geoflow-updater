# Changelog

## 0.6.0 (unreleased)

Paired with GEOFlow 3.3.1, release sequence 5. The updater protocol stays at 5.

### Added

- The managed topology runs the services that GEOFlow 3.3.1 introduced:
  - `generation-queue` runs article, title and topic generation. `GEOFLOW_TASK_GENERATION_CONCURRENCY` sets the number of containers (default 2).
  - `ai-quality-deadlines-queue` handles quality inspection deadlines.
  - `harness` is the optional AI workspace runtime. It starts idle and stays off until the site enables it. It joins the application network of its own slot only, without access to the database network or site files. It calls the application back on port 8081 of `web`, which is never published, and needs no private outbound exception.
- `harness` starts with web and PHP before traffic moves, and is the first service to drain.
- The preview reports problems that would stop the upgrade halfway, while the site is still open:
  - `GEOFLOW_OUTBOUND_PRIVATE_TARGETS` is set, or `GEOFLOW_LEGACY_IMAGE_PATH_INPUT` is enabled;
  - a replica count is zero or not a number;
  - tasks that the retrieval backfill cannot complete, incomplete managed image records, or security audit findings.
- `GEOFLOW_NGINX_CITY_SUBSITE_WILDCARDS` reaches the managed web service.
- `doctor` checks the three services on sites that still use the single-stack layout.

### Fixed

- Blue-green slots keep their own Compose projects when `.env.prod` sets `COMPOSE_PROJECT_NAME`, as the example file of GEOFlow does. Compose preferred that name, so both slots and the infrastructure shared one project. From the second managed upgrade on, starting the new slot replaced the containers of the old one, and draining the old slot then stopped the new web, PHP and Reverb containers: the site was down although the upgrade was reported as successful. The setting can stay in `.env.prod`. Sites that already run this way are separated by their next upgrade with this version; PostgreSQL and Redis keep their project.
- Restoring a blue-green site to a release whose slot has since run a later one clears the compiled views of that slot. The restored release served the later pages, its home page answered 500, and the restore stopped in `recovery_required`. The data itself was restored correctly. A site that already stopped this way finishes its restore after this version is installed.
- A fresh installation gives the application `storage/app/public/uploads` and `storage/framework/cache`. They belonged to root, so the application could not create new folders there, such as the one for knowledge base uploads. Existing sites are corrected by their next maintenance upgrade.
- Files in `storage/` that root created on a single-stack site are given to the application while the site is stopped, before the recovery point, and again after a restore. A log file that GEOFlow 3.2.1 left writable by root only made the upgraded or restored site answer 500 whenever it wrote to that log.

### Changed

- The signed release runs PostgreSQL 18.7 or 16.16 with pgvector 1.0.0, and Redis 8.12.2 or 7.4.12. Earlier releases pinned PostgreSQL 18.6 or 16.15 with pgvector 0.8.6, and Redis 8.10.1 or 7.4.11.
  - The new versions contain upstream security fixes. The PostgreSQL images stay on the same Debian release, so text sorting and indexes do not change.
  - Sites that recently pulled the default image tags of GEOFlow already run these versions. The earlier pins could not take them over at enrollment: Redis 8.10 does not start on data written by Redis 8.12, and PostgreSQL 18.6 creates backups of an 18.7 database that cannot be restored.
  - Managed sites change over during the maintenance upgrade. PostgreSQL and Redis are replaced once, on the same data. Restoring an earlier recovery point also brings back the images it was created with.
- The public ingress answers 404 for internal AI workspace callbacks.
- On sites that still use the single-stack layout, only `init` builds the shared view cache at startup. Containers that rebuilt it at the same time could delete each other's files.
- Host acceptance starts from the currently published release instead of GEOFlow 3.1.0. The evidence check `official-310-baseline` is now `official-signed-baseline`.

Earlier versions are described on the [releases page](https://github.com/yaojingang/geoflow-updater/releases).
