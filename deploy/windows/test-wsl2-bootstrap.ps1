# 仅调用临时替身和合成注册表。禁止启动真实 WSL、DISM 或管理员进程。
$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot 'install-wsl2.ps1')
$script:NexusWSL = Join-Path $PSScriptRoot 'no-real-wsl.exe'
$script:failures = @()
function Assert-BootCase([string]$name,[scriptblock]$test) {
    try { & $test; Write-Host "通过 $name" }
    catch { $script:failures += $name; Write-Host "失败 $name $($_.Exception.Message)" }
}
function Require-True([bool]$ok,[string]$why) { if (!$ok) { throw $why } }
function Invoke-NexusSystemSetup { throw '禁止真实安装系统组件' }
function Invoke-NexusWSLSetup { throw '禁止真实更新或安装发行版' }
function Get-NexusRegistrations {}
function Test-NexusWSLExecutable { $true }
function Write-NexusEvent {}
function Start-Sleep {}
$dir = Join-Path ([IO.Path]::GetTempPath()) ('nexus-bootstrap-' + [guid]::NewGuid().ToString('N'))
$null = [IO.Directory]::CreateDirectory($dir)
$exe = Join-Path $dir 'install-fixture.exe'
try {
    Add-Type -OutputAssembly $exe -OutputType ConsoleApplication -TypeDefinition @'
using System;
using System.Text;
using System.Threading;
public class BootstrapFixture {
    public static int Main(string[] args) {
        if (args.Length != 1) return 10;
        if (args[0] == "--status") { Thread.Sleep(35000); return 1; }
        if (args[0] != "--help") return 11;
        var utf8 = Environment.GetEnvironmentVariable("NEXUS_FIXTURE_FORMAT") == "utf8";
        var bytes = (utf8 ? (Encoding)new UTF8Encoding(false) : Encoding.Unicode).GetBytes(
           "    --install [选项]\r\n        --version <版本>\r\n        --no-launch\r\n        --web-download\r\n    --list\r\n");
        Console.OpenStandardOutput().Write(bytes,0,bytes.Length);
        return 0;
    }
}
'@
    $script:NexusWSL = $exe
    foreach ($format in 'utf8','utf16') {
        $env:NEXUS_FIXTURE_FORMAT = $format
        Assert-BootCase "WSL 帮助输出 $format" {
            Require-True (Test-NexusInstallOptions) '可用的 --no-launch、--version 被判为缺失'
        }
    }
    Assert-BootCase '干净系统占位程序超时后仍可进入系统安装' {
        function Install-NexusWSLPlatform { return 3010 }
        Require-True ((Initialize-NexusWSL) -eq 3010) '没有进入组件安装'
    }
} finally {
    $env:NEXUS_FIXTURE_FORMAT = $null
    $script:NexusWSL = Join-Path $PSScriptRoot 'no-real-wsl.exe'
    [IO.File]::Delete($exe)
    [IO.Directory]::Delete($dir)
}

function Read-NexusWSLCommand([string]$arguments) {
    if ($arguments -ne '--help') {throw "不应调用 $arguments"}
    return [pscustomobject]@{ExitCode=0; Text="    --install [选项]`n        --version <版本>`n        --no-launch`n        --web-download`n    --update`n        --web-download`n    --list"}
}
function Test-NexusWSLStatus { return $true }
function New-BootRecord([int]$state=1) {
    [pscustomobject]@{ Name='Ubuntu-24.04'; Id='{00000000-0000-0000-0000-000000000077}'; Version=2; State=$state; Default=$true; Flavor='ubuntu' }
}

