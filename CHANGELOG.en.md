# Changelog

## Unreleased

### Added

- Account and security features compatible with the BeeCount App: registration, login, refresh tokens, logout, TOTP two-factor authentication with recovery codes, device management, personal access tokens (PAT) and the client version gate.
- Bidirectional sync and shared ledgers: incremental push/pull, first full snapshot, ledger list, WebSocket real-time delivery, shared-ledger invites, member roles, member statistics, leaving/removal and data isolation.
- Web writes and queries: create/update/delete and batch operations for transactions, accounts, categories, tags and budgets, idempotency keys, stats/analytics/net worth/budget usage, deep pagination and CSV export.
- Attachments and profile: upload/download for transaction attachments, category icons and avatars, reference-counted cleanup, and sync for profile, appearance and AI configuration.
- AI and imports: document RAG index and cited questions, AI text/image bookkeeping, CSV/XLSX import with preview/progress/cancel, and exchange-rate proxy with caching.
- Backup and restore: rclone remotes and schedules, encrypted zip backups, restore prepare/download/extract, and backup artifact upload and management.
- Admin capabilities: user and device management, logs and health checks, data cleanup, RAG index status, sync failure records and debug snapshots.
- MCP service: 55 tools (26 read / 29 write), 2 resources and 2 prompts, PAT-only authentication, call audit, recurring rules and inspectable/resumable operation state.
- Self-hosting: single binary + SQLite + one data volume, a non-root container image with rclone, timezone data, a build-time fetched RAG document index and the upstream AGPL Web console static artifact; bare binaries still serve the Web console via `WEB_STATIC_DIR`.
- Migration from BeeCount Cloud: the standard image bundles `beecount-cloud-migrate`, supporting controlled offline migration, `--verify` checks, `--resume`, `--copy-assets` asset copying and `--reverse-export` for rollback; a one-shot Compose example and PowerShell/POSIX sh wrappers are included. The migrated database rolls forward to the current Go schema automatically at startup.
- BeeCount Cloud 1.13.0 compatibility: accounts support an “exclude from total” preference (`excludeFromTotal`), annual reminders (`POST /api/v1/profile/annual-reminder`) and read-only annual story aggregation (`GET /api/v1/read/ledgers/{id}/annual-story`); shared ledgers hide account opening balances from non-owners and verify that referenced accounts and categories belong to the ledger owner; account types and asset/liability balance rules match upstream.

### Changed

- JSON encoding for database writes, backup metadata, uploaded snapshots and checksums now follows the Python version's semantics (number types, escaping and indentation).
- `/sync/full` uses an in-process snapshot cache: one entry per ledger, versioned by the maximum of the ledger cursor and the ledger owner's user-scope cursor, and invalidated after a successful restore commit.
- The database schema moves to v13: v10 lets changes written by a restore omit the device field and record the real acting user, and adds transaction move receipts/retirements, user notification reads and migration bookkeeping tables; v12 adds the account “exclude from total” flag and v13 adds annual reminders; the ETL source is `0030_annual_reminders`, `/version` recommends App 4.3.0, and the version compatibility constants are fixed product values that environment variables cannot override.

### Fixed

- Restored sync changes are now visible on every device when filtering by device, and carry the acting user instead of an empty operator field.
- Shared-ledger owners' user-scope changes are no longer hidden by a stale `/sync/full` cache entry, and the cache is invalidated after a restore.
- JSON number types no longer turn from integers into floats on round trips, and affected file bytes now match the Python version.

### Upgrade

- Upgrading from the Python version needs a maintenance window: stop the old service and all writers, run the one-time offline migration and verification, and keep the source database and source assets read-only as the rollback anchor. Back up the source database and assets before upgrading.
- Before migrating from BeeCount Cloud 1.12.0 or earlier, upgrade the old Python instance to Alembic `0030_annual_reminders` with the official 1.13.0 image, stop it, and then run `beecount-cloud-migrate`.
- After writes have started, prefer rolling back with `--reverse-export --verify` and the old image against the Python-schema database; review and accept the loss report (`change_log.created_at` and other items cannot be restored losslessly). If the loss is not acceptable, only the pre-switch backup can be restored, discarding writes made after the switch.
- The schema has no down migration; an older Go binary refuses to open a database with a newer schema, so restore the pre-upgrade backup before switching back to an older Go image.
- The Docker image builds and bundles the Web console static artifact from a pinned upstream commit (AGPL-3.0-only, with `UPSTREAM-*` license/source files and a footer source entry). Bare binaries still need a self-provided directory with `index.html` via `WEB_STATIC_DIR`. When offered over a network, the page must include an accessible source-code entry (AGPL §13).
