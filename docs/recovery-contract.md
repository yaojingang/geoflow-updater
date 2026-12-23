# Host recovery contract

Updater protocol 5 owns recovery generations outside the application snapshot.
All full restores use one `RestoreRequest` containing the recovery point and
stable operation ID. Manual restore, update failure recovery, and maintenance
conversion recovery share the same Store barrier.

## Durable boundaries

Host authority lives under `/var/lib/geoflow-updater/recovery-control/primary`.
Only its `public` directory is bound read-only at
`/run/geoflow-recovery-control` in every PHP service, including init and both
application slots. The signed Compose document remains unchanged; a generated
runtime overlay adds the mount and `GEOFLOW_RECOVERY_CONTRACT=1`.

After archive validation and staging, the Store persists `restoring` and a new
epoch before replacing configuration, files, or database contents. File and
parent-directory fsync complete before restoration proceeds. Retrying the
current operation keeps its epoch. A different explicit restore starts a new
epoch. A completed data restore cannot replay within the same transaction.
Lost or corrupt initialized authority stops recovery.

Updates freeze an opaque administrator digest in a private checkpoint before
migration or topology changes. An explicit restore ordinarily inspects the
current source. If an interrupted maintenance update has never reopened
traffic, a new explicit restore can use the private proof bound to its exact
validated update checkpoint. A newly authorized retry of the same point may
use the previous digest while that restore is incomplete and HTTP is closed.
The digest must match the restored administrator set; a mismatch requires
operator investigation and leaves maintenance active.

## Isolation and evidence

Successful data restoration enters `validating`. Only PostgreSQL, Redis, and a
fixed PHP entry point run. The entry point bypasses the image entrypoint and
automatic migration, installation, and optimization. Core preparation must
invalidate restored credentials, verify administrator and theme identities,
and record held database intent evidence. An independent verification response
must match the preparation response.

The host retains both the pre-restore and recovery-point Redis archives with
point, epoch, and transaction provenance. A fixed Redis program quarantines all
configured local Redis queue keys, including delayed, reserved, notification,
and unknown queue states. Payloads remain in Redis without expiry; manifests
retain original expiry, type, and content digests. Unrelated Redis keys remain
unchanged. Unsupported Redis topology or changed evidence stops recovery.

Only durable Core and Redis proofs permit `http_ready`. HTTP then supports
reading, authentication, and permitted operations; business mutations and all
background services remain held. Health probes cannot release that hold.
Only the reopening described below leads from a restored generation to `ready`.

## Returning to service

A reopening always starts a new epoch. That is the single step after which the
application accepts writes, and it follows a durable record in
`reopenings/<epoch>.json`. An interrupted reopening continues from that record.
On releases that support the recovery contract, sessions and API tokens issued
before it stop working. Core 3.1.0 has no such binding: there, an unchanged site
keeps its earlier sign-ins, because its data never lost a revocation.

**The site never ran after the recovery point.** The restored data is then what
the stopped site held, so nothing can repeat. The updater reopens the site at
the end of the restore. This requires all of the following; anything missing or
unreadable counts as not proven:

- the journal of a maintenance update names the restored recovery point;
- the private checkpoint of that update exists;
- no restore of the same point returned to service before;
- the update restored the point itself before traffic opened and found no
  application container that was started after the checkpoint; or an explicit
  restore found every application container of the source still present and none
  started since. The journal binds this finding to that one restore.

An explicit restore after the layout change needs confirmation, because the
update has then removed the source containers. The same holds for an explicit
restore made by an older updater, which collected no such finding. An older
updater did not look for manual starts during its own restore either; the
`reopen` command accepts such a restore as unchanged, because the update held
the instance lock from the checkpoint to the end of the restore. Containers that
someone started with Docker in that interval go unnoticed there.

Such a restore skips the Core preparation and the Redis quarantine. Queues that
an earlier updater version already quarantined are compared with the evidence
on the host and returned to their original keys. An entry that had an expiry gets
the lifetime it had left when it was quarantined.

A site that is already `http_ready` stays read-only when its services resume, for
example at the end of a backup. Only the `reopen` command releases it.

