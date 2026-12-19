#Requires -Version 5.1
<#
.SYNOPSIS
    星穹算力台二代（colab-nexus-v2）跨平台单二进制发布构建脚本。
.DESCRIPTION
    一步完成：导出最新 OpenAPI 3.1 契约 -> 生成前端强类型 -> 强类型校验与生产打包
    -> 交叉编译 Windows amd64、Linux amd64、Linux arm64 静态单二进制（启用 with_quic,with_utls）
    -> 创建 Windows 统一图形启动器压缩包并输出 SHA256SUMS.txt 校验和清单。
#>
[CmdletBinding()]
param(
    [string]$Version = "",
    [string]$OutputDir = "dist",
    [switch]$SkipOpenAPI,
    [switch]$SkipWeb,
    [switch]$PublicRelease,
    [switch]$DryRun
)

Set-StrictMode -Version Latest
$ErrorActionPreference = "Stop"

$RepoRoot = (Resolve-Path (Join-Path $PSScriptRoot "..")).Path
$WebDir = Join-Path $RepoRoot "web"
$rawDistPath = if ([System.IO.Path]::IsPathRooted($OutputDir)) { $OutputDir } else { Join-Path $RepoRoot $OutputDir }
$DistPath = [System.IO.Path]::GetFullPath($rawDistPath)
if ($DistPath -notmatch '^[A-Za-z]:\\$') {
    $DistPath = $DistPath.TrimEnd('\', '/')
}
$BuildTags = "with_quic,with_utls"
$BuildTime = (Get-Date).ToUniversalTime().ToString("yyyy-MM-ddTHH:mm:ssZ")

function Write-Stage {
    param([string]$Message)
    Write-Host "`n[星穹发布] $Message" -ForegroundColor Cyan
}

function Assert-CommandExists {
    param([string]$CommandName, [string]$Hint)
    if (-not (Get-Command $CommandName -ErrorAction SilentlyContinue)) {
        throw "未检测到必需工具「$CommandName」，请先安装后再试（$Hint）"
    }
}

function Invoke-Checked {
    param(
        [string]$WorkDir,
        [string]$FilePath,
        [string[]]$Arguments,
        [hashtable]$ExtraEnv = @{}
    )
    $display = "$FilePath $($Arguments -join ' ')"
    if ($DryRun) {
        Write-Host "  [演练模式] ($WorkDir) $display" -ForegroundColor DarkGray
        return
    }
    Write-Host "  -> $display" -ForegroundColor Gray

    $savedEnv = @{}
    foreach ($k in $ExtraEnv.Keys) {
        $savedEnv[$k] = [System.Environment]::GetEnvironmentVariable($k, "Process")
        [System.Environment]::SetEnvironmentVariable($k, [string]$ExtraEnv[$k], "Process")
    }

    $command = Get-Command $FilePath -ErrorAction Stop
    Push-Location $WorkDir
    $prevErrorAction = $ErrorActionPreference
    try {
        $ErrorActionPreference = "Continue"
        $global:LASTEXITCODE = 0
        & $command @Arguments
        $exitCode = $LASTEXITCODE
        if ($exitCode -ne 0) {
            throw "命令执行失败（退出码 $exitCode）：$display"
        }
    } finally {
        $ErrorActionPreference = $prevErrorAction
        Pop-Location
        foreach ($k in $ExtraEnv.Keys) {
            [System.Environment]::SetEnvironmentVariable($k, $savedEnv[$k], "Process")
        }
    }
}

function Invoke-GitCapture {
    param([string[]]$Arguments)
    $gitCmd = Get-Command git -ErrorAction Stop
    $prevErrorAction = $ErrorActionPreference
    try {
        $ErrorActionPreference = "Continue"
        $global:LASTEXITCODE = 0
        $output = & $gitCmd -C $RepoRoot @Arguments
        return [pscustomobject]@{
            ExitCode = $LASTEXITCODE
            Output   = @($output)
        }
    } finally {
        $ErrorActionPreference = $prevErrorAction
    }
}

function Assert-CleanGitWorkTree {
    param([string]$FailureMessage)
    $status = Invoke-GitCapture -Arguments @("status", "--porcelain", "--untracked-files=normal")
    # PowerShell 5.1 严格模式下空结果是 $null，没有 Count 属性，须包成数组。
    $hasDirty = @($status.Output | Where-Object { -not [string]::IsNullOrWhiteSpace([string]$_) }).Count -gt 0
    if ($status.ExitCode -ne 0 -or $hasDirty) {
        throw $FailureMessage
    }
}

function Read-SourceArchiveEntryBytes {
    param([string]$ZipPath, [string]$EntryPath)
    Add-Type -AssemblyName System.IO.Compression
    Add-Type -AssemblyName System.IO.Compression.FileSystem
    $archive = [System.IO.Compression.ZipFile]::OpenRead($ZipPath)
    try {
        $entry = $archive.GetEntry($EntryPath)
        if ($null -eq $entry) {
            throw "源码归档缺少必需文件：$EntryPath"
        }
        $stream = $entry.Open()
        $mem = New-Object System.IO.MemoryStream
        try {
            $stream.CopyTo($mem)
            return $mem.ToArray()
        } finally {
            $mem.Dispose()
            $stream.Dispose()
        }
    } finally {
        $archive.Dispose()
    }
}

function Assert-Python311 {
    Assert-CommandExists -CommandName "python" -Hint "公开发行需 Python 3.11+ 生成第三方许可及源码归档"
    if ($DryRun) { return }
    $prevErrorAction = $ErrorActionPreference
    try {
        $ErrorActionPreference = "Continue"
        $global:LASTEXITCODE = 0
        & python -I -c "import sys; sys.exit(0 if sys.version_info >= (3, 11) else 1)" 2>$null
        if ($LASTEXITCODE -ne 0) {
            throw "公开发行需要 Python 3.11 或更高版本（依赖 hashlib.file_digest 等标准库接口）。"
        }
    } finally {
        $ErrorActionPreference = $prevErrorAction
    }
}

function Write-FileAtomicBytes {
    param([string]$TargetPath, [byte[]]$Bytes)
    $dir = Split-Path -Parent $TargetPath
    $tmpPath = Join-Path $dir (".atomic-" + [guid]::NewGuid().ToString("N") + ".tmp")
    try {
        [System.IO.File]::WriteAllBytes($tmpPath, $Bytes)
        Move-Item -LiteralPath $tmpPath -Destination $TargetPath -Force
    } finally {
        if (Test-Path -LiteralPath $tmpPath) {
            Remove-Item -LiteralPath $tmpPath -Force -ErrorAction SilentlyContinue
        }
    }
}

function Assert-PureLfNoBom {
    param([byte[]]$Bytes, [string]$FileName)
    if ($Bytes.Length -ge 3 -and $Bytes[0] -eq 0xEF -and $Bytes[1] -eq 0xBB -and $Bytes[2] -eq 0xBF) {
        throw "Linux 独立附件包含 UTF-8 BOM：$FileName"
    }
    if ([Array]::IndexOf($Bytes, [byte]0x0D) -ge 0) {
        throw "Linux 独立附件包含 CR/CRLF 换行符：$FileName"
    }
}

function Resolve-ReleaseVersion {
    param([string]$InputVersion)
    if (-not [string]::IsNullOrWhiteSpace($InputVersion)) {
        $label = $InputVersion.Trim()
        if ($label -cmatch '^v?([0-9]+\.[0-9]+\.[0-9]+)$') { return 'v' + $Matches[1] }
        return $label
    }
    if ((Test-Path -LiteralPath (Join-Path $RepoRoot ".git")) -and (Get-Command git -ErrorAction SilentlyContinue)) {
        Push-Location $RepoRoot
        $prevErrorAction = $ErrorActionPreference
        try {
            $ErrorActionPreference = "Continue"
            $global:LASTEXITCODE = 0
            $tag = & git describe --tags --always --dirty 2>$null
            if ($LASTEXITCODE -eq 0 -and -not [string]::IsNullOrWhiteSpace([string]$tag)) {
                return ([string]$tag).Trim()
            }
        } catch {
            # 无可用 Git 标签或仓库状态异常时回退默认开发版本，交由后续门禁统一提示。
        } finally {
            $ErrorActionPreference = $prevErrorAction
            Pop-Location
        }
    }
    return "2.0.0-alpha.1"
}

function Write-SHA256Sums {
    param([string]$Dir, [string[]]$Files)
    $lines = New-Object System.Collections.Generic.List[string]
    foreach ($relName in $Files) {
        $fullPath = Join-Path $Dir $relName
        if ($DryRun) {
            $lines.Add("0000000000000000000000000000000000000000000000000000000000000000  $relName")
            continue
        }
        if (-not (Test-Path -LiteralPath $fullPath)) {
            throw "生成校验和失败，找不到产物文件：$fullPath"
        }
        $hashObj = Get-FileHash -LiteralPath $fullPath -Algorithm SHA256
        $lines.Add("$($hashObj.Hash.ToLowerInvariant())  $relName")
    }
    $sumFile = Join-Path $Dir "SHA256SUMS.txt"
    if ($DryRun) {
        Write-Host "  [演练模式] 将写入校验和清单：$sumFile" -ForegroundColor DarkGray
        return
    }
    $utf8NoBom = New-Object System.Text.UTF8Encoding($false)
    $content = ($lines -join "`n") + "`n"
    [System.IO.File]::WriteAllText($sumFile, $content, $utf8NoBom)
    Write-Host "  已生成校验和清单：$sumFile" -ForegroundColor Green
    foreach ($ln in $lines) {
        Write-Host "    $ln" -ForegroundColor DarkGreen
    }
}

function Write-WindowsPackage {
    param([string]$Dir, [string]$Archive, [string]$SourceZip = "", [string]$SourcePrefix = "")
    if ($DryRun) {
        Write-Host "  [演练模式] 将打包 Windows 统一图形启动器：$Archive"
        return
    }
    Add-Type -AssemblyName System.IO.Compression
    Add-Type -AssemblyName System.IO.Compression.FileSystem
    $binary = "colab-nexus-v2-windows-amd64.exe"
    $entries = [ordered]@{
        $binary = @{ Kind = "file"; Path = (Join-Path $Dir $binary) }
    }
    if ($PublicRelease -and -not [string]::IsNullOrWhiteSpace($SourceZip)) {
        $entries["使用说明.txt"] = @{ Kind = "zip"; Entry = ($SourcePrefix + "deploy/windows/使用说明.txt") }
        $entries["LICENSE"] = @{ Kind = "zip"; Entry = ($SourcePrefix + "LICENSE") }
    } else {
        $entries["使用说明.txt"] = @{ Kind = "file"; Path = (Join-Path $RepoRoot "deploy/windows/使用说明.txt") }
        $entries["LICENSE"] = @{ Kind = "file"; Path = (Join-Path $RepoRoot "LICENSE") }
    }
    if ($PublicRelease) {
        $entries["THIRD-PARTY-NOTICES.txt"] = @{ Kind = "file"; Path = (Join-Path $Dir "THIRD-PARTY-NOTICES.txt") }
    }
    $temporary = Join-Path $Dir ("windows-" + [guid]::NewGuid().ToString("N") + ".tmp")
    try {
        $stream = [IO.File]::Open($temporary, [IO.FileMode]::CreateNew)
        try {
            $zip = [IO.Compression.ZipArchive]::new($stream, [IO.Compression.ZipArchiveMode]::Create, $true, [Text.Encoding]::UTF8)
            try {
                foreach ($name in $entries.Keys) {
                    $spec = $entries[$name]
                    $entry = $zip.CreateEntry($name, [IO.Compression.CompressionLevel]::Optimal)
                    $entry.LastWriteTime = [DateTimeOffset]::new(2000, 1, 1, 0, 0, 0, [TimeSpan]::Zero)
                    if ($spec.Kind -eq "zip") {
                        $bytes = Read-SourceArchiveEntryBytes -ZipPath $SourceZip -EntryPath $spec.Entry
                        $content = $entry.Open()
                        try { $content.Write($bytes, 0, $bytes.Length) } finally { $content.Dispose() }
                    } else {
                        $inputFile = [IO.File]::OpenRead($spec.Path)
                        try {
                            $content = $entry.Open()
                            try { $inputFile.CopyTo($content) } finally { $content.Dispose() }
                        } finally { $inputFile.Dispose() }
                    }
                }
            } finally { $zip.Dispose() }
        } finally { $stream.Dispose() }
        Move-Item -LiteralPath $temporary -Destination (Join-Path $Dir $Archive) -Force
    } finally {
        if (Test-Path -LiteralPath $temporary) { Remove-Item -LiteralPath $temporary }
    }
}

# ==================== 主构建流程 ====================
if ($PublicRelease -and $SkipWeb) {
    throw "公开发行（-PublicRelease）禁止使用 -SkipWeb，避免将本地过期的 web/dist 编入正式发行包。"
}
if ($PublicRelease -and $SkipOpenAPI) {
    throw "公开发行（-PublicRelease）禁止使用 -SkipOpenAPI，避免将过期的 OpenAPI 契约与前端类型编入正式发行包。"
}
$repoRootNorm = $RepoRoot.TrimEnd('\', '/')
if ($DistPath.Equals($repoRootNorm, [System.StringComparison]::OrdinalIgnoreCase)) {
    throw "输出目录（-OutputDir）禁止指向仓库根目录，请指定独立目录（如 dist 或仓库外路径）。"
}
$repoPrefix = $repoRootNorm + '\'
if ($DistPath.StartsWith($repoPrefix, [System.StringComparison]::OrdinalIgnoreCase)) {
    $relOut = $DistPath.Substring($repoPrefix.Length)
    $topDir = ($relOut -split '[\\/]')[0].ToLowerInvariant()
    if ($topDir -in @("cmd", "internal", "web", "deploy", "scripts", "docs", ".git")) {
        throw "输出目录（-OutputDir）禁止落入源码树目录「$topDir」内，请改用独立目录（如 dist 或仓库外路径）。"
    }
}
if (-not $DryRun -and (Test-Path -LiteralPath (Join-Path $DistPath "colab-nexus-v2-windows-wsl2-amd64.exe"))) {
    throw "输出目录还保留旧版独立云卡安装器，请用 -OutputDir 指定新的发行目录。"
}
$ResolvedVersion = Resolve-ReleaseVersion -InputVersion $Version
if ($PublicRelease) {
    if ($ResolvedVersion -cnotmatch '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$') {
        throw '公开发行版本须为 v主版本.次版本.修订号，例如 v2.2.23。'
    }
    $pkgPath = Join-Path $WebDir "package.json"
    if (-not (Test-Path -LiteralPath $pkgPath)) {
        throw "找不到前端清单文件：$pkgPath"
    }
    $pkgJson = [System.IO.File]::ReadAllText($pkgPath, [System.Text.Encoding]::UTF8) | ConvertFrom-Json
    $expectedWebVersion = $ResolvedVersion.TrimStart('v')
    if ([string]$pkgJson.version -cne $expectedWebVersion) {
        throw "前端 web/package.json 版本号（$($pkgJson.version)）与公开发行版本（$expectedWebVersion）不一致，请先同步更新并提交。"
    }
}
Write-Stage "开始星穹算力台二代跨平台发布（版本=$ResolvedVersion，时间=$BuildTime，标签=$BuildTags）"

$sourceRef = "HEAD"
if ($PublicRelease -and -not $DryRun) {
    if ((Test-Path -LiteralPath $DistPath) -and (Get-ChildItem -LiteralPath $DistPath -Force | Select-Object -First 1)) {
        throw '公开发行请指定空的输出目录，避免混入历史文件。'
    }
    if (Test-Path -LiteralPath (Join-Path $RepoRoot ".git")) {
        Assert-CommandExists -CommandName "git" -Hint "公开发行需确认源码对应的 Git 提交"
        $rev = Invoke-GitCapture -Arguments @("rev-parse", "--verify", "HEAD^{commit}")
        if ($rev.ExitCode -ne 0 -or $rev.Output.Count -eq 0) { throw "无法确认公开工作树的构建提交" }
        $sourceRef = ([string]$rev.Output[0]).Trim()
        Assert-CleanGitWorkTree -FailureMessage '公开工作树存在未提交改动、行尾变化或未跟踪文件，请先清理并提交后再构建公开发行包。'
    } elseif ([string]::IsNullOrWhiteSpace($Version)) {
        throw "从无 Git 的标签源码构建公开发行包时，请用 -Version 指定该标签"
    }
}

Assert-CommandExists -CommandName "go" -Hint "需要 Go 1.26+"
if (-not $SkipOpenAPI -or -not $SkipWeb) {
    Assert-CommandExists -CommandName "pnpm" -Hint "需要 pnpm 10/11 与 Node 22+"
    if ($PublicRelease -or -not (Test-Path -LiteralPath (Join-Path $WebDir "node_modules"))) {
        Invoke-Checked -WorkDir $WebDir -FilePath "pnpm" -Arguments @("install", "--frozen-lockfile", "--ignore-scripts", "--prefer-offline")
    }
}

# 步骤 1：导出 OpenAPI 3.1 契约并自动刷新前端强类型定义
if (-not $SkipOpenAPI) {
    Write-Stage "步骤 1/4：导出后端 OpenAPI 3.1 契约并生成前端强类型"
    Invoke-Checked -WorkDir $RepoRoot -FilePath "go" -Arguments @(
        "run", "-tags", $BuildTags, "./cmd/colab-nexus", "openapi",
        "--out", "web/src/shared/api/openapi.json"
    )
    Invoke-Checked -WorkDir $WebDir -FilePath "pnpm" -Arguments @("run", "gen:api")
    if ($PublicRelease -and -not $DryRun -and (Test-Path -LiteralPath (Join-Path $RepoRoot ".git"))) {
        Assert-CleanGitWorkTree -FailureMessage '步骤 1 刷新 OpenAPI 契约或前端类型后工作树产生变更，请先核对并提交契约变更后再执行公开发行构建。'
    }
} else {
    Write-Stage "步骤 1/4：已按参数跳过 OpenAPI 导出"
}

# 步骤 2：前端强类型检查与生产构建（产物自动编译期内嵌进 Go 单二进制）
if (-not $SkipWeb) {
    Write-Stage "步骤 2/4：执行 Vue 3 强类型检查与生产资源打包"
    Invoke-Checked -WorkDir $WebDir -FilePath "pnpm" -Arguments @("run", "typecheck")
    Invoke-Checked -WorkDir $WebDir -FilePath "pnpm" -Arguments @("run", "build")
    if ($PublicRelease -and -not $DryRun -and (Test-Path -LiteralPath (Join-Path $RepoRoot ".git"))) {
        Assert-CleanGitWorkTree -FailureMessage '步骤 2 前端构建后工作树产生意外变更，请先核对并保持工作树干净后再执行公开发行构建。'
    }
} else {
    Write-Stage "步骤 2/4：已按参数跳过前端构建（沿用现有 web/dist）"
}

# 步骤 3：三平台静态单二进制交叉编译（CGO_ENABLED=0 + with_quic,with_utls）
Write-Stage "步骤 3/4：三平台静态单二进制交叉编译"
if (-not $DryRun -and -not (Test-Path -LiteralPath $DistPath)) {
    New-Item -ItemType Directory -Path $DistPath -Force | Out-Null
}

# 先核对并归档干净源码。自定义输出目录可能位于仓库内，写入二进制后将出现未跟踪文件。
$projectSource = "colab-fleet-source.zip"
$sourceZipPath = Join-Path $DistPath $projectSource
$sourceZipPrefix = "colab-fleet-" + $ResolvedVersion.TrimStart('v') + "/"
if ($PublicRelease) {
    Assert-Python311
    Invoke-Checked -WorkDir $RepoRoot -FilePath "python" -Arguments @(
        "-I", "-B", "-X", "utf8", "scripts/export-public-source.py", $sourceZipPath,
        "--ref", $sourceRef, "--release-zip", $ResolvedVersion
    ) -ExtraEnv @{
        "PYTHONUTF8"       = "1"
        "PYTHONIOENCODING" = "utf-8"
    }
}
$ldFlags = "-s -w -X github.com/yys9253462-gif/colab-nexus-v2/internal/core.Version=$ResolvedVersion -X github.com/yys9253462-gif/colab-nexus-v2/internal/core.BuildTime=$BuildTime"
$targets = @(
    @{ OS = "windows"; Arch = "amd64"; File = "colab-nexus-v2-windows-amd64.exe" },
    @{ OS = "linux";   Arch = "amd64"; File = "colab-nexus-v2-linux-amd64" },
    @{ OS = "linux";   Arch = "arm64"; File = "colab-nexus-v2-linux-arm64" }
)

$builtFiles = New-Object System.Collections.Generic.List[string]
$vcsFlags = @()
if ($PublicRelease) { $vcsFlags = @("-buildvcs=false") }
foreach ($t in $targets) {
    $outFile = Join-Path $DistPath $t.File
    Write-Host "  目标平台：$($t.OS)/$($t.Arch) -> $($t.File)" -ForegroundColor Yellow
    $flags = $ldFlags
    if ($t.OS -eq "windows") { $flags += " -H=windowsgui" }
    $buildArgs = @("build") + $vcsFlags + @(
        "-trimpath",
        "-tags", $BuildTags,
        "-ldflags", $flags,
        "-o", $outFile,
        "./cmd/colab-nexus"
    )
    Invoke-Checked -WorkDir $RepoRoot -FilePath "go" -Arguments $buildArgs -ExtraEnv @{
        "CGO_ENABLED" = "0"
        "GOOS"        = $t.OS
        "GOARCH"      = $t.Arch
    }
    $builtFiles.Add($t.File)
}

# 步骤 4：桌面包固定文件清单，避免将本机数据或配置一起发布。
Write-Stage "步骤 4/4：打包 Windows 统一图形启动器并计算发布产物 SHA-256 校验和"
if ($PublicRelease) {
    $builtFiles.Add($projectSource)
    Invoke-Checked -WorkDir $RepoRoot -FilePath "python" -Arguments @(
        "-I", "-B", "-X", "utf8", "scripts/package-third-party.py", $DistPath
    ) -ExtraEnv @{
        "PYTHONUTF8"       = "1"
        "PYTHONIOENCODING" = "utf-8"
    }
    if (-not $DryRun) {
        foreach ($entrySh in @("install.sh", "i", "scripts/start.sh", "deploy/windows/install-wsl2-guest.sh")) {
            $shBytes = Read-SourceArchiveEntryBytes -ZipPath $sourceZipPath -EntryPath ($sourceZipPrefix + $entrySh)
            Assert-PureLfNoBom -Bytes $shBytes -FileName $entrySh
        }
        foreach ($entryPs in @("deploy/windows/install-wsl2.ps1", "deploy/windows/wsl2-window.ps1", "scripts/build-release.ps1", "scripts/start.ps1")) {
            $psBytes = Read-SourceArchiveEntryBytes -ZipPath $sourceZipPath -EntryPath ($sourceZipPrefix + $entryPs)
            if ($psBytes.Length -lt 3 -or $psBytes[0] -ne 0xEF -or $psBytes[1] -ne 0xBB -or $psBytes[2] -ne 0xBF) {
                throw "PowerShell 脚本缺少 UTF-8 BOM：$entryPs"
            }
        }
    }
    foreach ($name in @("LICENSE", "install.sh")) {
        if (-not $DryRun) {
            $entryBytes = Read-SourceArchiveEntryBytes -ZipPath $sourceZipPath -EntryPath ($sourceZipPrefix + $name)
            if ($name -eq "install.sh") {
                Assert-PureLfNoBom -Bytes $entryBytes -FileName $name
            }
            Write-FileAtomicBytes -TargetPath (Join-Path $DistPath $name) -Bytes $entryBytes
        }
        $builtFiles.Add($name)
    }
    $builtFiles.Add("THIRD-PARTY-NOTICES.txt")
    $builtFiles.Add("colab-nexus-v2-third-party-sources.zip")
}
$windowsArchive = "colab-nexus-v2-windows-amd64.zip"
Write-WindowsPackage -Dir $DistPath -Archive $windowsArchive -SourceZip $sourceZipPath -SourcePrefix $sourceZipPrefix
$builtFiles.Add($windowsArchive)
Write-SHA256Sums -Dir $DistPath -Files $builtFiles.ToArray()

Write-Stage "发布打包全部完成！输出目录：$DistPath"
