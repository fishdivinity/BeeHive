# Migrating from BeeCount Cloud

[简体中文](beecount-cloud-migrate.md) · [English](beecount-cloud-migrate.en.md)

> Migration supports only SQLite sources from BeeCount Cloud 1.13.1 (Alembic `0031_github_community`). For PostgreSQL sources, see "PostgreSQL sources" below.

The standard BeeHive image contains:

- `/usr/local/bin/beehive`: the service that starts normally and remains the image's default entrypoint;
- `/usr/local/bin/beecount-cloud-migrate`: an offline tool that converts a BeeCount Cloud SQLite data volume to the BeeHive schema and verifies the result;
- `/usr/local/libexec/beecount-cloud-migrate-container`: the one-shot migration entrypoint, which prepares the target assets and calls the tool above.

Migration is an offline operation inside a maintenance window: **stop the old BeeCount Cloud service manually first**, then hand the old data volume to the migration entrypoint read-only and write the result into a new, empty BeeHive data volume. The entrypoint does not stop, start, or restart any container; the old data volume is not modified and remains usable for rollback.

## PostgreSQL sources

The current release does not support migrating PostgreSQL sources directly. When the old instance uses PostgreSQL, the database lives in the PostgreSQL data volume or an external PostgreSQL service, not in `/data/beecount.db`; attachments are still in file directories such as `/data/attachments`.

- If you pass a PostgreSQL connection string, PostgreSQL data directory, or `pg_dump` backup to `beecount-cloud-migrate`, the tool detects this and refuses to run; when you run the source-volume/source-directory wrapper scripts, the error about a missing `beecount.db` also points to PostgreSQL as a possible cause.
- **Do not simply change `DATABASE_URL` to SQLite**: BeeCount Cloud does not move data from PostgreSQL to SQLite; it only creates tables in an empty SQLite database. Upstream BeeCount Cloud has no PG → SQLite conversion either. Keep the source PostgreSQL data and wait for a later release to support direct migration.
- Only if the old instance has a single user and the phone already holds complete copies of all ledgers and attachments/receipts can you replace database migration with BeeCount App mobile sync: back up the old database and attachments, create an account in BeeHive, switch the server address in the App to the new BeeHive, and wait for the full upload to finish. Do not delete the old data until you have checked that the ledgers, transactions, and attachments on the new server are complete. This is not a full server migration: it does not cover multiple users, shared ledgers, data that exists only on the old server, or server-side configuration such as user management and MCP/access tokens.

## Preparation

- Stop the old BeeCount Cloud service and all writers, and confirm that no container or scheduled job is still writing to the old data volume.
- The source database must be a data directory from exactly BeeCount Cloud **1.13.1** (Alembic `0031_github_community`). No backward compatibility is provided for other versions (including 1.13.0 and earlier); they cannot be migrated directly, and the migration entrypoint refuses them. First upgrade to 1.13.1 on official BeeCount Cloud and confirm Alembic is at `0031_github_community`, then stop the service and run this migration.
- Prepare a new empty target volume or empty target directory; a target that already contains a database or other data is refused. If the target volume does not exist, the wrapper script below creates it automatically.
- The root of the old data volume must contain `beecount.db`; `attachments/` and `backups/`, if present, are copied too. The old `attachments/.thumbnails/` cache is not copied; BeeHive regenerates it on demand.
- The migration entrypoint runs as UID `65532` inside the image and needs read access to the old data volume; for a host target directory, UID `65532` must be able to write to it (named volumes are initialized by the image and need no extra permissions).
- Migration does not copy `rclone.conf`, RAG caches, old service environment variables, or `.jwt_secret`. To keep old login sessions and 2FA, obtain the old BeeCount-Cloud JWT key before stopping the service and write it to `.jwt_secret` in the target data volume (mode 0600; the program reads only the key value, and comment lines are allowed). Otherwise BeeHive generates a new key on first start, and old sessions and 2FA ciphertext cannot be reused. Configure other variables separately for the new deployment (a new BeeHive deployment does not need `.beehive.env` or `JWT_SECRET`).

## Option 1: host wrapper scripts

Requires the Docker CLI and a `beehive:latest` image that is built locally or already pulled. The script only orchestrates and verifies; it does not touch container lifecycle.