**The site ran after the recovery point, or that cannot be ruled out.** The
restored data lacks what happened in between, such as deliveries that were
already sent. The site stays `http_ready` until a host administrator reviews
`geoflow-updater reopen --dry-run` and applies that exact plan by its digest.
The website offers no such action. A fixed PHP program then changes, in one
database transaction, only work that would otherwise act by itself:

| Work | Result |
|---|---|
| Content tasks | paused |
| Unfinished task runs | cancelled |
| Articles waiting to publish by themselves | kept as drafts for manual publication |
| Queued, sending and retrying deliveries | failed, with a note to check the channel first |
| Pending delivery handoffs | closed |
| Hosted site reservations whose delivery is not confirmed | released as failed |
| Hosted site publications waiting for a place | stopped until the article is published again by hand |
| Interrupted topic, theme and visibility runs | failed |
| Knowledge drafts and URL imports | continue, because they publish nothing |
| Planned city subsites (3.3.1) | continue to open on schedule, because they only change this site |

No business record is deleted. Quarantined Redis queues stay hidden. The plan
also lists open manual publications, which stay as they are. The plan is refused
when the reviewed records changed after the preview. If that happens to a plan
whose application already started, restore the same recovery point again; this
starts a new generation with a new plan.

These rules depend on the schedules and delivery states of a Core release. They
were checked against 3.2.1 and 3.3.1; other versions stay read-only. Check them
again before adding a release to `reopenVersions`. The administrator steps are
in [Reopening a restored site](reopen-after-restore_en.md).

## Fixed Core 3.1.0 adapter

The embedded legacy adapter is restricted to the signed app image
`ghcr.io/yaojingang/geoflow-app@sha256:94c01bfd52941cf48ad9693fce30fc571c29353189fb5e128d0e0752daa36448`
and source commit `6c963783bbf49f0b5ec9d0121a924ee54005b60d`.
Its bootstrap checksum and PostgreSQL schema are checked before preparation.
The image identity is covered by a test verifying the historical TUF target
against the embedded trusted root. Other legacy builds and newer theme schemas
require their own compatible implementation and stay in maintenance.

The adapter directory is immutable to PHP. After restoration starts, every PHP
role also loads the fixed HTTP and CLI guard. Ordinary pre-restore 3.1.0 operation
keeps its existing behavior. The adapter accepts only fixed phases and identities;
it exposes no script path or shell input and claims no coordinated v2 capability.

## Protocol floor and validation scope

`/var/lib/geoflow-updater/minimum-updater-protocol` persists independently of
operation status and business snapshots. The installer and runtime reject a
lower supported protocol even after an operation finishes. Application code
switch-back preserves the epoch and is blocked while restored work is held.
Reopening keeps protocol 5, the public state format and the Core release.

CI installs PHP with SQLite and an isolated Redis executable, runs the fixed PHP
adapter checks, and exercises Redis quarantine against a disposable Unix socket.
Unit and integration tests cover persistent boundaries, service ordering,
credential evidence, directory mounts, replay refusal, and restart behavior.
These checks do not replace an authorized disposable Docker host rehearsal of
full database restoration and ingress startup.

The legacy read surface is an audited allowlist. Unknown GET and HEAD handlers
are held because some legacy query pages create business records. Public page
rendering retains the active theme and public URLs through the pinned preview
context, suppresses article counters, and bypasses the public analytics writer.
Only the login, dashboard, public browsing, and explicitly listed read API routes
are available during this hold. Authentication and its session records remain
writable so that administrators can sign in again.

A reproducible application fixture is provided at
`internal/deployment/testdata/LegacyRecoveryAdapterIntegrationTest.php`. Copy it
into `tests/Feature/` of an isolated checkout at the pinned Core source commit,
install that checkout's test dependencies, set `GEOFLOW_LEGACY_ADAPTER_DIRECTORY`
to this repository's absolute `internal/deployment` path, and run the named PHP
feature test. Use a disposable SQLite test database. It migrates a fresh database
per test and checks credential invalidation, new login, rejected implicit GET
writes, and public rendering without analytics writes. The local evidence used
the pinned application source with the Core worktree's installed dependencies;
exact image and dependency validation still belongs to native host rehearsal.
