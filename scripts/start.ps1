#Requires -Version 5.1
<#
.SYNOPSIS
    星穹算力台二代（colab-nexus-v2）Windows 一键构建与启动脚本。
.DESCRIPTION
    检测本地单二进制 bin\colab-nexus.exe；若缺失或指定 -Rebuild，则自动构建前端与静态单二进制
    （启用 with_quic,with_utls），随后直接启动服务并输出中文访问地址。
#>
[CmdletBinding()]
param(
    [string]$BindHost = "",
    [int]$Port = 0,
    [ValidateSet("", "all", "control", "gateway", "worker")]
    [string]$Role = "",
    [ValidateSet("", "live", "simulation")]
    [string]$Mode = "",
    [switch]$Rebuild,
    [switch]$SkipWebBuild,
    [switch]$OpenBrowser,
    [switch]$DryRun
)

Set-StrictMode -Version Latest
$ErrorActionPreference = "Stop"

$RepoRoot = (Resolve-Path (Join-Path $PSScriptRoot "..")).Path
$WebDir = Join-Path $RepoRoot "web"
$BinDir = Join-Path $RepoRoot "bin"
$BinPath = Join-Path $BinDir "colab-nexus.exe"
$BuildTags = "with_quic,with_utls"

function Write-Info {
    param([string]$Message)
    Write-Host "[星穹启动] $Message" -ForegroundColor Cyan
}

function Assert-Tool {
    param([string]$Name, [string]$Hint)
    if (-not (Get-Command $Name -ErrorAction SilentlyContinue)) {
        throw "未检测到必需工具「$Name」（$Hint）"
    }
}

