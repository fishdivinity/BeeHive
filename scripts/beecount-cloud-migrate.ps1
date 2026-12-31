# 将 BeeCount Cloud（Python）的数据一次性迁移到 BeeHive 的数据卷或宿主目录。
# 先停止旧 Python 服务。本脚本只运行一次性迁移容器，不启动、停止或重启任何容器。
[CmdletBinding(PositionalBinding = $false)]
param(
    [string]$SourceVolume,
    [string]$SourceDir,
    [string]$TargetVolume,
    [string]$TargetDir,
    [string]$Image = 'beehive:latest',
    [switch]$Help
)

$ErrorActionPreference = 'Continue'

function Write-Info([string]$Message) { [Console]::Out.WriteLine($Message) }
function Write-Err([string]$Message) { [Console]::Error.WriteLine($Message) }

function Show-Usage {
    $lines = @(
        '用法：',
        '  pwsh -NoProfile -File scripts/beecount-cloud-migrate.ps1 -SourceVolume <卷名> -TargetVolume <卷名> [-Image <镜像>]',
        '  pwsh -NoProfile -File scripts/beecount-cloud-migrate.ps1 -SourceDir <目录> -TargetDir <目录> [-Image <镜像>]',
        '',
        '源和目标各自必须且只能指定一个：命名卷（*Volume）或宿主目录（*Dir）。',
        '  -Image 默认 beehive:latest。',
        '目标卷不存在时自动创建；已存在的目标卷或目标目录只允许为空或仅含 tmp，否则拒绝。',
        '目标目录必须已存在；源卷或源目录必须存在并包含 beecount.db（PostgreSQL 源不支持直接迁移，见迁移指南）。',
        '运行前请先停止旧 BeeCount Cloud 服务；本脚本不会停止或启动任何容器。'
    )
    Write-Info ($lines -join "`n")
}

function Fail([string]$Message) {
    Write-Err ("beecount-cloud-migrate: " + $Message)
    exit 1
}

function Fail-Usage([string]$Message) {
    Write-Err ("beecount-cloud-migrate: " + $Message)
    Show-Usage
    exit 2
}

function Test-VolumeName([string]$Name) {
    return ($Name -match '^[A-Za-z0-9][A-Za-z0-9_.-]*$')
}

if ($Help) {
    Show-Usage
    exit 0
}
if ([string]::IsNullOrEmpty($Image)) {
    Fail-Usage '-Image 不能为空。'
}

$hasSourceVolume = -not [string]::IsNullOrEmpty($SourceVolume)
$hasSourceDir = -not [string]::IsNullOrEmpty($SourceDir)
$hasTargetVolume = -not [string]::IsNullOrEmpty($TargetVolume)
$hasTargetDir = -not [string]::IsNullOrEmpty($TargetDir)

if ($hasSourceVolume -and $hasSourceDir) {
    Fail-Usage '源只能指定 -SourceVolume 或 -SourceDir 之一。'
}
if (-not $hasSourceVolume -and -not $hasSourceDir) {
    Fail-Usage '必须指定 -SourceVolume 或 -SourceDir（二选一）。'
}
if ($hasTargetVolume -and $hasTargetDir) {
    Fail-Usage '目标只能指定 -TargetVolume 或 -TargetDir 之一。'
}
if (-not $hasTargetVolume -and -not $hasTargetDir) {
    Fail-Usage '必须指定 -TargetVolume 或 -TargetDir（二选一）。'
}
if ($hasSourceVolume -and -not (Test-VolumeName $SourceVolume)) {
    Fail-Usage ("源卷名不合法：" + $SourceVolume)
}
if ($hasTargetVolume -and -not (Test-VolumeName $TargetVolume)) {
    Fail-Usage ("目标卷名不合法：" + $TargetVolume)
}

if (-not (Get-Command docker -ErrorAction SilentlyContinue)) {
    Fail '找不到 docker，请确认 Docker CLI 已安装并在 PATH 中。'
}

if ($hasTargetDir) {
    if (-not (Test-Path -LiteralPath $TargetDir -PathType Container)) {
        Fail ("目标目录不存在或不是目录：" + $TargetDir + "。请先创建空目录，并确保容器用户 UID 65532 可写。")
    }
    $resolvedTargetDir = (Resolve-Path -LiteralPath $TargetDir).ProviderPath
}