Windows PowerShell:

```powershell
# named volume → new named volume
pwsh -NoProfile -File scripts/beecount-cloud-migrate.ps1 `
  -SourceVolume beecount-cloud-data -TargetVolume beehive-data

# host directory → new empty host directory (target directory must exist first)
pwsh -NoProfile -File scripts/beecount-cloud-migrate.ps1 `
  -SourceDir D:\beehive\beecloud-data -TargetDir D:\beehive\data
```

Linux / macOS:

```bash
# named volume → new named volume
sh scripts/beecount-cloud-migrate.sh \
  --source-volume beecount-cloud-data --target-volume beehive-data

# host directory → new empty host directory (target directory must exist first)
sh scripts/beecount-cloud-migrate.sh \
  --source-dir /srv/beehive/beecloud-data --target-dir /srv/beehive/data
```

Source and target can each be a named volume or a host directory, but each side must specify exactly one. `-Image` / `--image` selects the image; the default is `beehive:latest`.

On success the exit code is `0`, and the script prints the report location: `/data/migration-report.json` for a named-volume target, `<target directory>/migration-report.json` for a host-directory target. The full report contains `ok` and `verify.checks`. If the exit code is nonzero, do not start BeeHive: handle the error and retry with a new empty target.

## Option 2: Docker Compose

If you already have `deploy/docker-compose.yml` and the old BeeCount Cloud data volume is a named volume, you can layer the one-shot migration overlay on top (`.beehive.env` is needed only for optional variables such as `BOOTSTRAP_ADMIN_*`; a JWT key is not needed). First find the old volume's actual name (Compose usually prefixes volume names with the project name):

```bash
docker volume ls --format '{{.Name}}'
```

Then stop the old service and run the migration:

```bash
BEEHIVE_CLOUD_SOURCE_VOLUME=<old-volume-name> \
  docker compose -f deploy/docker-compose.yml \
  -f deploy/docker-compose.beecount-cloud-migrate.yml \
  run --rm beecount-cloud-migrate
```

PowerShell:

```powershell
$env:BEEHIVE_CLOUD_SOURCE_VOLUME = '<old-volume-name>'
docker compose --env-file .beehive.env `
  -f deploy/docker-compose.yml `
  -f deploy/docker-compose.beecount-cloud-migrate.yml `
  run --rm beecount-cloud-migrate
```

The overlay mounts the old volume read-only at `/source` and the base compose `beehive-data` target volume at `/data`. `BEEHIVE_CLOUD_SOURCE_VOLUME` takes the old data volume name, not a service or container name. The base compose setup uses the Web console built into the image and no longer depends on a `web/dist` mount from the repository.

## Verification and startup

After a successful migration, the target volume (or directory) contains:

```text
beecount.db
beecount.db.source-backup.db
attachments/
backups/
migration-report.json
```

Once the report's `verify.ok` is `true` and the command exit code is `0`, start BeeHive normally with that target volume. Do not mount the old Python data volume into this Go container at the same time. If the Compose target volume is already `beehive-data`, start it directly:

```bash
docker compose -f deploy/docker-compose.yml up -d beehive
```

With `docker run`, mount the named volume or host directory at `/data`; the image's default entrypoint starts `beehive`. If the old BeeCount-Cloud deployment supplied its key only through the `JWT_SECRET` environment variable and it has not yet been written to `.jwt_secret` in the target data volume, you can pass that old strong `JWT_SECRET` temporarily on first start: the program writes it to `.jwt_secret` once, after which you remove the environment variable. Writing the old key directly to `.jwt_secret` in the target data volume is preferable. Do not run the migration script against the same target again after migration completes.

To roll back, stop BeeHive and start the old service with the original old BeeCount Cloud data volume. The old volume stays read-only during migration and is never modified. If new writes have already happened on the Go side after the switch, a direct rollback only shows the data as of the switch; for reverse export and an explanation of what is lost, see the "Upgrade" section of the [root changelog](../CHANGELOG.en.md).

For advanced cases, call the conversion tool directly: `/usr/local/bin/beecount-cloud-migrate --help` inside the image. The entrypoints and scripts above already cover the standard one-time migration workflow.
