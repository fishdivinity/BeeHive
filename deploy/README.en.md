# Deployment examples

[简体中文](README.md) · [English](README.en.md)

`deploy/` contains orchestration examples for the same image/binary: the image runs as UID `65532`, all writable content lives under `/data`, and the image defaults to `APP_ENV=production`. Configuration keys are defined only in [`internal/contract/spec/contract.json`](../internal/contract/spec/contract.json) (see the root [`README.md`](../README.en.md#configuration) for details); this directory lists only what the orchestration needs.

| Example | Use case | How it runs |
|---|---|---|
| `docker-compose.yml` | Docker Compose available | Single container + named volume `beehive-data:/data`, image `beehive:latest`, `8080:8080` |
| `beehive.service` | Bare binary + `systemd --user` | `%h/.local/bin/beehive --listen 127.0.0.1:8080`, `StateDirectory=beehive` |
| `beehive.container` + `beehive-data.volume` | Rootless Podman Quadlet + `systemd --user` | Generates `beehive.service`, publishes `127.0.0.1:8080`, mounts the named volume at `/data` |
| `Caddyfile` | Public entry point / TLS reverse proxy | Caddy terminates HTTPS and reverse-proxies to `127.0.0.1:8080` |
| `nginx.conf` | Host Nginx reverse proxy | Site snippet; forwards to `127.0.0.1:8080`; replace the domain and certificates yourself |
| `apache.conf` | Host Apache 2.4.47+ reverse proxy | VirtualHost snippet; forwards to `127.0.0.1:8080`; replace the domain and certificates yourself |

To migrate from an old BeeCount Cloud data volume to a new BeeHive data volume, see [beecount-cloud-migrate.en.md](beecount-cloud-migrate.en.md).

`Caddyfile` reads `ACME_EMAIL` (required; when unset, `email` has no argument and parsing the Caddyfile fails) and `BEEHIVE_HOST` (default `beehive.example.com`). Pass both explicitly when starting or validating, for example `ACME_EMAIL=ops@example.com BEEHIVE_HOST=beehive.example.com caddy validate --config deploy/Caddyfile`; replace `validate` with `run` to start. Do not commit a real email address to the repository. The upload limit is 128MB, and `flush_interval -1` keeps WebSocket and MCP Streamable HTTP from being buffered.

When running behind a reverse proxy, keep BeeHive listening on loopback only: `beehive.service` listens directly on the host loopback; `PublishPort=127.0.0.1:8080:8080` in `beehive.container` restricts only the host-side listen address, and once the port is forwarded into the container, the peer BeeHive sees is not guaranteed to be loopback; the `8080:8080` mapping in `docker-compose.yml` binds all interfaces and is for direct connections only—behind Caddy, change it to `127.0.0.1:8080:8080` or block port 8080 with a firewall. The listen address and client IP recovery are separate concerns; see the next paragraph. If the public domain is on a different origin, set `CORS_ORIGINS` to the actual origin (non-development environments reject `*`).

The shared-ledger invitation `share_url` is generated from the public address of the current request by default: in reverse-proxy deployments, BeeHive prefers `X-Forwarded-Proto` and `X-Forwarded-Host`, otherwise it uses the request's own scheme and Host. So configure the domain only on the reverse proxy; the proxy must set these two headers to the real public values (Caddy's `reverse_proxy` sends them by default; a self-hosted Nginx needs them set explicitly), and BeeHive does not need a second copy. Without a reverse proxy, set `INVITE_SHARE_ORIGIN` if you want invitation links to always use the primary domain; an explicit setting takes precedence over the request address. Trusting forwarded headers assumes BeeHive is exposed only through a trusted reverse proxy, and the proxy should overwrite client-supplied headers of the same name; do not expose the service directly to untrusted networks.

The client IP is recovered from `X-Forwarded-For` only when the TCP peer BeeHive actually sees is a loopback address (validated as a legal IP, skipping trusted proxies from right to left); only a host process connecting directly to a reverse proxy on the host (for example the bare binary `beehive.service` with host Nginx/Caddy) meets that condition. The proxy must append or overwrite the real client address in that header and must not pass client input through unchanged. When the reverse proxy is in the container network (e.g. an Nginx container reaching BeeHive via `beehive:8080`), the peer is a container address; when a host port is forwarded into the container, the peer is not guaranteed to be loopback either. In these cases the client IP is not recovered, and auth/invite rate limiting and device audits are counted against the proxy address; trusted proxy addresses cannot currently be configured separately.

`nginx.conf` and `apache.conf` are site snippets for the host-loopback reverse proxies above; both target `127.0.0.1:8080` and configure WebSocket, streaming responses, a 128 MiB request body, and forwarded headers. Put the Nginx snippet in an include location such as `conf.d` under `http {}`; the Apache snippet requires Apache 2.4.47+ with `mod_ssl`, `mod_proxy`, `mod_proxy_http`, `mod_headers`, and `mod_alias` enabled. In both, replace the example domain and the certificates under `/etc/beehive/certs/`, then validate with `nginx -t` / `apachectl configtest` respectively. If you point the upstream at `beehive:8080` on the container network or at another host, the reverse proxy still works, but the client IP recovery conditions are the same as in the previous paragraph.

## Environment file

To configure the first administrator or other variables, create `.beehive.env` (mode 0600; not committed and not baked into the image) and pass it via `--env-file`, systemd `EnvironmentFile`, or Quadlet `EnvironmentFile`; do not put `JWT_SECRET` in it. For the JWT key and the default first-administrator behavior, see [Deployment](../README.en.md#deployment) and [Configuration](../README.en.md#configuration) in the root README.

- Compose: run `docker build -t beehive:latest .` and then `docker compose -f deploy/docker-compose.yml up -d`; keep the named volume `beehive-data:/data`—the database, attachments, and `.jwt_secret` all live there. The image bundles the Web console, so there is no need to mount `web/dist`; add `--env-file .beehive.env` if you configured a bootstrap administrator or other optional variables.
- Bare binary `beehive.service`: the JWT key is stored automatically in `.jwt_secret` under `StateDirectory`, so no configuration is needed; to set environment variables such as `APP_ENV=production` and `BOOTSTRAP_ADMIN_*`, put them in `~/.config/beehive/env` and uncomment `EnvironmentFile=%h/.config/beehive/env` in the unit (do not put `JWT_SECRET` in the file). When `APP_ENV` is unset, the native binary defaults to `development` (allowing a placeholder key and wildcard origins), which is suitable only for local development.
- Quadlet `beehive.container`: always reads `%h/.config/beehive/env`; the file must exist but can be empty. The JWT key is stored automatically in `.jwt_secret` in `beehive-data.volume`, not passed via environment variables. Old Podman versions (before the #17906 fix) treat `%h` as a relative path and append it to the unit directory; in that case, change the line to an absolute path.

## Native archives (no installation)

For supported platforms, archive contents, the startup menu, and initial credential display, see [Native archives in the root README](../README.en.md#native-archives-no-installation). The startup script resolves runtime paths against the extracted directory and sets the following defaults; environment variables of the same name take precedence:

- `WEB_STATIC_DIR` → `<extracted directory>/web`
- `DATA_DIR` → `<extracted directory>/data`
- `DATABASE_URL` → `<DATA_DIR>/beecount.db`
- `ATTACHMENT_STORAGE_DIR`, `BACKUP_STORAGE_DIR`, `BACKUP_STAGING_DIR`, `RESTORE_DIR`, `RAG_INDEX_CACHE_DIR`, `RCLONE_CONFIG_PATH`, `TMPDIR` → the corresponding subdirectory or file under `DATA_DIR`
- `APP_ENV` → `production`

## Bare binary (`systemd --user`)

```bash
make build
install -Dm755 bin/beehive ~/.local/bin/beehive
mkdir -p ~/.config/systemd/user ~/.config/beehive
cp deploy/beehive.service ~/.config/systemd/user/
# write ~/.config/beehive/env as described in the previous section and uncomment EnvironmentFile in the unit
systemctl --user daemon-reload
systemctl --user enable --now beehive.service
journalctl --user -u beehive.service -f
```

`StateDirectory=beehive` creates a directory owned by the current user at `$XDG_STATE_HOME/beehive` (default `~/.local/state/beehive`); the unit's `WorkingDirectory`, `DATA_DIR`, and `ReadWritePaths` all use `%S/beehive` (`%S` is `$XDG_STATE_HOME`), so a custom `XDG_STATE_HOME` stays consistent with `StateDirectory`. The native binary's relative defaults (`./beecount.db`, `./data/*`) resolve against `WorkingDirectory` and land in that directory; `DATA_DIR` changes the value shown in startup logs, the path of the initial administrator credential file generated automatically when `BOOTSTRAP_ADMIN_*` is not provided, and the single-instance lock location when it is set (when unset, the lock is placed in the directory containing the SQLite database file). `ProtectSystem=strict`, `ProtectHome=read-only`, `ReadWritePaths`, and `PrivateTmp=true` are mount-namespace hardening: **on systems that support unprivileged user namespaces**, persistent write access is limited to the state directory, plus a private writable `/tmp`; where the system does not support this, systemd skips these mount-based hardening options, while `NoNewPrivileges`, `RestrictSUIDSGID`, and similar settings still apply—do not treat them as unconditional isolation. Web assets can be read from `%h/.local/share/beehive/web`; if that directory does not exist, the service starts normally and serves only the API.

## Rootless Podman (Quadlet)

```bash
podman build -t localhost/beehive:latest .

mkdir -p ~/.config/containers/systemd ~/.config/beehive ~/.local/share/beehive/web
cp deploy/beehive.container deploy/beehive-data.volume ~/.config/containers/systemd/
# write ~/.config/beehive/env (0600, optional variables only; the JWT key is stored automatically in the data volume); prepare the directory as described in "Web console static assets", or comment out the static mount line in the unit
systemctl --user daemon-reload
systemctl --user start beehive.service
systemctl --user status beehive.service
journalctl --user -u beehive.service -f
# enable startup at boot before login:
loginctl enable-linger "$USER"
```

`beehive.container` generates a service named `beehive.service`; the generator wires up `[Install] WantedBy=default.target` during `daemon-reload`, so `start beehive.service` works directly; `.container` itself is not a systemd unit name. The generated service has the same name as the bare-binary example, so install one or the other, not both. After replacing the local image, run `systemctl --user restart beehive.service` (the example does not enable auto-updates). Quadlet has no conditional mount like `create_host_path: false`: the source of the static mount must exist and contain `index.html` beforehand, otherwise the container fails to start because `index.html` is missing. Without Web assets, comment out `Volume=%h/.local/share/beehive/web:/app/static:ro,Z`; the service still serves the API.

Data permissions:

- By default it uses the named volume `beehive-data` defined in `.volume`. When the empty volume is first mounted, Podman copies the image's `/data` (owned by `65532:65532`) into the volume; UID 65532 in the container can write to it directly, with no need for `keep-id` or host permission changes.
- If you switch to a host-directory bind mount for `/data`, the default rootless user namespace maps container UID 65532 to a subordinate UID, so a directory owned by the current host user is not writable to it. Choose one: add `UserNS=keep-id:uid=65532,gid=65532` to `[Container]` (maps container UID/GID 65532 back to the current host user), or add `:U` to the mount (`Volume=%h/.../data:/data:U`; Podman rewrites the directory owner, so use this only for a dedicated data directory).
- On SELinux-enforcing hosts such as Fedora/RHEL, rootless Podman bind mounts have no container label by default, so processes inside the container cannot read the source directory (Go treats the static directory as missing `index.html` and startup fails). The example's static mount uses `:ro,Z`: `Z` applies a private `container_file_t` label to this dedicated directory, which **rewrites the source directory's label—do not share that directory with other containers**; a data directory switched to `:U` should likewise be written `:U,Z`. Non-SELinux hosts (AppArmor/Ubuntu) ignore `Z`.
- Keep the read-only static directory at mode `0755` and its files at `0644` so UID 65532 in the container can read them.

## RAG documentation index (`/app/data`)

During the image build, the `docs-index-fetcher` stage fetches `docs-index.{zh,en}.sqlite` and `docs-index.hash` from the `data/` directory of the BeeCount-Website repository and copies them to `/app/data` (the same source as upstream BeeCount-Cloud). By default it pins a specific Website commit and verifies the corpus hash; build arguments can override the repository/commit/hash, for example to use a mirror:

```bash
docker build \
  --build-arg DOCS_INDEX_REPO=https://example.invalid/BeeCount-Website.git \
  --build-arg DOCS_INDEX_COMMIT=db691c3f031b28853cd8ef60c9ea2e30f5ff296e \
  --build-arg DOCS_INDEX_HASH=b02562712b5700a12fea0f2ef45404d7892d9eebcf8c30bc95422e4c5fea7185 \
  -t beehive:latest .
```

A failed fetch, a commit mismatch, or a corpus hash mismatch fails the image build. To verify the bundled index, check `/api/v1/ai/docs-index/status` inside the container and make one `/ai/ask` request that hits the index; when network access is needed, do not treat this stage as a guarantee of offline builds. Release builds must record the `DOCS_INDEX_REPO`, commit, corpus hash, and SQLite file sha256 actually used.

## Web console static assets (`/app/static`)

The Docker image fetches a pinned commit of upstream BeeCount-Cloud (via the `WEB_REPO` / `WEB_COMMIT` build arguments), applies `scripts/frontend/agpl-footer.patch`, builds the upstream Web static assets during the build stage, and copies them to `/app/static`; the image also contains `UPSTREAM-LICENSE`, `UPSTREAM-THIRD-PARTY-NOTICES.md`, `UPSTREAM-REVISION.txt`, and `UPSTREAM-BUILD-PATCH.diff`. The upstream frontend remains licensed separately under AGPL-3.0-only and is not covered by BeeHive's own or commercial licensing. The repository does not include `web/dist`, and neither the `docker compose` nor the Quadlet example needs to mount `web/dist`.

To override the image's bundled assets with your own frontend, set `WEB_STATIC_DIR` and mount your build there read-only (the directory must exist and contain `index.html`); otherwise the bundled assets are used directly. The bare-binary example still reads `%h/.local/share/beehive/web`; when that directory is absent, Go disables SPA fallback routing and serves only the API.

A Web console deployed to users must include a visible AGPL §13 corresponding-source entry (in the footer or on an about page, pointing to the BeeHive source repository). Before delivery, run:

```bash
python scripts/qa/check_web_artifact.py --dir web/dist
```

The script is only a text-level precheck (`index.html`, local asset references matched exactly against directory entries with case sensitivity, and presence of the source URL text; protocol-relative `//host/...` addresses are treated as external links); it does not check page rendering. Passing on a case-insensitive filesystem such as Windows does not prove that asset references match case inside the Linux container; in the end, run the precheck on the actual deployed artifacts on Linux or another case-sensitive filesystem, and confirm in a browser that the footer is visible. For build details, see [web/README.en.md](../web/README.en.md).
