# Web console static assets

[简体中文](README.md) · [English](README.en.md)

`web/dist/` contains the Web console's static assets and is served by the Go service through `WEB_STATIC_DIR`. It is built from a pinned upstream BeeCount-Cloud frontend version and is not checked in. Docker images do not depend on a prebuilt `web/dist`: the `frontend-builder` stage of `Dockerfile` fetches the same upstream version, applies the patch, builds the assets, and copies them to `/app/static` (including the `UPSTREAM-*` license/provenance files).

## Upstream source and licensing

Before rebuilding, provide the upstream BeeCount-Cloud frontend source yourself at the default path `third_party/BeeCount-Cloud/frontend`; the public repository does not include `third_party/`. You can also point to an existing copy with the ps1 `-SourceDir` parameter or the sh environment variable `SOURCE_DIR`. The scripts copy only to `.tmp/frontend-build/` and patch the copy; the upstream source is not modified.

Upstream BeeCount-Cloud's current source is under **GNU AGPL-3.0-only** (see the `LICENSE` at the root of its repository; earlier versions remain under the license in effect when they were released). `web/dist` is rebuilt from that frontend source with the visible BeeHive source entry injected by `scripts/frontend/agpl-footer.patch`; the upstream frontend is still offered separately under AGPL-3.0-only and retains its copyright and license notices. It is not a BeeHive-owned frontend and is not covered by BeeHive's commercial licensing.

The build scripts copy the upstream `LICENSE`, `THIRD-PARTY-NOTICES.md`, and source revision into `UPSTREAM-LICENSE`, `UPSTREAM-THIRD-PARTY-NOTICES.md`, and `UPSTREAM-REVISION.txt` in the output; anyone distributing the static assets or a derivative deployment must retain these files and comply with AGPL-3.0-only, including its source-availability requirements.

## Rebuilding

Requires network access, Node, pnpm, and git: `pnpm install --frozen-lockfile` installs dependencies from the current registry configuration. The scripts do not modify `third_party/`, global pnpm/npm configuration, or system tools.

- PowerShell 7: `pwsh -File scripts/frontend/build_web.ps1`
- POSIX shell: `bash scripts/frontend/build_web.sh`

To specify the upstream path: `pwsh -File scripts/frontend/build_web.ps1 -SourceDir <upstream frontend directory>`; `SOURCE_DIR=<upstream frontend directory> bash scripts/frontend/build_web.sh`. Other overridable items: ps1 `-OutputDir`, `-WorkDir`, `-StoreDir`, `-PatchFile`, `-AppVersion`, `-Registry`; sh environment variables `OUTPUT_DIR`, `WORK_DIR`, `STORE_DIR`, `PATCH_FILE`, `APP_VERSION`, `REGISTRY`, `PNPM`.

Flow: copy upstream to `.tmp/frontend-build/work` (excluding `node_modules`/`dist`) → `git init` in the copy and apply [`scripts/frontend/agpl-footer.patch`](../scripts/frontend/agpl-footer.patch) → run `pnpm install --frozen-lockfile` with a store inside the workspace → run upstream `pnpm build` (`tsc -b && vite build`, production mode, no source maps) with `VITE_API_BASE_URL=/api/v1` and `CI=1` → publish `apps/web/dist` to `web/dist`. Every build re-copies upstream and reinstalls dependencies (network required). After a successful build, the temporary work/store/tmp directories are removed by default; `-KeepWork` (PS) or `KEEP_WORK=1` (sh) keeps them. `WORK_DIR`/`STORE_DIR` (ps1 parameters or sh environment variables) must be under `.tmp/frontend-build/`; paths outside that root are rejected before any deletion. Logs go to `.tmp/frontend-build/build-web.log` (`build-web-sh.log` for sh).

Upstream's `packageManager` is `pnpm@10.15.1`; before the first `pnpm` call, the scripts set `COREPACK_ENABLE_PROJECT_SPEC=0`, `COREPACK_ENABLE_STRICT=0`, `COREPACK_ENABLE_NETWORK=0`, and `npm_config_manage_package_manager_versions=false`, so pnpm is not downloaded or switched according to the project spec—the scripts use the pnpm already on PATH and do not change the global environment. If PATH contains only the corepack shim and there is no usable local pnpm cache, `pnpm --version` fails instead of downloading over the network. The scripts point `TEMP/TMP/TMPDIR` at `.tmp/frontend-build/tmp`, because esbuild deletes its own temp directory on exit and the local Windows per-user Temp directory reports `Access is denied` to child processes.

Text precheck: `python scripts/qa/check_web_artifact.py --dir web/dist`. This is a text-level check, not a browser test; deployed artifacts must also be checked again on a case-sensitive Linux filesystem.

Local test run (data, DB, and attachment/backup directories all use temporary paths and do not point at user data):

```powershell
$env:WEB_STATIC_DIR = '<absolute path to repository>\web\dist'
$env:APP_ENV = 'production'
$env:JWT_SECRET = '<random value of at least 32 bytes>'
$env:DATA_DIR = '<temporary data directory>'
$env:DATABASE_URL = 'sqlite:///D:/<temp directory>/beehive.db'
# Optional: point ATTACHMENT_STORAGE_DIR / BACKUP_STORAGE_DIR / RESTORE_DIR / RAG_INDEX_CACHE_DIR at the same temp directory
go run ./cmd/beehive --listen 127.0.0.1:18090
```

## Changes to upstream

All changes are in [`scripts/frontend/agpl-footer.patch`](../scripts/frontend/agpl-footer.patch) (LF line endings; no upstream files are modified):

| File | Change |
|---|---|
| `apps/web/src/components/AgplSourceLink.tsx` (new) | Footer component: links both the BeeHive source (`https://github.com/fishdivinity/BeeHive`) and the upstream pinned commit's `frontend/` source (`TNT-Likely/BeeCount-Cloud`; see `WEB_COMMIT` in `Dockerfile` and `UPSTREAM-REVISION.txt` in the output for the pinned version). The visible labels identify BeeHive source and upstream Web source respectively; the root element carries `data-beehive-agpl-source="true"` |
| `apps/web/src/layout/AppLayout.tsx` | Renders the footer after `<main>` (`pb-24` on mobile to clear the bottom navigation) |
| `apps/web/src/pages/LoginPage.tsx` | Login page switched to a vertical flex layout with the same footer at the bottom |

The script runs `git init` in the working copy before `git apply`: the working copy lives inside an outer repository, and without `init`, `git apply` resolves patch paths from the outer repository root and silently skips the patch (exit 0 without changing files). After applying, the script asserts that all three files contain `AgplSourceLink`; if an upstream upgrade makes the patch fail to apply, the script reports an error and stops.

## Known limitations

- The upstream interface still carries BeeCount Cloud's branding, copy, and functionality; the patch only adds a footer with BeeHive and upstream AGPL source links and does not change upstream licensing or trademark ownership.
- The footer position after login, asset loading on case-sensitive Linux filesystems, and mobile display need to be verified in the corresponding environments.
- The two source links in the footer are written into the output by the patch; before a public release, confirm they are reachable anonymously.
- The upstream frontend is licensed separately under AGPL-3.0-only; a modified frontend, if offered to the public, must make the corresponding source available under that license.