function Build-LocalBinary {
    Assert-Tool -Name "go" -Hint "请先安装 Go 1.26+"
    if (-not $SkipWebBuild) {
        $distIndex = Join-Path $WebDir "dist\index.html"
        if ($Rebuild -or -not (Test-Path -LiteralPath $distIndex)) {
            Assert-Tool -Name "pnpm" -Hint "请先安装 pnpm（或传入 -SkipWebBuild 复用已有 web/dist）"
            Write-Info "正在构建 Vue 3 前端静态资源..."
            if ($DryRun) {
                Write-Host "  [演练模式] ($WebDir) pnpm run build" -ForegroundColor DarkGray
            } else {
                Push-Location $WebDir
                try {
                    if (-not (Test-Path -LiteralPath (Join-Path $WebDir "node_modules"))) {
                        & pnpm install --frozen-lockfile --ignore-scripts --prefer-offline
                        if ($LASTEXITCODE -ne 0) { throw "前端依赖安装失败（退出码 $LASTEXITCODE）" }
                    }
                    & pnpm run build
                    if ($LASTEXITCODE -ne 0) { throw "前端打包失败（退出码 $LASTEXITCODE）" }
                } finally {
                    Pop-Location
                }
            }
        }
    }

    Write-Info "正在编译原生单二进制（标签：$BuildTags）-> $BinPath"
    if ($DryRun) {
        Write-Host "  [演练模式] ($RepoRoot) go build -trimpath -tags $BuildTags -ldflags `"-s -w`" -o $BinPath ./cmd/colab-nexus" -ForegroundColor DarkGray
        return
    }
    if (-not (Test-Path -LiteralPath $BinDir)) {
        New-Item -ItemType Directory -Path $BinDir -Force | Out-Null
    }
    $savedCgo = [System.Environment]::GetEnvironmentVariable("CGO_ENABLED", "Process")
    [System.Environment]::SetEnvironmentVariable("CGO_ENABLED", "0", "Process")
    $tmpBin = "$BinPath.tmp.$PID"
    Push-Location $RepoRoot
    try {
        & go build -trimpath -tags $BuildTags -ldflags "-s -w" -o $tmpBin ./cmd/colab-nexus
        if ($LASTEXITCODE -ne 0) {
            throw "单二进制编译失败（退出码 $LASTEXITCODE）"
        }
        Move-Item -LiteralPath $tmpBin -Destination $BinPath -Force
    } finally {
        if (Test-Path -LiteralPath $tmpBin) { Remove-Item -LiteralPath $tmpBin -Force -ErrorAction SilentlyContinue }
        Pop-Location
        [System.Environment]::SetEnvironmentVariable("CGO_ENABLED", $savedCgo, "Process")
    }
}

# ==================== 主启动流程 ====================
$effectiveHost = if ($BindHost) { $BindHost } elseif ($env:COLAB_NEXUS_HOST) { $env:COLAB_NEXUS_HOST } else { "127.0.0.1" }
if ([string]::IsNullOrWhiteSpace($effectiveHost) -or $effectiveHost -match '[\s/\\\x00-\x1f\x7f]') {
    throw "监听主机地址不合法：$effectiveHost"
}
if ($PSBoundParameters.ContainsKey('Port')) {
    $effectivePort = $Port
} elseif (-not [string]::IsNullOrEmpty($env:COLAB_NEXUS_PORT)) {
    if ($env:COLAB_NEXUS_PORT -cnotmatch '^[1-9][0-9]{0,4}$') {
        throw "环境变量 COLAB_NEXUS_PORT 不合法（须为 1 至 65535 的纯数字端口）：$($env:COLAB_NEXUS_PORT)"
    }
    $effectivePort = [int]$env:COLAB_NEXUS_PORT
} else {
    $effectivePort = 8765
}
if ($effectivePort -lt 1 -or $effectivePort -gt 65535) { throw '监听端口须为 1 至 65535。' }
if (Test-Path -LiteralPath $BinPath -PathType Container) {
    throw "检测到同名目录占用了二进制路径，请先清理目录：$BinPath"
}
if ($Rebuild -or -not (Test-Path -LiteralPath $BinPath -PathType Leaf)) {
    Build-LocalBinary
} else {
    Write-Info "复用现有单二进制：$BinPath（如需重编请追加 -Rebuild）"
}

$effectiveRole = if ($Role) { $Role } elseif ($env:COLAB_NEXUS_ROLE) { $env:COLAB_NEXUS_ROLE } else { "all" }
if ($effectiveRole -notin @("all", "control", "gateway", "worker")) {
    throw "不支持的进程角色「$effectiveRole」，仅允许 all / control / gateway / worker。"
}

$effectiveMode = if ($Mode) { $Mode } elseif ($env:COLAB_NEXUS_MODE) { $env:COLAB_NEXUS_MODE } else { "" }
if ($effectiveMode -and $effectiveMode -notin @("live", "simulation")) {
    throw "不支持的运行模式「$effectiveMode」，仅允许 live / simulation。"
}

$serveArgs = @("serve", "--host", $effectiveHost, "--port", "$effectivePort", "--role", $effectiveRole)

$savedModeEnv = [System.Environment]::GetEnvironmentVariable("COLAB_NEXUS_MODE", "Process")
$modeOverridden = $false
if ($Mode) {
    [System.Environment]::SetEnvironmentVariable("COLAB_NEXUS_MODE", $Mode, "Process")
    $modeOverridden = $true
}

$browseHost = if ($effectiveHost -eq "0.0.0.0" -or $effectiveHost -eq "::") { "127.0.0.1" } else { $effectiveHost }
if ($browseHost.Contains(':') -and -not ($browseHost.StartsWith('[') -and $browseHost.EndsWith(']'))) {
    $browseHost = "[$browseHost]"
}
$url = "http://${browseHost}:${effectivePort}"

Write-Info "即将启动星穹算力台二代（角色=$effectiveRole，监听=${effectiveHost}:${effectivePort}）"
Write-Host "  控制台地址：$url" -ForegroundColor Green
Write-Host "  健康探针：  $url/api/health" -ForegroundColor Green

if ($DryRun) {
    Write-Host "  [演练模式] 将执行：$BinPath $($serveArgs -join ' ')" -ForegroundColor DarkGray
    if ($modeOverridden) {
        [System.Environment]::SetEnvironmentVariable("COLAB_NEXUS_MODE", $savedModeEnv, "Process")
    }
    exit 0
}

$opening = $null
if ($OpenBrowser) {
    $opening = Start-Job -ArgumentList $url -ScriptBlock {
        param([string]$base)
        for ($attempt=0; $attempt -lt 60; $attempt++) {
            try {
                $req = [Net.HttpWebRequest]::Create("$base/api/ready")
                $req.Proxy = $null
                $req.AllowAutoRedirect = $false
                $req.Timeout = 1000
                $req.ReadWriteTimeout = 1000
                $resp = $req.GetResponse()
                try {
                    if ([int]$resp.StatusCode -eq 200) {
                        $reader = [IO.StreamReader]::new($resp.GetResponseStream())
                        try { $state = ($reader.ReadToEnd() | ConvertFrom-Json) } finally { $reader.Dispose() }
                        if ($state.ready -eq $true) { Start-Process -FilePath $base; return }
                    }
                } finally { $resp.Dispose() }
            } catch {}
            Start-Sleep -Milliseconds 500
        }
    }
}

Push-Location $RepoRoot
try {
    & $BinPath @serveArgs
    exit $LASTEXITCODE
} finally {
    if ($opening) { Remove-Job -Job $opening -Force -ErrorAction SilentlyContinue }
    if ($modeOverridden) {
        [System.Environment]::SetEnvironmentVariable("COLAB_NEXUS_MODE", $savedModeEnv, "Process")
    }
    Pop-Location
}
