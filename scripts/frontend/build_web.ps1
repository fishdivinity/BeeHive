#requires -Version 7.0
<#
.SYNOPSIS
  从上游 BeeCount-Cloud 前端副本构建 Web 控制台静态产物到 web/dist。

.DESCRIPTION
  前置：公开仓库不随附 third_party/；需自行准备上游前端到
  third_party/BeeCount-Cloud/frontend，或用 -SourceDir 指定已有副本。
  上游 BeeCount-Cloud 当前采用 GNU AGPL-3.0-only；本产物来自该上游并注入 BeeHive
  的可见源码入口，上游代码单独按 AGPL-3.0-only 提供，不属于 BeeHive 自有前端或商业授权。
  产物必须附带上游 LICENSE、THIRD-PARTY-NOTICES.md 与来源修订；这里复制为
  UPSTREAM-LICENSE、UPSTREAM-THIRD-PARTY-NOTICES.md 和 UPSTREAM-REVISION.txt。

  流程：复制上游到 .tmp/frontend-build/work（排除 node_modules/dist），在副本内
  git init 并应用 scripts/frontend/agpl-footer.patch 注入 BeeHive 的 AGPL §13 可见
  源码入口（仅改副本，不改上游源码），执行 pnpm install --frozen-lockfile 与生产
  构建，再把 apps/web/dist 发布到 web/dist。默认在成功后删除临时 work/store/tmp；
  -KeepWork 可保留。上游源目录与全局 pnpm/npm 配置不会被修改；依赖安装需要网络。
  脚本使用 PATH 上已有的 pnpm：在任何 pnpm 调用前禁用 corepack 的项目 spec 解析
  与 pnpm 自管理版本切换。