if ($hasSourceDir) {
    if (-not (Test-Path -LiteralPath $SourceDir -PathType Container)) {
        Fail ("源目录不存在或不是目录：" + $SourceDir)
    }
    $resolvedSourceDir = (Resolve-Path -LiteralPath $SourceDir).ProviderPath
    $sourceDb = Join-Path $resolvedSourceDir 'beecount.db'
    if (-not (Test-Path -LiteralPath $sourceDb -PathType Leaf)) {
        Fail ("源目录中没有 beecount.db：" + $SourceDir + "。请检查是否指向旧 BeeCount Cloud 的 SQLite 数据根；若旧实例使用 PostgreSQL，当前版本不支持直接迁移，请不要把 DATABASE_URL 改为 SQLite（不会搬运数据）。单用户自用可参考 deploy/beecount-cloud-migrate.md 的移动端同步说明。")
    }
    $sourceMount = 'type=bind,source=' + $resolvedSourceDir + ',target=/source,readonly'
}
else {
    $null = & docker volume inspect $SourceVolume 2>$null
    if ($LASTEXITCODE -ne 0) {
        Fail ("源卷不存在：" + $SourceVolume)
    }
    $sourceMount = 'type=volume,source=' + $SourceVolume + ',target=/source,readonly'
}

# 先确认容器视角下源库存在且可读，再创建目标卷；避免源有误时留下无用的目标卷。
# 单行且不含引号：Windows PowerShell 5.1 向原生程序传递含引号的参数时会丢失引号。
$probe = 'test -f /source/beecount.db || exit 3; test -r /source/beecount.db || exit 4'
& docker run --rm --network none --mount $sourceMount --entrypoint /bin/sh $Image -c $probe
$probeExit = $LASTEXITCODE
if ($probeExit -eq 3) {
    Fail '源数据中没有 beecount.db。请检查源卷或源目录是否指向旧 BeeCount Cloud 的 SQLite 数据根；若旧实例使用 PostgreSQL，当前版本不支持直接迁移，请不要把 DATABASE_URL 改为 SQLite（不会搬运数据）。单用户自用可参考 deploy/beecount-cloud-migrate.md 的移动端同步说明。'
}
elseif ($probeExit -eq 4) {
    Fail '源库 /source/beecount.db 对容器用户不可读，请检查源文件权限。'
}
elseif ($probeExit -ne 0) {
    Fail ("无法检查源数据（docker 退出码 " + $probeExit + "）。")
}

if ($hasTargetVolume) {
    $null = & docker volume inspect $TargetVolume 2>$null
    if ($LASTEXITCODE -ne 0) {
        $created = & docker volume create $TargetVolume 2>&1
        if ($LASTEXITCODE -ne 0) {
            Write-Err (($created | Out-String).Trim())
            Fail ("创建目标卷失败：" + $TargetVolume)
        }
        Write-Info ("已创建目标卷：" + $TargetVolume)
    }
    $targetMount = 'type=volume,source=' + $TargetVolume + ',target=/data'
}
else {
    $targetMount = 'type=bind,source=' + $resolvedTargetDir + ',target=/data'
}

Write-Info '提示：请确认旧 BeeCount Cloud 服务已停止；本次迁移不会停止或启动任何容器。'

& docker run --rm --network none --entrypoint /usr/local/libexec/beecount-cloud-migrate-container --mount $sourceMount --mount $targetMount $Image
$runExit = $LASTEXITCODE
if ($runExit -ne 0) {
    Write-Err ("beecount-cloud-migrate: 迁移失败（退出码 " + $runExit + "）。请查看上面的日志；源数据保持只读。")
    exit $runExit
}

Write-Info ''
Write-Info '迁移与校验完成。'
if ($hasTargetVolume) {
    Write-Info ('报告位于目标卷 ' + $TargetVolume + ' 的 /data/migration-report.json。')
}
else {
    Write-Info ('报告位于：' + (Join-Path $resolvedTargetDir 'migration-report.json'))
}
Write-Info '下一步：确认校验通过后，按部署文档使用该目标数据启动新 BeeHive。'
Write-Info '本脚本没有启动或停止任何服务；源数据保持只读，可用于回滚。请勿对同一目标重复运行迁移。'
exit 0