Assert-BootCase '安装成功后允许注册信息延迟出现' {
    $s = @{ calls=0; reads=0 }
    function Get-NexusRegistrations {
        if ($s.calls -eq 0) { return }
        $s.reads++
        if ($s.reads -eq 2) { New-BootRecord 3 }
        if ($s.reads -ge 3) { New-BootRecord }
    }
    function Invoke-NexusWSLSetup { $s.calls++; return 0 }
    Require-True ((Initialize-NexusWSL) -eq 0 -and $s.calls -eq 1 -and $s.reads -ge 3) '注册尚未完成或重复下载'
}
Assert-BootCase '商店失败自动改用官方在线源' {
    $s = @{ calls=@() }
    function Get-NexusRegistrations { if ($s.calls.Count -eq 2) {New-BootRecord} }
    function Invoke-NexusWSLSetup([string[]]$options) {
        $s.calls += ($options -join ' ')
        if ($options -contains '--web-download') { return 0 }
        return -2147012889
    }
    Require-True ((Initialize-NexusWSL) -eq 0) '未完成安装'
    Require-True ($s.calls.Count -eq 2 -and $s.calls[1] -match '--web-download') '没有切换来源'
    foreach ($argsLine in $s.calls) {
        Require-True ($argsLine -match '--distribution Ubuntu-24.04 --version 2 --no-launch') '丢失 WSL2 或非交互安装选项'
    }
}
Assert-BootCase 'WSL 更新失败切换来源' {
    $s = @{ calls=@() }
    function Invoke-NexusWSLSetup([string[]]$options) {
        $s.calls += ($options -join ' ')
        if ($options -contains '--web-download') { return 0 }
        return -2147012889
    }
    Require-True ((Update-NexusWSL) -eq 0 -and $s.calls[1] -eq '--update --web-download') '更新未能切换来源'
}
Assert-BootCase '取消、待重启或已有注册记录不重新安装' {
    foreach ($code in @(1223,3010,-2147023673,1)) {
        $s = @{ count=0 }
        function Invoke-NexusWSLSetup { $s.count++; return $code }
        function Get-NexusRegistrations { if ($code -eq 1 -and $s.count) {New-BootRecord 3} }
        try { $null=Initialize-NexusWSL } catch {}
        Require-True ($s.count -eq 1) "不应重试 $code"
    }
}
Assert-BootCase '不支持在线源时不使用未知参数' {
    function Read-NexusWSLCommand { [pscustomobject]@{ExitCode=0; Text="    --install`n        --version`n        --no-launch`n    --update`n        --web-download"} }
    $s = @{ count=0 }
    function Invoke-NexusWSLSetup { $s.count++; return -2147012889 }
    try { $null=Initialize-NexusWSL } catch {}
    Require-True ($s.count -eq 1) '把更新命令的选项误用于安装'
}
Assert-BootCase '首次启用 WSL 时商店连接失败可切换在线源' {
    function Read-NexusWSLCommand { [pscustomobject]@{ExitCode=0; Text="    --install`n        --no-distribution`n        --web-download`n    --update"} }
    $s = @{ calls=@() }
    function Invoke-NexusSystemSetup($systemTool,[string[]]$options) {
        $s.calls += ($options -join ' ')
        if ($options -contains '--web-download') { return 0 }
        return 0x80072EE7
    }
    $result = Install-NexusWSLPlatform
    Require-True ($result -eq 0 -and $s.calls.Count -eq 2 -and $s.calls[1] -eq '--install --no-distribution --web-download') 'WSL 组件未切换下载渠道'
}
Assert-BootCase '管理员取消或平台不兼容时不再弹出管理员窗口' {
    function Read-NexusWSLCommand { [pscustomobject]@{ExitCode=0; Text="    --install`n        --no-distribution`n        --web-download"} }
    foreach ($failure in 3010,1223,1602,0x800704c7,0x80370102,0x80070005,1) {
        $s = @{ count=0 }
        function Invoke-NexusSystemSetup { $s.count++; return $failure }
        $result = Install-NexusWSLPlatform
        Require-True ($result -eq $failure -and $s.count -eq 1) "管理员命令不应重复 $failure"
    }
}
Assert-BootCase '缺少 NetTCPIP 模块时仍验证两端实例，拒绝未知或不匹配的进程' {
    function Get-NetTCPConnection { throw [System.Management.Automation.CommandNotFoundException]::new('fixture') }
    $s = @{ guest='same'; hostId='same' }
    function Read-NexusLoopbackJson([string]$url) {
        if ($url.EndsWith('/ready')) { return [pscustomobject]@{ready=$true} }
        return [pscustomobject]@{status='ok'; mode='live'; version='test'; role='all'; instance_id=$s.hostId}
    }
    function Read-NexusWSLCommand {
        return [pscustomobject]@{ExitCode=0;Text=(@{status='ok';mode='live';version='test';role='all';instance_id=$s.guest} | ConvertTo-Json -Compress)}
    }
    Confirm-NexusGuest 18765
    foreach ($other in 'another','') {
        $s.guest=$other
        $blocked=$false
        try { Confirm-NexusGuest 18765 } catch { $blocked=$true }
        Require-True $blocked '不应打开不匹配或缺少实例编号的地址'
    }
    function Read-NexusLoopbackJson([string]$url) {
        if ($url.EndsWith('/ready')) { return [pscustomobject]@{ready=$true} }
        return [pscustomobject]@{status='ok'; mode='live'; version='test'; role='all'; checked_at='2026-01-01T01:00:00Z'; uptime_sec=12}
    }
    function Read-NexusWSLCommand {
        return [pscustomobject]@{ExitCode=0;Text=(@{status='ok';mode='live';version='test';role='all';checked_at='2026-01-01T01:00:00Z';uptime_sec=12}|ConvertTo-Json -Compress)}
    }
    $blocked=$false
    try { Confirm-NexusGuest 18765 } catch { $blocked=$true }
    Require-True $blocked '缺少监听检查时不应只比较时间'
}
if ($script:failures.Count) {throw "首装回归未通过 $($script:failures -join '、')"}
