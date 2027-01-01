<div align="center">

# BeeHive

**A self-hosted sync server for BeeCount with native support for Windows, Linux and macOS: one binary, one data directory, and your ledger data on your own machine.**

[![CI](https://img.shields.io/github/actions/workflow/status/fishdivinity/BeeHive/ci.yml?branch=main&label=CI)](https://github.com/fishdivinity/BeeHive/actions)
[![license](https://img.shields.io/github/license/fishdivinity/BeeHive)](LICENSE)
[![docker](https://img.shields.io/badge/docker-fishdivinity%2Fbeehive-2496ED?logo=docker&logoColor=white)](https://hub.docker.com/r/fishdivinity/beehive)
[![platforms](https://img.shields.io/badge/platforms-Linux%20%7C%20macOS%20%7C%20Windows-0078D4)](#native-archives-no-installation)
[![go](https://img.shields.io/badge/go-1.27.5-00ADD8?logo=go&logoColor=white)](go.mod)

[简体中文](README.md) · [English](README.en.md) · [Quick start](#quick-start) · [Deployment](#deployment) · [Configuration](#configuration) · [Where the contract comes from](#where-the-contract-comes-from) · [Development](#development) · [License](#license)

</div>

## Why BeeHive exists

[BeeCount](https://github.com/TNT-Likely/BeeCount) is a Flutter bookkeeping app; its official server BeeCount Cloud is written in Python/FastAPI. People who self-host usually want their ledger data on their own machine, and would rather not keep a Python environment running just for a bookkeeping app.

BeeHive rewrites the server in Go and uses the same wire protocol as upstream. **The BeeCount App needs no changes.** It builds as one binary with one data directory and runs as a non-root user in a container; to back up, archive the data directory. The app, the Web console, and MCP clients depend only on HTTP and WebSocket messages, so the server's implementation language does not affect them.

## Current release

The current stable release is **1.0.0** (2027-01-01). The bundled upstream Web console follows BeeCount Cloud 1.13.1, and the client compatibility baseline is BeeCount App 4.3.2. See [releases/1.0.0.md](releases/1.0.0.md) for the release summary and [CHANGELOG.en.md](CHANGELOG.en.md) for the full list.

## Quick start

Builds and releases use Go 1.27.5; the minimum version in `go.mod` is Go 1.27.

```bash
make build            # produces bin/beehive (bin\beehive.exe on Windows)
make run              # run directly, listening on :8080 by default

curl -s localhost:8080/healthz
curl -s localhost:8080/api/v1/version
```

To inspect the build, run `.\bin\beehive.exe -v` on Windows or `./bin/beehive -v` on Linux/macOS; `--version-json` prints JSON. The version options print the binary version, commit, build time, Go toolchain version, target platform, and VCS information, then exit without reading configuration or the database.

`/api/v1/version` requires no authentication and serves version information from memory; clients call it before sign-in to check connectivity.

### Local run and phone LAN test

Windows PowerShell 7:

```powershell
pwsh -File scripts/run-local.ps1        # 127.0.0.1:8080, with the Web console
pwsh -File scripts/run-local.ps1 -Lan   # 0.0.0.0:8080, and print the LAN addresses and mDNS name
```

When run without arguments in an interactive terminal, the script first displays a menu: you can start local-only or on the LAN, or clear data before starting. Add `-Interactive` to force the menu; supplying arguments starts directly.

To start over by clearing the database, attachments, backups, and RAG cache, add `-ResetData`:

```powershell
pwsh -File scripts/run-local.ps1 -Lan -ResetData
```

`-ResetData` deletes all contents under `-DataDir` (default `./data`), with no recovery.

The script explicitly sets up the following runtime conditions:

- The Web static directory is `web/dist` at the repository root (`WEB_STATIC_DIR`), and data is stored in `./data`.
- On first run, it generates a `JWT` secret in the data directory and writes it to `.jwt_secret` (`0600`), then starts with `APP_ENV=production`; no `.beehive.env` or environment variables are needed.
- Self-registration is disabled by default; add `-OpenRegister` to enable registration for regular accounts.
- When `beecount.db` is not yet present in the data directory, the script creates the first administrator, `owner@example.com`, with a random strong password. These credentials are passed to the service only through that process's environment variables and are shown once in the terminal; they are not written to `.beehive.env`. You can also specify them with `-AdminEmail` / `-AdminPassword`. If a database already exists, `BOOTSTRAP_ADMIN_*` handling or the auto-generated file applies.

See the comments at the top of the script for the remaining options. Running `go run ./cmd/beehive --listen 127.0.0.1:8080` directly does not load the script settings: `WEB_STATIC_DIR` defaults to `/app/static`; when the directory is absent, `/` returns 404 and only the API is served. `REGISTRATION_ENABLED` defaults to `false`, and registration returns 403. The initial administrator follows the `BOOTSTRAP_ADMIN_*` rules in [Configuration](#configuration). If the Web build artifacts are missing, first run `pwsh -File scripts/frontend/build_web.ps1`, or add `-NoWeb` to run only the API.

Connecting with the phone app:

1. On the computer, run with `-Lan` (option 2 or 4 in the interactive menu), connect the phone and computer to the same Wi-Fi network or subnet, and note the `http://<computer-IP>:8080` or `http://<computer-name>.local:8080` address printed by the script (mDNS names are valid only on the same LAN/hotspot and require support for `.local` in the phone's browser or app). If Windows Firewall prompts on first start, allow the current network (private or public); if no prompt appears or you previously denied access, manually allow TCP 8080 in Windows Security and check whether AP isolation or a guest network is enabled on the router.
2. First open `http://<computer-IP>:8080/healthz` in the phone browser; a `{"status":"ok"}` response means the network path works.
3. Open cloud sync in the app, select BeeCount Cloud, and set the server address to `http://<computer-IP>:8080` (do not include `/api/v1`; the app appends the API prefix automatically).
4. In the app, you can only sign in; registration is not available. On first start with a new data directory, sign in to the Web console or app with the administrator email and password that the script displays once in the terminal, and save the password securely. Regular accounts can also be used for phone sync: add `-OpenRegister` for self-registration, or create an account in the admin area of the Web console.

   ```powershell
   # optional: use -OpenRegister to enable self-registration for regular accounts
   pwsh -File scripts/run-local.ps1 -Lan -OpenRegister
   $b = @{email='me@example.com';password='change-me-123';client_type='web'} | ConvertTo-Json
   Invoke-RestMethod -Method Post -Uri http://127.0.0.1:8080/api/v1/auth/register -ContentType 'application/json' -Body $b
   ```

This LAN test uses plaintext HTTP; do not map it directly to the public Internet. For production deployments exposed externally, choose the Caddy/Nginx/Apache example in [deploy/README.en.md](deploy/README.en.md) to set up an HTTPS reverse proxy.

## Deployment

One container and one data volume are enough:

```bash
# first start generates /data/.jwt_secret (0600) automatically; reuse the same volume afterward
docker run -d --name beehive -p 8080:8080 -v beehive-data:/data beehive:latest

# rootless Podman: keep-id:uid=65532,gid=65532 maps container UID/GID 65532 back to the current host user; :Z handles SELinux labels
podman run -d --userns=keep-id:uid=65532,gid=65532 -v ./data:/data:Z -p 8080:8080 beehive:latest
```

To migrate from BeeCount Cloud, stop the old service first, then use the `beecount-cloud-migrate` tool bundled with the standard image to migrate the old data volume to a new empty data volume and verify it. For the Compose example, Windows PowerShell and POSIX sh wrapper scripts, and complete steps, see [deploy/beecount-cloud-migrate.en.md](deploy/beecount-cloud-migrate.en.md).

The JWT signing secret lives in `.jwt_secret` in the data directory (`/data/.jwt_secret` in the image, permissions `0600`). On first start the program generates a 32-byte random secret and writes it there; it then reads the file directly, never taking the secret from an environment variable or printing it to logs or the terminal. Back it up with the data volume; recreate the container with the same volume. Deleting or replacing the file invalidates issued sessions and stored 2FA secrets.

Use `BOOTSTRAP_ADMIN_EMAIL` / `BOOTSTRAP_ADMIN_PASSWORD` for the initial administrator; see [Configuration](#configuration) for the creation and auto-generation rules. Put both variables in `.beehive.env` when you use them, choose a strong password, and remove them after changing it at first login.

Only one BeeHive process may use a given data directory: the program holds an exclusive lock on `.beehive.lock` (in `DATA_DIR` when `DATA_DIR` is set, otherwise in the directory containing the SQLite database file). A second process using the same data directory reports an error and exits during startup; the operating system releases the lock automatically after the process exits or crashes, and you must not delete the lock file while the service is running. Multiple containers that each mount a separate data volume do not affect one another and can each run an instance; sharing the same data volume is blocked. Stop the service using the data directory before migrating it.

Docker images and the no-install archives on GitHub Releases both include the upstream Web console static assets (AGPL-3.0-only, with `UPSTREAM-*` license/origin files and a source-code entry in the footer), so there is no need to prepare or mount `web/dist`; you can still point `WEB_STATIC_DIR` at your own front end to override them. A bare binary built with `make build` still needs a Web static directory containing `index.html` (see [deploy/README.en.md](deploy/README.en.md)).

When using a host directory, the container's UID 65532 must be able to write to it. Rootful Docker requires granting the host directory to **UID 65532**. Under the default rootless user namespace, container UID 65532 maps to a host subordinate UID (usually not 65532), so an ordinary user cannot solve this with `chown 65532` alone: use the `:U` mount option to have Podman rewrite ownership, or grant permissions according to the actual mapping. The Podman example above already uses `keep-id:uid=65532,gid=65532` to map back to the current user, so no ownership change is needed. Insufficient permissions cause database creation or file writing to fail. If the attachments directory is mounted across devices, it falls back to copying; functionality is unaffected.

The process runs as a non-root user and writes only to the data paths specified by configuration (relative to the process cwd by default in native deployments; all under `/data` in the image); logs go to stdout.

A sample systemd user unit is at `deploy/beehive.service`: manage it with `systemctl --user`; `StateDirectory` creates the directory, and `WorkingDirectory` makes the default relative paths resolve inside that directory.

### Native archives (no installation)

Each release provides no-install archives for Windows, Linux, and macOS on [GitHub Releases](https://github.com/fishdivinity/BeeHive/releases); Docker, Node, and Go are not required:

- Linux: `beehive-<version>-linux-amd64.tar.gz`, `beehive-<version>-linux-arm64.tar.gz`
- macOS: `beehive-<version>-macos-amd64.tar.gz`, `beehive-<version>-macos-arm64.tar.gz`
- Windows: `beehive-<version>-windows-amd64.zip`

The archive contains `beehive` (`beehive.exe` on Windows), Web static assets for the same version, startup scripts (with `beehive.cmd` as the Windows entry point and `beehive.ps1` alongside it), README, and license files; each release also provides `checksums.txt`. On Linux/macOS, extract the archive and run:

```bash
tar -xzf beehive-1.0.0-linux-amd64.tar.gz
cd beehive-1.0.0-linux-amd64
./beehive.sh
```

Windows PowerShell:

```powershell
Expand-Archive .\beehive-1.0.0-windows-amd64.zip
cd .\beehive-1.0.0-windows-amd64
.\beehive.cmd
```

With no arguments in an interactive terminal, the startup script displays a startup menu first:

- The default is all interfaces on `:8080` (local access at `http://127.0.0.1:8080`); you can also choose local-only `127.0.0.1`, change the port, or exit.
- If 8080 is in use, it shows a notice and suggests the next free port; press Enter to use the suggestion or enter another port. Valid ports are `1024-65535`; an invalid format or a port that is still occupied triggers another prompt.
- Once the service is ready, the script opens the browser automatically and, when `data/.initial_admin_password` exists, displays the initial administrator credentials once more. The terminal stays in the foreground and outputs logs; press Ctrl+C to stop.

When arguments are provided, they are passed straight to the main program and no menu is shown, for example `./beehive.sh --listen 127.0.0.1:8081`; non-interactive terminals (CI, scheduled tasks) also pass through directly. The startup script uses the archive's `web/` directory and places the database, attachments, backups, restore data, RAG cache, and rclone configuration under `data/` in the extracted directory; these defaults can be overridden with environment variables.

The archive does not bundle `rclone` or `beecount-cloud-migrate` for migrating a database from BeeCount Cloud; before using remote backup, provide `rclone` yourself, and use the standard image to migrate an old database. The macOS package is not yet signed or notarized, and the Windows executable is unsigned, so the system may display a security warning on first launch. A zip obtained from a browser or chat tool may be marked by Windows as coming from the Internet (Mark of the Web); before extracting, select "Unblock" in the zip properties, or after extracting run `Get-ChildItem -Recurse -File | Unblock-File` on the directory. This origin mark is determined by how the file was transferred, not by a missing field in the archive, and code signing will not remove it.

## Configuration

Configuration comes from environment variables and can also be set in `.env` and `.env.local` (the latter overrides the former). The full key table is generated from `config_keys` in `internal/contract/spec/contract.json` and is authoritative for configuration options; only the settings operators commonly change are listed below.

A native binary run directly by you uses relative paths by default (`./beecount.db`, `./data/*`), resolved against the process cwd. To keep them together in one writable directory, set `WorkingDirectory` (see `deploy/beehive.service`), or set the corresponding path variable for each one. The image already sets the database, attachments, backups, restore data, RAG cache, and rclone configuration to explicit absolute paths under `/data`; the startup scripts in the GitHub Release archives set them to `data/` inside the extracted directory.

| Variable | Default | Description |
|---|---|---|
| `DATA_DIR` | `/data` | Data directory shown as `data_dir` in startup logs; default path for the initial administrator credentials file and, when set, location of the single-instance lock; database, attachment, and other paths are not resolved underneath it |
| `DATABASE_URL` | `sqlite:///./beecount.db` | Relative paths resolve against the process cwd; the image explicitly sets it to `sqlite:////data/beecount.db` |
| `JWT_SECRET` | placeholder value | Only for one-time import when migrating from BeeCount Cloud: when the source uses only this environment variable and the target `.jwt_secret` is missing or empty, a strong value from the environment is written to the file; once the file exists, it takes precedence. Do not set this for new BeeHive deployments |
| `CORS_ORIGINS` | three localhost origins | In non-`development` environments, the service refuses to start if `*` is included |
| `API_PREFIX` | `/api/v1` | Clients prepend this prefix to paths; changing it changes the contract |
| `WEB_STATIC_DIR` | `/app/static` | If the directory does not exist, SPA fallback routes are not registered |
| `TZ` / `SCHEDULER_TIMEZONE` | empty | Affects scheduled tasks and parsing of times without an offset |
| `INVITE_SHARE_ORIGIN` | empty | Fixed public origin for invite `share_url`; when empty, generated from the request's public address (preferring reverse proxy `X-Forwarded-*`); reverse-proxy deployments do not need to set it |
| `LOG_LEVEL` | `info` | Allowed values are `debug` / `info` / `warn` / `error` (case-insensitive); also determines the capture level for stdout and the log panel of the Web static console (most recent 1000 entries kept in memory, cleared on restart) |
| `REGISTRATION_ENABLED` | `false` | When disabled, the registration endpoint returns 403 |
| `ALLOW_APP_RW_SCOPES` | `true` | When disabled, read/write endpoints accept only Web scopes |
| `BOOTSTRAP_ADMIN_EMAIL` | empty | Creates an administrator when both this variable and `BOOTSTRAP_ADMIN_PASSWORD` are non-empty and the database contains no users; invalid credentials (following registration rules: email contains `@` and its domain contains `.`, password at least 6 characters) or setting only one variable causes creation to be rejected and an error to be logged, while the service continues to start |
| `BOOTSTRAP_ADMIN_PASSWORD` | empty | Used only when creating the administrator on first start; never printed. When both variables are empty, the service automatically generates `owner@example.com` and a 16-character random password and writes them to `<DATA_DIR>/.initial_admin_password` (`0600`; if the write fails, administrator creation is refused); ignored if any user already exists |

`LOG_LEVEL` is a BeeHive-specific extension and is not part of upstream `Settings`; the `level` parameter for log queries in the Web static console filters already captured entries by minimum level.

The listen address is a command-line option, not an environment variable: `--listen` (default `:8080`, also accepted as `--listen=:8080`). The command line accepts only `--listen`, `-v`/`--version`, `--version-json`, and `-h`/`--help`. Help and version output go to stdout and exit 0 (the CLI help text is in Chinese); unknown options, extra positional arguments, or a missing or empty `--listen` value write the help text to stderr and exit 2 without starting the service. Startup or runtime failures exit 1.

## Data directory and permissions

| Path | Permissions | Description |
|---|---|---|
| Subdirectory containing the SQLite database | `0770` | Created if absent; permissions of an existing directory are not changed |
| `.beehive.lock` | `0600` | Exclusive single-instance lock file; located in `DATA_DIR` when set, otherwise in the directory containing the SQLite database file. Do not delete it while running; the operating system releases the lock automatically after the process exits or crashes, and the file remains |
| Attachments, avatars, category icons, backups, restore data, RAG cache, and similar directories | `0755` | Created if absent; ownership/permissions of the host directory must be granted according to the container UID mapping above (UID 65532 in the image) |
| Regular files | `0644` | Some backup artifacts (encrypted zip, tar, etc.) are `0600` |
| `<DATA_DIR>/.jwt_secret` | `0600` | JWT signing secret file; generated automatically on first start as a 64-character hexadecimal value, then read directly. Maintained by the program; do not edit it by hand; back it up with the data volume. If the file exists but its value is invalid, startup fails; it is not silently overwritten |
| Initial administrator password file | `0600` | Written to `<DATA_DIR>/.initial_admin_password` only when the database is empty and `BOOTSTRAP_ADMIN_*` is not provided (same content as upstream: two lines, `email:` and `password:`); if the write fails, no administrator is created |

`TMPDIR` is not in the contract key table and is read from the environment by the runtime library: the image sets it to `/data/tmp`; native deployments can point it to a writable persistent directory or use `PrivateTmp` in `deploy/beehive.service`.

## Where the contract comes from

The authoritative definition of the wire protocol is in `internal/contract/spec/contract.json`: it contains every endpoint, error-code rule, configuration key, and entity-field merge rule. `internal/contract/gen_*.go` is generated from it; do not edit it by hand.

```
internal/contract/spec/contract.json  --make gen-->  internal/contract/gen_*.go
```

`make gen-check` verifies that the generated code matches the spec, and CI runs it too.

**To change the contract**: edit `internal/contract/spec/contract.json`, then run `make gen`.

## Repository layout

| Path | Responsibility |
|---|---|
| `cmd/beehive` | Main process: configuration → routing → listening → graceful shutdown |
| `cmd/contractgen` | Contract generator and validator |
| `cmd/licensegen` | Third-party license list generator and validator |
| `internal/app` | Use-case orchestration skeleton: pipelines and startup-component lifecycle |
| `internal/config` | Environment variable and `.env` parsing, startup validation |
| `internal/contract` | Contract model, spec, and generated code |
| `internal/httpx` | Error envelope, middleware chain, response serialization, metrics |
| `internal/routers` | Route registration and startup self-check |
| `internal/store` | Sole gateway for data access |
| `deploy` | Orchestration examples: Compose, reverse proxy configuration, systemd user unit |

The remaining internal packages are organized by domain, including sync, writes, reads, real-time push, and supporting services; see [CONTRIBUTING.en.md](CONTRIBUTING.en.md) for extension conventions.

## Development

```bash
make test             # go test ./...
make race             # with the race detector
make verify           # formatting → vet → race → generated artifacts → license list → changelog
make gen              # regenerate contract code from the spec
make licenses         # regenerate THIRD_PARTY_LICENSES.md
```

`make verify` is the pre-commit check; it does not include lint, vulnerability scanning, coverage, or fuzzing. Quality-tool versions are pinned in the repository scripts; the first run of `make lint`, `make vulncheck`, or `make cover` installs them into `.tmp/qa-tools/`. `make lint` reports only issues newly introduced relative to the comparison baseline, while `make lint-all` checks everything. `make release-check` runs coverage thresholds and fuzzing locally before a release; `make memcheck` runs a 1 GiB container-memory smoke test and requires a working Docker.

After changing dependencies, rerun `make licenses` and commit the generated file. MIT/BSD licenses require retaining copyright notices and full license texts when distributing copies; container images also count as distribution.

## Compatibility baseline

| Repository | Commit |
|---|---|
| BeeCount (Flutter client, 4.3.2) | `1d800a33` |
| BeeCount Cloud (Python server 1.13.1, behavioral baseline) | `390e2b91` |

## License

This project is licensed under [AGPL-3.0](LICENSE): you are free to use, modify, and distribute it, including running it as a network service. **Modified versions must publish their source code under the same license** (Section 13).

**Source code**: this repository is the Corresponding Source (<https://github.com/fishdivinity/BeeHive>). People who use this service over a network can obtain the Corresponding Source from here.

Copyright notices and full license texts for third-party dependencies are in [THIRD_PARTY_LICENSES.md](THIRD_PARTY_LICENSES.md), and the same file is included in the container image (under `/usr/share/doc/beehive/`).

Closed-source integrations or scenarios where you do not want to publish changes cannot accept AGPL; you can obtain a commercial license separately by opening an issue in the repository with "商业授权" (commercial licensing) in the title. Contributor terms are in [CONTRIBUTING.en.md](CONTRIBUTING.en.md#licensing-of-contributions).

### AI training and distillation

BeeHive opposes a double standard: training on public third-party works while blocking or degrading lawful research for the public, or limiting frontier capabilities to an invited group. Following the conduct standard in [MITNC-1.1](https://github.com/the-shop/mitnc/blob/v1.1/LICENSE), we do not welcome such organizations—or crawlers, training, distillation and evaluation pipelines they control or run on their behalf—using this project; to the extent permitted by applicable law, we reserve rights concerning text and data mining.

This is a project position. It does not change the [AGPL-3.0](LICENSE) license for this project, its commercial licensing terms, or the upstream Web's AGPL-3.0-only license.
