#Requires -Version 5.1
<#
.SYNOPSIS
  交互式启动随包的 BeeHive。
.DESCRIPTION
  由 beehive.cmd 在无参数时调用。默认监听所有网卡的 8080 端口；
  端口被占用或不可监听时给出建议并允许输入其他端口。
#>
[CmdletBinding()]
param()

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'

$Root = $PSScriptRoot
$Exe = Join-Path $Root 'beehive.exe'
$DataDir = $env:DATA_DIR
if ([string]::IsNullOrWhiteSpace($DataDir)) {
    $DataDir = Join-Path $Root 'data'
}

if (-not (Test-Path -LiteralPath $Exe -PathType Leaf)) {
    Write-Host "找不到主程序：$Exe"
    exit 1
}

$isInteractive = -not ([Console]::IsInputRedirected -or [Console]::IsOutputRedirected)
if ($env:BEEHIVE_LAUNCHER_FORCE_INTERACTIVE -eq '1') {
    $isInteractive = $true
}

Set-Location -LiteralPath $Root
if (-not $isInteractive) {
    & $Exe
    exit $LASTEXITCODE
}

try {
    [Console]::OutputEncoding = New-Object System.Text.UTF8Encoding -ArgumentList $false
} catch {
}

function Get-BeeHiveVersion {
    try {
        $lines = @(& $Exe --version 2>$null)
        if ($lines.Count -gt 0) {
            $match = [regex]::Match([string]$lines[0], '^version:\s*(.+)$')
            if ($match.Success) {
                return $match.Groups[1].Value.Trim()
            }
        }
    } catch {
    }
    return 'BeeHive'
}

function Test-PortAvailable {
    param([int]$Port)
    try {
        # 只读取系统现有监听表，不创建监听套接字，避免触发 Windows 防火墙对 PowerShell 的询问。
        foreach ($endpoint in [System.Net.NetworkInformation.IPGlobalProperties]::GetIPGlobalProperties().GetActiveTcpListeners()) {
            if ($endpoint.Port -eq $Port) {
                return $false
            }
        }
        return $true
    } catch {
        # 查询失败时不阻断启动，由主程序的监听结果兜底。
        return $true
    }
}

function Find-FreePort {
    param([int]$StartPort)
    for ($candidate = $StartPort + 1; $candidate -le 65535; $candidate++) {
        if (Test-PortAvailable -Port $candidate) {
            return $candidate
        }
    }
    return 0
}

function Get-LanAddresses {
    $addresses = @()
    try {
        foreach ($nic in [System.Net.NetworkInformation.NetworkInterface]::GetAllNetworkInterfaces()) {
            if ($nic.OperationalStatus -ne [System.Net.NetworkInformation.OperationalStatus]::Up) {
                continue
            }
            if ($nic.NetworkInterfaceType -eq [System.Net.NetworkInformation.NetworkInterfaceType]::Loopback) {
                continue
            }
            foreach ($unicast in $nic.GetIPProperties().UnicastAddresses) {
                if ($unicast.Address.AddressFamily -ne [System.Net.Sockets.AddressFamily]::InterNetwork) {
                    continue
                }
                $ip = $unicast.Address.IPAddressToString
                if ($ip.StartsWith('127.') -or $ip.StartsWith('169.254.')) {
                    continue
                }
                if ($addresses -notcontains $ip) {
                    $addresses += $ip
                }
            }
        }
    } catch {
    }
    return $addresses
}

function Read-PortChoice {
    param([int]$SuggestedPort)
    while ($true) {
        if ($SuggestedPort -gt 0) {
            $prompt = "请输入端口（1024-65535，直接回车使用 $SuggestedPort，输入 q 退出）"
        } else {
            $prompt = '请输入端口（1024-65535，输入 q 退出）'
        }
        Write-Host -NoNewline $prompt
        $raw = Read-Host
        if ($null -eq $raw) {
            $raw = ''
        }
        $raw = $raw.Trim()
        if ($raw -eq 'q' -or $raw -eq 'Q') {
            return 0
        }
        if ($raw -eq '') {
            if ($SuggestedPort -gt 0) {
                $candidate = $SuggestedPort
            } else {
                Write-Host '请输入端口号。'
                continue
            }
        } else {
            $parsed = 0
            if (-not [int]::TryParse($raw, [ref]$parsed)) {
                Write-Host '端口必须是 1024-65535 的数字。'
                continue
            }
            $candidate = $parsed
        }
        if ($candidate -lt 1024 -or $candidate -gt 65535) {
            Write-Host '端口必须是 1024-65535 的数字。'
            continue
        }
        if (-not (Test-PortAvailable -Port $candidate)) {
            Write-Host ("端口 {0} 已被占用，请换一个。" -f $candidate)
            continue
        }
        return $candidate
    }
}

function Wait-BeeHiveHealth {
    param(
        [string]$HealthUrl,
        [System.Diagnostics.Process]$ServerProcess,
        [int]$TimeoutSeconds = 45
    )
    $deadline = [DateTime]::UtcNow.AddSeconds($TimeoutSeconds)
    while ([DateTime]::UtcNow -lt $deadline) {
        if ($ServerProcess.HasExited) {
            return $false
        }
        try {
            $response = Invoke-WebRequest -UseBasicParsing -Uri $HealthUrl -TimeoutSec 2 -ErrorAction Stop
            if ([int]$response.StatusCode -eq 200) {
                return $true
            }
        } catch {
        }
        Start-Sleep -Milliseconds 500
    }
    return $false
}

