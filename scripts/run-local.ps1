#requires -Version 7.0
<#
.SYNOPSIS
  在本机前台启动 BeeHive（默认带 Web 控制台，数据落在 ./data）。

.DESCRIPTION
  默认监听 127.0.0.1:8080；-Lan 改为 0.0.0.0 并打印局域网地址与 mDNS 名称供手机连接。
  不带参数且在交互终端中运行时显示启动菜单，可选择仅本机或局域网启动，以及是否先清空数据；
  -Interactive 显式进入菜单，传入任意其它参数时直接按参数启动。
  -ResetData 先清空 -DataDir 下的全部数据（SQLite、附件、备份、RAG 缓存、初始管理员密码等）再启动，不可恢复。
  Web 产物默认取仓库根 web/dist，显式设置 WEB_STATIC_DIR；缺失时只提供 API 并提示。
  数据（SQLite、附件、备份、RAG 缓存）固定在 -DataDir 下，不触碰仓库根默认的 beecount.db。
  JWT_SECRET 优先取进程环境，其次复用 -EnvFile 中的值，缺失/过短时生成 32 字节随机值写入。
  以 APP_ENV=production 启动；注册默认关闭，-OpenRegister 开启普通账号自助注册。
  首个管理员：数据目录尚无 beecount.db 时，默认生成 owner@example.com 与随机强密码，
  只通过进程环境变量传给服务并在本次终端显示一次（不写 .beehive.env）；也可用
  -AdminEmail/-AdminPassword 指定，或事先设置 BOOTSTRAP_ADMIN_EMAIL/BOOTSTRAP_ADMIN_PASSWORD。
  已有数据库时不自动生成；库里已有任意账号时服务忽略引导账号，不会改密码。Ctrl+C 停止。

  -Listen 可显式指定 host:port（优先于 -Lan/-Port）；另有 -ResetData、-Interactive、-NoWeb、-OpenRegister、
  -AdminEmail、-AdminPassword、-DataDir、-WebDir、-EnvFile。

.EXAMPLE
  pwsh -File scripts/run-local.ps1
  pwsh -File scripts/run-local.ps1 -Interactive
  pwsh -File scripts/run-local.ps1 -Lan
  pwsh -File scripts/run-local.ps1 -Lan -ResetData
  pwsh -File scripts/run-local.ps1 -Port 8081 -NoWeb
  pwsh -File scripts/run-local.ps1 -OpenRegister
  pwsh -File scripts/run-local.ps1 -AdminEmail admin@example.com -AdminPassword 'your-strong-password'