#>
[CmdletBinding()]
param(
  [string]$OutputDir = '',
  [string]$WorkDir = '',
  [string]$StoreDir = '',
  [string]$SourceDir = '',
  [string]$PatchFile = '',
  [string]$AppVersion = '',
  [string]$Registry = '',
  [switch]$KeepWork
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

$RepoRoot = (Resolve-Path (Join-Path $PSScriptRoot '..\..')).Path
$TmpBase = Join-Path $RepoRoot '.tmp\frontend-build'
$LogFile = Join-Path $TmpBase 'build-web.log'

if (-not $OutputDir) { $OutputDir = Join-Path $RepoRoot 'web\dist' }
if (-not $WorkDir) { $WorkDir = Join-Path $TmpBase 'work' }
if (-not $StoreDir) { $StoreDir = Join-Path $TmpBase 'pnpm-store' }
if (-not $SourceDir) { $SourceDir = Join-Path $RepoRoot 'third_party\BeeCount-Cloud\frontend' }
if (-not $PatchFile) { $PatchFile = Join-Path $RepoRoot 'scripts\frontend\agpl-footer.patch' }

$OutputDir = [System.IO.Path]::GetFullPath($OutputDir)
$WorkDir = [System.IO.Path]::GetFullPath($WorkDir)
$StoreDir = [System.IO.Path]::GetFullPath($StoreDir)
$SourceDir = [System.IO.Path]::GetFullPath($SourceDir)
$PatchFile = [System.IO.Path]::GetFullPath($PatchFile)

function Assert-UnderTemp([string]$Path, [string]$Name) {
  $prefix = $TmpBase + [System.IO.Path]::DirectorySeparatorChar
  if (-not $Path.StartsWith($prefix, [System.StringComparison]::OrdinalIgnoreCase)) {
    throw "$Name 必须位于 $TmpBase 下：$Path"
  }
  if ($Path -eq $TmpBase) { throw "$Name 不能就是 $TmpBase" }
}

Assert-UnderTemp $WorkDir 'WorkDir'
Assert-UnderTemp $StoreDir 'StoreDir'
if (-not (Test-Path -LiteralPath $SourceDir -PathType Container)) { throw "上游前端目录不存在：$SourceDir" }
if (-not (Test-Path -LiteralPath $PatchFile -PathType Leaf)) { throw "补丁不存在：$PatchFile" }
if ((Split-Path -Leaf $OutputDir) -ne 'dist') { throw "OutputDir 的末级目录必须是 dist：$OutputDir" }
if ($OutputDir -eq $RepoRoot -or $OutputDir -eq (Split-Path -Parent $RepoRoot)) { throw "拒绝写入 OutputDir：$OutputDir" }

New-Item -ItemType Directory -Force -Path $TmpBase | Out-Null
Start-Transcript -Path $LogFile -Force | Out-Null
$exitCode = 0
try {
  Write-Host "== BeeHive Web build $(Get-Date -Format o) =="
  Write-Host "repo      : $RepoRoot"
  Write-Host "source    : $SourceDir"
  Write-Host "work      : $WorkDir"
  Write-Host "store     : $StoreDir"
  Write-Host "output    : $OutputDir"
  Write-Host "patch     : $PatchFile"

  # 必须在首次调用 pnpm 之前生效：忽略上游 packageManager 声明的 pnpm@10.15.1，
  # 不让 corepack 按项目 spec 联网下载/切换；实际使用 PATH 上已有的 pnpm。
  $env:COREPACK_ENABLE_STRICT = '0'
  $env:COREPACK_ENABLE_PROJECT_SPEC = '0'
  $env:COREPACK_ENABLE_NETWORK = '0'
  $env:npm_config_manage_package_manager_versions = 'false'
  $env:CI = '1'
  # esbuild 在构建结束时会删除自己的临时目录；把 TEMP 指向工作区内，避开
  # Windows 用户级 Temp 的权限/占用问题，也避免在工作区外留下临时文件。
  $BuildTmp = Join-Path $TmpBase 'tmp'
  if (Test-Path -LiteralPath $BuildTmp) { Remove-Item -LiteralPath $BuildTmp -Recurse -Force }
  New-Item -ItemType Directory -Force -Path $BuildTmp | Out-Null
  $env:TEMP = $BuildTmp
  $env:TMP = $BuildTmp
  $env:TMPDIR = $BuildTmp
  if (-not $env:VITE_API_BASE_URL) { $env:VITE_API_BASE_URL = '/api/v1' }
  if ($AppVersion) { $env:VITE_APP_VERSION = $AppVersion }

  $nodeVersion = (& node --version 2>&1 | Out-String).Trim()
  if ($LASTEXITCODE -ne 0) { throw "node 不可用：$nodeVersion" }
  $pnpmVersion = (& pnpm --version 2>&1 | Out-String).Trim()
  if ($LASTEXITCODE -ne 0) { throw "pnpm 不可用：$pnpmVersion" }
  $gitVersion = (& git --version 2>&1 | Out-String).Trim()
  if ($LASTEXITCODE -ne 0) { throw "git 不可用：$gitVersion" }
  Write-Host "tools     : node=$nodeVersion pnpm=$pnpmVersion $gitVersion"

  $pkg = Get-Content (Join-Path $SourceDir 'package.json') -Raw | ConvertFrom-Json
  $declared = if ($pkg.PSObject.Properties['packageManager']) { $pkg.packageManager } else { '(none)' }
  Write-Host "upstream  : packageManager=$declared；使用 PATH 上已有 pnpm=$pnpmVersion（COREPACK_ENABLE_PROJECT_SPEC=0、COREPACK_ENABLE_NETWORK=0、npm_config_manage_package_manager_versions=false 已在调用 pnpm 前生效；不改全局环境）"
  Write-Host "build env : VITE_API_BASE_URL=$($env:VITE_API_BASE_URL) VITE_APP_VERSION=$(if ($env:VITE_APP_VERSION) { $env:VITE_APP_VERSION } else { '(unset: package.json version)' }) CI=$($env:CI)"

  # 1) 复制上游到临时工作区（third_party 只读）
  if (Test-Path -LiteralPath $WorkDir) { Remove-Item -LiteralPath $WorkDir -Recurse -Force }
  New-Item -ItemType Directory -Force -Path $WorkDir | Out-Null
  & robocopy $SourceDir $WorkDir /E /XD node_modules dist .git /NFL /NDL /NJH /NJS /NP | Out-Null
  if ($LASTEXITCODE -ge 8) { throw "robocopy 复制上游前端失败：exit $LASTEXITCODE" }
  $global:LASTEXITCODE = 0

  # 2) 注入 AGPL §13 可见源码入口
  # 在临时工作区内建独立 git 仓库再 apply：若直接对子目录 apply，外层 BeeHive
  # 仓库会让 git apply 按仓库根解析路径而静默跳过补丁（exit 0 但不改文件）。
  & git -C $WorkDir init -q
  if ($LASTEXITCODE -ne 0) { throw "初始化临时工作区 git 元数据失败" }
  & git -C $WorkDir apply --check $PatchFile
  if ($LASTEXITCODE -ne 0) { throw "补丁无法干净应用（上游可能已变化）：$PatchFile" }
  & git -C $WorkDir apply $PatchFile
  if ($LASTEXITCODE -ne 0) { throw "应用补丁失败：$PatchFile" }
  $agplFile = Join-Path $WorkDir 'apps\web\src\components\AgplSourceLink.tsx'
  $layoutFile = Join-Path $WorkDir 'apps\web\src\layout\AppLayout.tsx'
  $loginFile = Join-Path $WorkDir 'apps\web\src\pages\LoginPage.tsx'
  if (-not (Test-Path -LiteralPath $agplFile -PathType Leaf)) { throw "补丁应用后缺少 $agplFile" }
  foreach ($f in @($layoutFile, $loginFile)) {
    if (-not (Select-String -LiteralPath $f -Pattern 'AgplSourceLink' -Quiet)) { throw "补丁应用后 $f 未包含 AgplSourceLink" }
  }
  Write-Host "patch     : applied $(Split-Path -Leaf $PatchFile) (AgplSourceLink wired into AppLayout + LoginPage)"

  # 3) 安装依赖（frozen lockfile；store 放在工作区临时目录）
  $installArgs = @('--dir', $WorkDir, 'install', '--frozen-lockfile', '--store-dir', $StoreDir)
  if ($Registry) { $installArgs += @('--registry', $Registry) }
  Write-Host "install   : pnpm $($installArgs -join ' ')"
  & pnpm @installArgs
  if ($LASTEXITCODE -ne 0) { throw "pnpm install 失败：exit $LASTEXITCODE" }

  # 4) 生产构建（上游 root script: pnpm -r --filter ./apps/* build）
  Write-Host 'build     : pnpm build'
  & pnpm --dir $WorkDir build
  if ($LASTEXITCODE -ne 0) { throw "前端构建失败：exit $LASTEXITCODE" }

  $builtDist = Join-Path $WorkDir 'apps\web\dist'
  $builtIndex = Join-Path $builtDist 'index.html'
  if (-not (Test-Path -LiteralPath $builtIndex -PathType Leaf)) { throw "构建完成但缺少 $builtIndex" }
  $maps = @(Get-ChildItem -LiteralPath $builtDist -Recurse -File -Filter '*.map')
  if ($maps.Count -gt 0) { throw "构建产物包含 source map（不应发布）：$($maps[0].FullName)" }

  # 5) 发布到 web/dist
  if (Test-Path -LiteralPath $OutputDir) {
    $resolvedOut = (Resolve-Path -LiteralPath $OutputDir).Path
    if ((Split-Path -Leaf $resolvedOut) -ne 'dist') { throw "拒绝删除非 dist 目录：$resolvedOut" }
    Remove-Item -LiteralPath $resolvedOut -Recurse -Force
  }
  New-Item -ItemType Directory -Force -Path $OutputDir | Out-Null
  & robocopy $builtDist $OutputDir /E /NFL /NDL /NJH /NJS /NP | Out-Null
  if ($LASTEXITCODE -ge 8) { throw "robocopy 发布产物失败：exit $LASTEXITCODE" }
  $global:LASTEXITCODE = 0

  # 上游许可与来源随静态产物归档，单独注明许可，不混同 BeeHive 自有前端。
  $upstreamRoot = Split-Path -Parent $SourceDir
  $upstreamLicense = Join-Path $upstreamRoot 'LICENSE'
  $upstreamNotices = Join-Path $upstreamRoot 'THIRD-PARTY-NOTICES.md'
  if (-not (Test-Path -LiteralPath $upstreamLicense -PathType Leaf)) { throw "上游 LICENSE 不存在：$upstreamLicense" }
  Copy-Item -LiteralPath $upstreamLicense -Destination (Join-Path $OutputDir 'UPSTREAM-LICENSE') -Force
  if (Test-Path -LiteralPath $upstreamNotices -PathType Leaf) {
    Copy-Item -LiteralPath $upstreamNotices -Destination (Join-Path $OutputDir 'UPSTREAM-THIRD-PARTY-NOTICES.md') -Force
  }
  Copy-Item -LiteralPath $PatchFile -Destination (Join-Path $OutputDir 'UPSTREAM-BUILD-PATCH.diff') -Force
  $upstreamRevision = ''
  $revisionOutput = & git -C $SourceDir rev-parse HEAD 2>$null
  if ($LASTEXITCODE -eq 0 -and $revisionOutput) { $upstreamRevision = ($revisionOutput | Out-String).Trim() }
  Set-Content -LiteralPath (Join-Path $OutputDir 'UPSTREAM-REVISION.txt') -Encoding utf8NoBOM -Value @(
    'upstream_repository=https://github.com/TNT-Likely/BeeCount-Cloud'
    "upstream_revision=$upstreamRevision"
    'upstream_license=AGPL-3.0-only'
    'source_path=third_party/BeeCount-Cloud/frontend'
    'local_patch=scripts/frontend/agpl-footer.patch'
    'note=Upstream frontend remains under AGPL-3.0-only; it is not part of BeeHive proprietary or commercial licensing.'
  )

  $files = @(Get-ChildItem -LiteralPath $OutputDir -Recurse -File)
  $bytes = ($files | Measure-Object -Property Length -Sum).Sum
  Write-Host "published : $OutputDir ($($files.Count) files, $bytes bytes)"
  Write-Host 'OK: Web 控制台构建完成。下一步：python scripts/qa/check_web_artifact.py --dir web/dist'
} catch {
  $exitCode = 1
  Write-Host "FAILED: $($_.Exception.Message)"
} finally {
  if ($exitCode -eq 0 -and -not $KeepWork) {
    foreach ($dir in @($WorkDir, $StoreDir, (Join-Path $TmpBase 'tmp'))) {
      try {
        if (Test-Path -LiteralPath $dir) { Remove-Item -LiteralPath $dir -Recurse -Force }
      } catch {
        Write-Warning "清理临时目录失败（可手动删除）：$dir : $($_.Exception.Message)"
      }
    }
  }
  Stop-Transcript | Out-Null
  Write-Host "log       : $LogFile"
}
exit $exitCode