function Write-Credentials {
    $credentialFile = Join-Path $DataDir '.initial_admin_password'
    if (Test-Path -LiteralPath $credentialFile -PathType Leaf) {
        Write-Host ''
        Write-Host ("初始管理员凭据（{0}）：" -f $credentialFile)
        try {
            foreach ($line in @(Get-Content -LiteralPath $credentialFile -ErrorAction Stop)) {
                Write-Host ("  {0}" -f $line)
            }
        } catch {
            Write-Host '无法读取凭据文件，请手动打开上面的路径。'
        }
        Write-Host ''
    }
}

function Open-Browser {
    param([string]$Url)
    if ($env:BEEHIVE_NO_BROWSER -eq '1') {
        Write-Host ("请打开浏览器访问：{0}" -f $Url)
        return
    }
    try {
        Start-Process -FilePath $Url | Out-Null
        Write-Host ("已在默认浏览器打开：{0}" -f $Url)
    } catch {
        Write-Host ("无法自动打开浏览器，请手动访问：{0}" -f $Url)
    }
}

$Script:BeeHiveVersion = Get-BeeHiveVersion
$lanAddresses = @(Get-LanAddresses)
$port = 8080

while ($true) {
    $portFree = Test-PortAvailable -Port $port
    $suggested = 0
    if (-not $portFree) {
        $suggested = Find-FreePort -StartPort $port
    }

    Write-Host ''
    Write-Host ("BeeHive {0}" -f $Script:BeeHiveVersion)
    Write-Host ("数据目录：{0}" -f $DataDir)
    Write-Host ''
    if ($portFree) {
        Write-Host ("端口 {0} 可用。" -f $port)
        Write-Host ''
        Write-Host ("  1) 所有网卡访问（默认）  http://127.0.0.1:{0}" -f $port)
        foreach ($ip in $lanAddresses) {
            Write-Host ("     局域网：http://{0}:{1}" -f $ip, $port)
        }
        Write-Host ("  2) 仅本机访问            http://127.0.0.1:{0}" -f $port)
        Write-Host '  3) 更换端口'
        Write-Host '  4) 退出'
        $defaultChoice = '1'
    } else {
        Write-Host ("端口 {0} 已被占用。" -f $port)
        if ($suggested -gt 0) {
            Write-Host ("已找到可用端口 {0}。" -f $suggested)
            Write-Host ''
            Write-Host ("  1) 所有网卡访问          http://127.0.0.1:{0}" -f $suggested)
            foreach ($ip in $lanAddresses) {
                Write-Host ("     局域网：http://{0}:{1}" -f $ip, $suggested)
            }
            Write-Host ("  2) 仅本机访问            http://127.0.0.1:{0}" -f $suggested)
        } else {
            Write-Host '没有找到可自动建议的空闲端口。'
            Write-Host ''
            Write-Host '  1) 所有网卡访问（当前不可用）'
            Write-Host '  2) 仅本机访问（当前不可用）'
        }
        Write-Host '  3) 更换端口'
        Write-Host '  4) 退出'
        $defaultChoice = '3'
    }

    Write-Host ''
    Write-Host -NoNewline ("请选择 [{0}]: " -f $defaultChoice)
    $choice = Read-Host
    if ($null -eq $choice) {
        $choice = ''
    }
    $choice = $choice.Trim()
    if ($choice -eq '') {
        $choice = $defaultChoice
    }
    if ($choice -eq 'q' -or $choice -eq 'Q' -or $choice -eq '4') {
        exit 0
    }
    if ($choice -eq '3') {
        $nextSuggestion = Find-FreePort -StartPort $port
        $newPort = Read-PortChoice -SuggestedPort $nextSuggestion
        if ($newPort -eq 0) {
            exit 0
        }
        $port = $newPort
        continue
    }
    if ($choice -eq '1' -or $choice -eq '2') {
        $targetPort = 0
        if ($portFree) {
            $targetPort = $port
        } elseif ($suggested -gt 0) {
            $targetPort = $suggested
        }
        if ($targetPort -eq 0) {
            Write-Host '当前没有可用端口，请选择 3 输入端口。'
            Start-Sleep -Milliseconds 600
            continue
        }
        if (-not (Test-PortAvailable -Port $targetPort)) {
            Write-Host ("端口 {0} 刚刚被占用，请重新选择。" -f $targetPort)
            $port = $targetPort
            continue
        }

        $scope = 'all'
        if ($choice -eq '2') {
            $scope = 'local'
        }
        $listen = ":$targetPort"
        if ($scope -eq 'local') {
            $listen = "127.0.0.1:$targetPort"
        }
        $url = "http://127.0.0.1:$targetPort"

        Write-Host ''
        Write-Host '正在启动 BeeHive...'
        Write-Host ("访问地址：{0}" -f $url)
        if ($scope -eq 'all') {
            foreach ($ip in $lanAddresses) {
                Write-Host ("局域网地址：http://{0}:{1}" -f $ip, $targetPort)
            }
        }

        $server = $null
        $exitCode = 0
        try {
            $server = Start-Process -FilePath $Exe -ArgumentList @('--listen', $listen) -NoNewWindow -PassThru
            if (-not (Wait-BeeHiveHealth -HealthUrl ($url + '/healthz') -ServerProcess $server)) {
                Write-Host ''
                Write-Host 'BeeHive 启动失败或健康检查超时；请查看上面的日志。'
                $exitCode = 1
            } else {
                Write-Host ''
                Write-Host 'BeeHive 已启动。'
                Write-Credentials
                Open-Browser -Url $url
                Write-Host '按 Ctrl+C 停止服务。'
                Wait-Process -Id $server.Id
                $exitCode = $server.ExitCode
            }
        } finally {
            if ($null -ne $server -and -not $server.HasExited) {
                try {
                    Stop-Process -Id $server.Id -Force -ErrorAction SilentlyContinue
                } catch {
                }
            }
        }
        exit $exitCode
    }
    Write-Host '请输入 1-4。'
}