#>
[CmdletBinding()]
param(
  [switch]$Lan,
  [switch]$ResetData,
  [switch]$Interactive,
  [string]$Listen = '',
  [int]$Port = 8080,
  [switch]$NoWeb,
  [switch]$OpenRegister,
  [string]$AdminEmail = '',
  [string]$AdminPassword = '',
  [string]$DataDir = '',
  [string]$WebDir = '',
  [string]$EnvFile = ''
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
# 重定向到日志时 Windows 默认用系统 ANSI 代码页，中文会乱码；统一按 UTF-8 输出。
[Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false)
$RepoRoot = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path

function Resolve-UnderRepo([string]$Path, [string]$Base) {
  if ([System.IO.Path]::IsPathRooted($Path)) { return [System.IO.Path]::GetFullPath($Path) }
  return [System.IO.Path]::GetFullPath((Join-Path $Base $Path))
}

function Test-LocalPortInUse([int]$PortToCheck) {
  $client = [System.Net.Sockets.TcpClient]::new()
  try {
    $task = $client.ConnectAsync('127.0.0.1', $PortToCheck)
    if (-not $task.Wait(300)) { return $false }
    return $client.Connected
  } catch {
    return $false
  } finally {
    $client.Dispose()
  }
}

function Clear-LocalDataDir([string]$Dir, [string]$Repo) {
  $full = [System.IO.Path]::GetFullPath($Dir)
  $repoFull = [System.IO.Path]::GetFullPath($Repo)
  $sep = [System.IO.Path]::DirectorySeparatorChar
  if ($full -eq [System.IO.Path]::GetPathRoot($full)) {
    throw "拒绝清空：数据目录不能是磁盘根目录（$full）"
  }
  $trimmedFull = $full.TrimEnd($sep, [System.IO.Path]::AltDirectorySeparatorChar)
  $trimmedRepo = $repoFull.TrimEnd($sep, [System.IO.Path]::AltDirectorySeparatorChar)
  if ($trimmedFull -eq $trimmedRepo -or ($trimmedRepo + $sep).StartsWith($trimmedFull + $sep, [System.StringComparison]::OrdinalIgnoreCase)) {
    throw "拒绝清空：数据目录不能是仓库根目录或其上级目录（$full）"
  }
  if (-not (Test-Path -LiteralPath $full -PathType Container)) { return 0 }
  $items = @(Get-ChildItem -LiteralPath $full -Force)
  foreach ($item in $items) {
    Remove-Item -LiteralPath $item.FullName -Recurse -Force
  }
  return $items.Count
}

$menuRequested = $Interactive -or ($PSBoundParameters.Count -eq 0 -and -not [Console]::IsInputRedirected -and [Environment]::UserInteractive)
if ($menuRequested) {
  $menuDataDir = if ($DataDir) { Resolve-UnderRepo $DataDir $RepoRoot } else { Join-Path $RepoRoot 'data' }
  $menuDb = Join-Path $menuDataDir 'beecount.db'
  $dbState = if (Test-Path -LiteralPath $menuDb -PathType Leaf) {
    "已有数据库（$([math]::Round((Get-Item -LiteralPath $menuDb).Length / 1MB, 1)) MB）"
  } else {
    '尚未创建'
  }
  while ($true) {
    Write-Host ''
    Write-Host 'BeeHive 本地试跑'
    Write-Host "  数据目录 : $menuDataDir"
    Write-Host "  数据库   : $dbState"
    Write-Host '  1) 仅本机启动'
    Write-Host '  2) 局域网启动（手机可访问，打印本机地址）'
    Write-Host '  3) 清空数据后仅本机启动'
    Write-Host '  4) 清空数据后局域网启动'
    Write-Host '  0) 退出'
    $raw = Read-Host '请选择 [1/2/3/4/0]'
    if ($null -eq $raw -or ($raw -eq '' -and [Console]::IsInputRedirected)) {
      Write-Host '未选择，退出。'
      exit 0
    }
    $choice = if ($raw -eq '') { '1' } else { $raw.Trim() }
    if ($choice -eq '0') {
      Write-Host '已退出。'
      exit 0
    } elseif ($choice -eq '1') {
      $Lan = $false; $ResetData = $false
    } elseif ($choice -eq '2') {
      $Lan = $true; $ResetData = $false
    } elseif ($choice -eq '3') {
      $Lan = $false; $ResetData = $true
    } elseif ($choice -eq '4') {
      $Lan = $true; $ResetData = $true
    } else {
      Write-Host '请输入 0-4 的数字。'
      continue
    }
    if ($ResetData) {
      $confirm = Read-Host "将清空 $menuDataDir 下的全部数据，不可恢复。输入 y 确认"
      if ($null -eq $confirm -or $confirm.Trim() -notin @('y', 'Y', 'yes', 'YES')) {
        Write-Host '已取消。'
        exit 0
      }
    }
    break
  }
}

$go = Get-Command go -ErrorAction SilentlyContinue
if (-not $go) { throw '找不到 go；请安装 Go 1.27+ 并加入 PATH（可先运行 pwsh -File scripts/check-env.ps1）' }
$goVersion = (& go version) -join ''
if ($goVersion -match 'go(\d+)\.(\d+)') {
  $major = [int]$Matches[1]; $minor = [int]$Matches[2]
  if ($major -lt 1 -or ($major -eq 1 -and $minor -lt 27)) { throw "需要 Go 1.27+，当前：$goVersion" }
}

if ($Listen) {
  if ($Listen -notmatch ':(\d+)$') { throw '-Listen 需是 host:port 形式，例如 127.0.0.1:8080 或 0.0.0.0:8080' }
  $listenPort = [int]$Matches[1]
  if ($listenPort -lt 1 -or $listenPort -gt 65535) { throw '-Listen 端口必须在 1..65535' }
  $listenAddr = $Listen
} else {
  if ($Port -lt 1 -or $Port -gt 65535) { throw '-Port 必须在 1..65535' }
  $listenPort = $Port
  $listenAddr = if ($Lan) { "0.0.0.0:$Port" } else { "127.0.0.1:$Port" }
}
$showLan = $Lan -or ($listenAddr -match '^(0\.0\.0\.0|::|\[::\]|\*):')

$busy = Get-NetTCPConnection -LocalPort $listenPort -State Listen -ErrorAction SilentlyContinue
if ($busy -or (Test-LocalPortInUse $listenPort)) {
  throw "端口 $listenPort 已被占用；换一个端口，例如 -Port $($listenPort + 1)"
}

if (-not $DataDir) { $DataDir = Join-Path $RepoRoot 'data' }
$DataDir = Resolve-UnderRepo $DataDir $RepoRoot
if (-not $WebDir) { $WebDir = Join-Path $RepoRoot 'web\dist' }
$WebDir = Resolve-UnderRepo $WebDir $RepoRoot
if (-not $EnvFile) { $EnvFile = Join-Path $RepoRoot '.beehive.env' }
$EnvFile = Resolve-UnderRepo $EnvFile $RepoRoot

$removedCount = 0
if ($ResetData) {
  $removedCount = Clear-LocalDataDir -Dir $DataDir -Repo $RepoRoot
}

# 不沿用父 shell 里可能指向别处的 WEB_STATIC_DIR；是否提供 Web 由本次参数决定。
Remove-Item Env:WEB_STATIC_DIR -ErrorAction SilentlyContinue
$webEnabled = $false
if (-not $NoWeb) {
  if (Test-Path -LiteralPath (Join-Path $WebDir 'index.html') -PathType Leaf) {
    $env:WEB_STATIC_DIR = $WebDir
    $webEnabled = $true
  } else {
    Write-Warning "未找到 $(Join-Path $WebDir 'index.html')；本次只提供 API。需要 Web 先运行 pwsh -File scripts/frontend/build_web.ps1，或用 -NoWeb 明确只跑 API。"
  }
}

New-Item -ItemType Directory -Force -Path $DataDir | Out-Null
$env:APP_ENV = 'production'
$env:DATA_DIR = $DataDir
$dbPath = Join-Path $DataDir 'beecount.db'
$freshDb = -not (Test-Path -LiteralPath $dbPath -PathType Leaf)
$env:DATABASE_URL = 'sqlite:///' + ($dbPath -replace '\\', '/')
$env:ATTACHMENT_STORAGE_DIR = Join-Path $DataDir 'attachments'
$env:BACKUP_STORAGE_DIR = Join-Path $DataDir 'backups'
$env:BACKUP_STAGING_DIR = Join-Path $DataDir 'backup-staging'
$env:RESTORE_DIR = Join-Path $DataDir 'restore'
$env:RCLONE_CONFIG_PATH = Join-Path $DataDir 'rclone.conf'
$env:RAG_INDEX_CACHE_DIR = Join-Path $DataDir 'rag-index'

if ($OpenRegister) {
  $env:REGISTRATION_ENABLED = 'true'
} elseif (-not $env:REGISTRATION_ENABLED) {
  $env:REGISTRATION_ENABLED = 'false'
}
$regOn = $env:REGISTRATION_ENABLED -match '^(1|true|yes)$'

function New-AdminPassword {
  return [Convert]::ToHexString([System.Security.Cryptography.RandomNumberGenerator]::GetBytes(16)).ToLowerInvariant()
}

function Test-AdminEmail([string]$Value) {
  $normalized = $Value.Trim().ToLowerInvariant()
  $at = $normalized.LastIndexOf('@')
  return ($at -ge 0 -and $normalized.Substring($at + 1).Contains('.'))
}

# 引导管理员只通过本次进程环境传给服务；不写 .beehive.env 或本地文件。
$adminDisplay = @{ Active = $false; Email = ''; PasswordShown = $false; Source = '' }
$envAdminEmail = [string]$env:BOOTSTRAP_ADMIN_EMAIL
$envAdminPassword = [string]$env:BOOTSTRAP_ADMIN_PASSWORD
if ($AdminEmail -or $AdminPassword) {
  if (-not $AdminEmail) { $AdminEmail = 'owner@example.com' }
  $AdminEmail = $AdminEmail.Trim().ToLowerInvariant()
  if (-not (Test-AdminEmail $AdminEmail)) { throw '-AdminEmail 格式不合法：需含 @ 且域名含点，例如 admin@example.com' }
  $passwordGenerated = $false
  if (-not $AdminPassword) {
    $AdminPassword = New-AdminPassword
    $passwordGenerated = $true
  } elseif ($AdminPassword.Length -lt 6) {
    throw '-AdminPassword 至少 6 个字符'
  }
  $env:BOOTSTRAP_ADMIN_EMAIL = $AdminEmail
  $env:BOOTSTRAP_ADMIN_PASSWORD = $AdminPassword
  $adminDisplay = @{ Active = $true; Email = $AdminEmail; PasswordShown = $passwordGenerated; Source = if ($passwordGenerated) { '脚本生成' } else { '参数指定' } }
  if ($passwordGenerated) { $adminDisplay.Password = $AdminPassword }
} elseif ($envAdminEmail -or $envAdminPassword) {
  if (-not ($envAdminEmail -and $envAdminPassword)) {
    throw 'BOOTSTRAP_ADMIN_EMAIL 与 BOOTSTRAP_ADMIN_PASSWORD 必须同时设置且非空'
  }
  $env:BOOTSTRAP_ADMIN_EMAIL = $envAdminEmail
  $env:BOOTSTRAP_ADMIN_PASSWORD = $envAdminPassword
  $adminDisplay = @{ Active = $true; Email = $envAdminEmail.Trim().ToLowerInvariant(); PasswordShown = $false; Source = '环境变量' }
} elseif ($freshDb) {
  $AdminEmail = 'owner@example.com'
  $AdminPassword = New-AdminPassword
  $env:BOOTSTRAP_ADMIN_EMAIL = $AdminEmail
  $env:BOOTSTRAP_ADMIN_PASSWORD = $AdminPassword
  $adminDisplay = @{ Active = $true; Email = $AdminEmail; PasswordShown = $true; Source = '脚本生成'; Password = $AdminPassword }
}

$secret = $env:JWT_SECRET
$secretSource = '环境变量 JWT_SECRET'
if (-not $secret -and (Test-Path -LiteralPath $EnvFile -PathType Leaf)) {
  $match = Select-String -LiteralPath $EnvFile -Pattern '^\s*JWT_SECRET\s*=\s*(.+?)\s*$' -ErrorAction SilentlyContinue | Select-Object -Last 1
  if ($match) {
    $secret = $match.Matches[0].Groups[1].Value.Trim().Trim('"').Trim("'")
    $secretSource = $EnvFile
  }
}
$placeholder = @('change-me', 'change-me-in-production', 'change-me-in-production-at-least-32-bytes')
if (-not $secret -or $secret.Length -lt 32 -or $secret -in $placeholder) {
  if ($env:JWT_SECRET) { throw '环境变量 JWT_SECRET 过短（至少 32 字节）或仍是占位值；请换一个强随机值' }
  $secret = [Convert]::ToHexString([System.Security.Cryptography.RandomNumberGenerator]::GetBytes(32)).ToLowerInvariant()
  $secretSource = "新生成并写入 $EnvFile"
  $envDir = Split-Path -Parent $EnvFile
  if ($envDir -and -not (Test-Path -LiteralPath $envDir)) { New-Item -ItemType Directory -Force -Path $envDir | Out-Null }
  $lines = @()
  if (Test-Path -LiteralPath $EnvFile -PathType Leaf) { $lines = @(Get-Content -LiteralPath $EnvFile) }
  $found = $false
  $updated = foreach ($line in $lines) {
    if ($line -match '^\s*JWT_SECRET\s*=') { $found = $true; "JWT_SECRET=$secret" } else { $line }
  }
  if (-not $found) { $updated = @($lines) + "JWT_SECRET=$secret" }
  Set-Content -LiteralPath $EnvFile -Value $updated -Encoding utf8
}
$env:JWT_SECRET = $secret

Write-Host ''
Write-Host 'BeeHive 本地试跑'
if ($ResetData) {
  Write-Host "  数据重置 : 已清空数据目录（此前 $removedCount 个顶层项）"
}
Write-Host "  监听地址 : $listenAddr（本机 http://127.0.0.1:$listenPort）"
if ($showLan) {
  $ips = @(Get-NetIPAddress -AddressFamily IPv4 -ErrorAction SilentlyContinue |
    Where-Object { $_.IPAddress -notlike '127.*' -and $_.IPAddress -notlike '169.254.*' -and $_.AddressState -eq 'Preferred' } |
    Select-Object -ExpandProperty IPAddress -Unique)
  if ($ips.Count -gt 0) {
    foreach ($ip in $ips) { Write-Host "  局域网   : http://${ip}:$listenPort" }
  } else {
    Write-Host '  局域网   : 未找到非回环 IPv4，请用 ipconfig 检查网络'
  }
  if ($env:COMPUTERNAME) {
    Write-Host "  mDNS 名称: http://$($env:COMPUTERNAME).local:$listenPort（同一 Wi-Fi / 热点内可用；需客户端支持 .local）"
  }
  Write-Host '  手机连接 : 与电脑同一 Wi-Fi / 同一网段；首次启动若 Windows 防火墙询问，允许当前网络（公用或专用）（脚本不改防火墙）。'
  Write-Host "  App 设置 : 云同步选 BeeCount Cloud，服务器地址填 http://<电脑IP>:$listenPort（不带 /api/v1，App 会自己拼）"
} else {
  Write-Host '  手机连接 : 当前只监听回环地址，手机无法访问；需要手机连接请加 -Lan 重跑。'
}
Write-Host "  Web 控制台: $(if ($webEnabled) { $WebDir } else { '未启用（仅 API）' })"
Write-Host "  数据目录 : $DataDir"
Write-Host "  JWT 密钥 : $secretSource"
Write-Host "  注册开关 : $(if ($regOn) { '已开启（普通账号可自助注册；见下方示例）' } else { '已关闭（默认；需要普通账号自助注册加 -OpenRegister）' })"
if ($adminDisplay.Active) {
  Write-Host "  首个管理员: $($adminDisplay.Email)（来源：$($adminDisplay.Source)）"
  if ($adminDisplay.PasswordShown) {
    Write-Host "  首次密码 : $($adminDisplay.Password)  ← 仅在本次显示，请立即保存；不写入 .beehive.env"
  } elseif ($adminDisplay.Source -eq '环境变量') {
    Write-Host '  首次密码 : 由环境变量 BOOTSTRAP_ADMIN_PASSWORD 提供（脚本不回显）'
  } else {
    Write-Host '  首次密码 : 由 -AdminPassword 提供（脚本不回显）'
  }
  Write-Host '  生效条件 : 仅当数据目录首次初始化且库中没有任何用户；已有账号时服务忽略，不会改密码。'
} elseif ($freshDb) {
  Write-Host '  首个管理员: 数据目录无 beecount.db 时会按引导环境变量创建（当前未设置）。'
} else {
  Write-Host "  首个管理员: 数据目录已有数据库；若库中没有任何用户，服务会按 BOOTSTRAP_ADMIN_* 或自动生成 owner@example.com，密码写 $DataDir\.initial_admin_password（0600）。"
  Write-Host '              需要指定账号可加 -AdminEmail/-AdminPassword（仅在库无用户时生效）。'
}
if ($regOn) {
  Write-Host '  建账号示例（另开一个终端；替换邮箱/密码，密码至少 6 位）:'
  Write-Host "    `$b = @{email='me@example.com';password='change-me-123';client_type='web'} | ConvertTo-Json"
  Write-Host "    Invoke-RestMethod -Method Post -Uri 'http://127.0.0.1:$listenPort/api/v1/auth/register' -ContentType 'application/json' -Body `$b"
}
Write-Host '  按 Ctrl+C 停止。'
Write-Host ''

Push-Location $RepoRoot
try {
  & go run ./cmd/beehive -listen $listenAddr
  exit $LASTEXITCODE
} finally {
  Pop-Location
}
