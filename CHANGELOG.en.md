# Changelog

## 1.0.0 - 2027-01-01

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
- Standalone native archives: Linux amd64/arm64, macOS amd64/arm64 and Windows amd64 bundles contain the same-version Web console and launch scripts; starting with no arguments in an interactive terminal offers port selection, opens the browser and shows the initial administrator credentials.
- Migration from BeeCount Cloud: the standard image bundles `beecount-cloud-migrate`, supporting controlled offline migration, `--verify` checks, `--resume`, `--copy-assets` asset copying and `--reverse-export` for rollback; a one-shot Compose example and PowerShell/POSIX sh wrappers are included. The migrated database rolls forward to the current Go schema automatically at startup.
- BeeCount Cloud 1.13.0 account and annual-review compatibility: accounts support an “exclude from total” preference (`excludeFromTotal`), annual reminders (`POST /api/v1/profile/annual-reminder`) and read-only annual story aggregation (`GET /api/v1/read/ledgers/{id}/annual-story`); shared ledgers hide account opening balances from non-owners and verify that referenced accounts and categories belong to the ledger owner; account types and asset/liability balance rules match upstream.
- BeeCount Cloud 1.13.1 / BeeCount App 4.3.2 compatibility: profile fields now sync `github_community` (read-only GitHub token, community honours and preferences; WebSocket events never carry its contents); the bundled upstream Web console follows 1.13.1; Web AI adds model discovery, extended provider connectivity tests and thinking controls, plus the default-off `AI_DOMESTIC_ONLY` compliance switch.

### Changed

- JSON encoding for database writes, backup metadata, uploaded snapshots and checksums now follows the Python version's semantics (number types, escaping and indentation).
- The CLI uses GNU-style options: no arguments starts the server, with `--listen`, `-v`/`--version`, `--version-json` and `-h`/`--help`; only one running process may use a data directory at a time (`.beehive.lock`). `LOG_LEVEL` filters stdout and the Web admin memory log ring (default `info`).
- Initial administrator setup supports `BOOTSTRAP_ADMIN_EMAIL` / `BOOTSTRAP_ADMIN_PASSWORD`; when both are omitted, credentials are generated, written to `<DATA_DIR>/.initial_admin_password`, and printed to stdout once when the account is first created.
- `/sync/full` uses an in-process snapshot cache: one entry per ledger, versioned by the maximum of the ledger cursor and the ledger owner's user-scope cursor, and invalidated after a successful restore commit.
- The database schema moves to v14: v10 lets changes written by a restore omit the device field and record the real acting user, and adds transaction move receipts/retirements, user notification reads and migration bookkeeping tables; v12 adds the account “exclude from total” flag, v13 adds annual reminders and v14 adds a profile field for GitHub community sync; the ETL source is `0031_github_community`, the Cloud compatibility number is 1.13.1, `/version` recommends App 4.3.0, and the version compatibility constants are fixed product values that environment variables cannot override.

### Fixed

- Restored sync changes are now visible on every device when filtering by device, and carry the acting user instead of an empty operator field.
- Shared-ledger owners' user-scope changes are no longer hidden by a stale `/sync/full` cache entry, and the cache is invalidated after a restore.
- JSON number types no longer turn from integers into floats on round trips, and affected file bytes now match the Python version.
- Shared-ledger viewer members can no longer write transactions, budgets or other ledger data through sync push; ledger-scoped writes accept owner/editor only, and viewer changes are rejected per item without changing projections or change records.
- Authentication and invitation rate limits no longer collapse onto one client IP behind a reverse proxy, and recorded device IPs are accurate: the client IP is restored from a validated `X-Forwarded-For` chain only when the peer is a local loopback proxy.
- Migrations run with `--source-running-ok` no longer copy tables from a moving live source; table copying and in-run verification both read the same source snapshot created by `VACUUM INTO`.
- Backup artifact upload no longer derives its directory from a client-chosen ledger ID; artifacts are stored under the server-generated internal ledger ID and checked to remain inside the backup root.

### Upgrade

- Upgrading from the Python version needs a maintenance window: stop the old service and all writers, run the one-time offline migration and verification, and keep the source database and source assets read-only as the rollback anchor. Back up the source database and assets before upgrading.
- Client IP restoration through a reverse proxy applies only when the proxy connects from a local loopback address; proxies in a container network or on a separate host currently fall back to the proxy IP for rate limits and device audit, so check the deployment topology before upgrading.
- Migration accepts only a source already upgraded on official BeeCount Cloud 1.13.1 to Alembic `0031_github_community`; earlier versions have no backward compatibility and cannot migrate directly. Upgrade to 1.13.1 with official Cloud and stop the source first.
- Migration supports only SQLite sources: PostgreSQL connection strings, data directories, and dumps are detected and rejected. Do not switch DATABASE_URL to SQLite directly (that does not move data); for single-user instances, migrating through BeeCount App mobile sync is an alternative (not applicable to multi-user setups, shared ledgers, or data that exists only on the old server); see the migration guide.
- After writes have started, prefer rolling back with `--reverse-export --verify` and the old image against the Python-schema database; review and accept the loss report (`change_log.created_at` and other items cannot be restored losslessly). If the loss is not acceptable, only the pre-switch backup can be restored, discarding writes made after the switch.
- The schema has no down migration; an older Go binary refuses to open a database with a newer schema, so restore the pre-upgrade backup before switching back to an older Go image.
- The Docker image builds and bundles the Web console static artifact from a pinned upstream commit (AGPL-3.0-only, with `UPSTREAM-*` license/source files and a footer source entry). Bare binaries still need a self-provided directory with `index.html` via `WEB_STATIC_DIR`. When offered over a network, the page must include an accessible source-code entry (AGPL §13).
