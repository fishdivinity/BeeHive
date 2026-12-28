# BeeHive 构建环境自检（Windows）。只探测与报错，不改任何路径。
# 用法：pwsh -NoProfile -File scripts/check-env.ps1

$ErrorActionPreference = "Continue"
$fail = 0

function Ok($m)   { Write-Host "  [ok]   $m" }
function Warn($m) { Write-Host "  [warn] $m" }
function Fail($m) { Write-Host "  [fail] $m"; $script:fail = 1 }

Write-Host "Go"
$go = Get-Command go -ErrorAction SilentlyContinue
if (-not $go) {
  Fail "找不到 go，请安装 Go 1.27+ 并加入 PATH"
} else {
  $verLine = (& go version) -join ""
  if ($verLine -match 'go(\d+)\.(\d+)') {
    $major = [int]$Matches[1]; $minor = [int]$Matches[2]
    if ($major -gt 1 -or $minor -ge 27) { Ok $verLine } else { Fail "$verLine 低于 go.mod 要求的 1.27" }
  } else { Warn "无法解析版本：$verLine" }
}

Write-Host "缓存可写性"
if ($go) {
  # 这两个目录必须在沙箱的可写范围内，否则 go build / go test 无法工作。
  foreach ($name in @("GOMODCACHE", "GOCACHE")) {
    $dir = (& go env $name) -join ""
    $probe = Join-Path $dir (".beehive-write-probe-" + [guid]::NewGuid().ToString("N"))
    try {
      Set-Content -LiteralPath $probe -Value "probe" -ErrorAction Stop
      Remove-Item -LiteralPath $probe -Force -ErrorAction SilentlyContinue
      Ok "$name=$dir"
    } catch {
      Fail "$name=$dir 不可写；请把它加入沙箱可写范围"
    }
  }
}

Write-Host "依赖下载通道"
# Go 自带的 TLS 栈能穿本机代理；curl 走 schannel 会被沙箱拦掉，所以这里只探 TCP。
try {
  $c = New-Object Net.Sockets.TcpClient
  $c.Connect("127.0.0.1", 7897)
  $c.Close()
  Ok "127.0.0.1:7897 可连接（需要下载依赖时用 HTTPS_PROXY 指向它）"
} catch {
  Warn "127.0.0.1:7897 不可连接；若依赖已在模块缓存里则不影响构建"
}

if ($fail -ne 0) { Write-Host "`n自检未通过"; exit 1 }
Write-Host "`n自检通过"
exit 0
