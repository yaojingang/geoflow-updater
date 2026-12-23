# Changelog

## Unreleased

### Added

- A site returns to normal service by itself when an upgrade fails before traffic moves. The updater restored the data before as well, but left the site read-only, and it could not be upgraded again.
- `geoflow-updater reopen --dry-run` and `geoflow-updater reopen --plan-sha256` reopen a restored site that ran after its recovery point. The preview lists the unfinished work; applying it pauses tasks and stops old deliveries so that nothing is published twice. See [Reopening a restored site](docs/reopen-after-restore_en.md). Sites that an earlier version left read-only use the same command. A rollback of an interrupted upgrade reopens the site by itself only when its stopped containers prove that it never ran in between.

### Fixed

- The updater no longer replaces the recovery state file when its content is the same. The application could read it at that moment, report the recovery state as unavailable, restart a worker once or answer a request with 503.

### Changed

- Host acceptance adds a `failed-upgrade` scenario, and requires every restored site to accept writes and run its background work again. The installed-host scope name in the evidence changed accordingly.

## 0.6.0 (unreleased)

Paired with GEOFlow 3.3.1, release sequence 5. The updater protocol stays at 5.

### Added

- The managed topology runs the services that GEOFlow 3.3.1 introduced:
  - `generation-queue` runs article, title and topic generation. `GEOFLOW_TASK_GENERATION_CONCURRENCY` sets the number of containers (default 2).
  - `ai-quality-deadlines-queue` handles quality inspection deadlines.
  - `harness` is the optional AI workspace runtime. It starts idle and stays off until the site enables it. It joins the application network of its own slot only, without access to the database network or site files.
- `harness` starts with web and PHP before traffic moves, and is the first service to drain.
- The preview reports problems that would stop the upgrade halfway, while the site is still open:
  - `GEOFLOW_OUTBOUND_PRIVATE_TARGETS` is set, or `GEOFLOW_LEGACY_IMAGE_PATH_INPUT` is enabled;
  - a replica count is zero or not a number;
  - tasks that the retrieval backfill cannot complete, incomplete managed image records, or security audit findings.
- `GEOFLOW_NGINX_CITY_SUBSITE_WILDCARDS` reaches the managed web service.
- `doctor` checks the three services on sites that still use the single-stack layout.

### Fixed

- A fresh installation gives the application `storage/app/public/uploads` and `storage/framework/cache`. They belonged to root, so the application could not create new folders there, such as the one for knowledge base uploads. Existing sites are corrected by their next maintenance upgrade.
- Files in `storage/` that root created on a single-stack site are given to the application while the site is stopped, before the recovery point, and again after a restore. A log file that GEOFlow 3.2.1 left writable by root only made the upgraded or restored site answer 500 whenever it wrote to that log.

### Changed

- The public ingress answers 404 for internal AI workspace callbacks.
- On sites that still use the single-stack layout, only `init` builds the shared view cache at startup. Containers that rebuilt it at the same time could delete each other's files.
- Host acceptance starts from the currently published release instead of GEOFlow 3.1.0. The evidence check `official-310-baseline` is now `official-signed-baseline`.

Earlier versions are described on the [releases page](https://github.com/yaojingang/geoflow-updater/releases).
