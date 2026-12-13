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
    Push-Location $RepoRoot
    try {
        & go build -trimpath -tags $BuildTags -ldflags "-s -w" -o $BinPath ./cmd/colab-nexus
        if ($LASTEXITCODE -ne 0) {
            throw "单二进制编译失败（退出码 $LASTEXITCODE）"
        }
    } finally {
        Pop-Location
        [System.Environment]::SetEnvironmentVariable("CGO_ENABLED", $savedCgo, "Process")
    }
}

# ==================== 主启动流程 ====================
$effectiveHost = if ($BindHost) { $BindHost } elseif ($env:COLAB_NEXUS_HOST) { $env:COLAB_NEXUS_HOST } else { "127.0.0.1" }
$effectivePort = if ($PSBoundParameters.ContainsKey('Port')) { $Port } elseif ($env:COLAB_NEXUS_PORT) { [int]$env:COLAB_NEXUS_PORT } else { 8765 }
if ($effectivePort -lt 1 -or $effectivePort -gt 65535) { throw '监听端口须为 1 至 65535。' }
if ($Rebuild -or -not (Test-Path -LiteralPath $BinPath)) {
    Build-LocalBinary
} else {
    Write-Info "复用现有单二进制：$BinPath（如需重编请追加 -Rebuild）"
}

$effectiveRole = if ($Role) { $Role } elseif ($env:COLAB_NEXUS_ROLE) { $env:COLAB_NEXUS_ROLE } else { "all" }

$serveArgs = @("serve", "--host", $effectiveHost, "--port", "$effectivePort", "--role", $effectiveRole)

if ($Mode) {
    [System.Environment]::SetEnvironmentVariable("COLAB_NEXUS_MODE", $Mode, "Process")
}

$browseHost = if ($effectiveHost -eq "0.0.0.0" -or $effectiveHost -eq "::") { "127.0.0.1" } else { $effectiveHost }
if ($browseHost.Contains(':')) { $browseHost = "[$browseHost]" }
$url = "http://${browseHost}:${effectivePort}"

Write-Info "即将启动星穹算力台二代（角色=$effectiveRole，监听=${effectiveHost}:${effectivePort}）"
Write-Host "  控制台地址：$url" -ForegroundColor Green
Write-Host "  健康探针：  $url/api/health" -ForegroundColor Green

if ($DryRun) {
    Write-Host "  [演练模式] 将执行：$BinPath $($serveArgs -join ' ')" -ForegroundColor DarkGray
    exit 0
}

$opening = $null
if ($OpenBrowser) {
    $opening = Start-Job -ArgumentList $url -ScriptBlock {
        param([string]$base)
        for ($attempt=0; $attempt -lt 60; $attempt++) {
            try {
                $state = Invoke-RestMethod "$base/api/ready" -TimeoutSec 1 -MaximumRedirection 0 -ErrorAction Stop
                if ($state.ready -eq $true) { Start-Process -FilePath $base; return }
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
    Pop-Location
}
