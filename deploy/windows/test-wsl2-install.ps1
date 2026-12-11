# 测试仅模拟系统调用，无需管理员和 WSL。
$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot 'install-wsl2.ps1')
$realFeatures = ${function:Enable-NexusWindowsFeatures}

function Assert-Equal($actual, $expected) {
    if ([string]$actual -cne [string]$expected) { throw "期望 [$expected]，实际 [$actual]" }
}
function Reset-Fixture($version, $status) {
    $script:distroVersion = $version
    $script:status = $status
    $script:elevated = 0
    $script:installed = 0
    $script:adminResult = 0
    $script:installResult = 0
    $script:hasWSL = $true
    $script:hasOptions = $true
    $script:featureRequests = 0
    $script:featureResult = 3010
    $script:updateRequests = 0
}
function Get-NexusRegistrations {
    if ($script:distroVersion) {
        [pscustomobject]@{Name='Ubuntu-24.04'; Version=$script:distroVersion; State=1; Default=$true; Flavor='ubuntu'}
    }
}
function Get-NexusRunningDistros { 'Ubuntu-24.04' }
function Get-NexusGuestKind($name) { 'ready' }
function Test-NexusWSLStatus { $script:status }
function Test-NexusWSLExecutable { $script:hasWSL }
function Test-NexusInstallOptions { $script:hasOptions }
function Enable-NexusWindowsFeatures { $script:featureRequests++; if ($script:featureResult -eq 0) { $script:hasWSL = $true }; $script:featureResult }
function Update-NexusWSL { $script:updateRequests++; $script:hasOptions = $true; return 0 }
function Install-NexusWSLPlatform {
    $script:elevated++
    if ($script:adminResult -eq 1223) { throw '管理员授权已取消' }
    $script:status = $true
    $script:adminResult
}
function Install-NexusUbuntu {
    $script:installed++
    if ($script:installResult -eq 0) { $script:distroVersion = 2 }
    $script:installResult
}

Reset-Fixture 2 $true
Assert-Equal (Initialize-NexusWSL) 0
Assert-Equal $script:elevated 0
Assert-Equal $script:installed 0

Reset-Fixture 0 $false
$script:hasWSL = $false
$plan = Show-NexusWSLPlan 6>&1 | Out-String
if ($plan -notmatch 'DISM') { throw '预检未说明如何启用缺失的系统组件' }
Assert-Equal $script:featureRequests 0
Assert-Equal (Initialize-NexusWSL) 3010
Assert-Equal $script:featureRequests 1
Assert-Equal $script:installed 0
Assert-Equal $script:elevated 0
$script:hasWSL = $true
$script:status = $true
Assert-Equal (Initialize-NexusWSL) 0
Assert-Equal $script:featureRequests 1
Assert-Equal $script:installed 1

Reset-Fixture 0 $true
$script:hasWSL = $false
$script:featureResult = 0
Assert-Equal (Initialize-NexusWSL) 0
Assert-Equal $script:featureRequests 1
Assert-Equal $script:installed 1

Reset-Fixture 0 $true
$script:hasOptions = $false
Assert-Equal (Initialize-NexusWSL) 0
Assert-Equal $script:updateRequests 1
Assert-Equal $script:installed 1

$script:systemCalls = 0
function Invoke-NexusSystemSetup($systemTool,$options) {
    Assert-Equal $systemTool (Join-Path ([Environment]::SystemDirectory) 'dism.exe')
    $feature = @('Microsoft-Windows-Subsystem-Linux','VirtualMachinePlatform')[$script:systemCalls++]
    Assert-Equal ($options -join ' ') "/Online /Enable-Feature /FeatureName:$feature /All /NoRestart"
    if ($script:systemCalls -eq 1) { return 3010 }
    return 0
}
Assert-Equal (& $realFeatures) 3010
Assert-Equal $script:systemCalls 2

Reset-Fixture 0 $false
Assert-Equal (Initialize-NexusWSL) 0
Assert-Equal $script:elevated 1
Assert-Equal $script:installed 1

Reset-Fixture 0 $true
Assert-Equal (Initialize-NexusWSL) 0
Assert-Equal $script:elevated 0
Assert-Equal $script:installed 1

Reset-Fixture 0 $false
$script:adminResult = 3010
Assert-Equal (Initialize-NexusWSL) 3010
Assert-Equal $script:installed 0

Reset-Fixture 0 $true
$script:installResult = 3010
Assert-Equal (Initialize-NexusWSL) 3010

Reset-Fixture 0 $false
$script:adminResult = 1223
try { Initialize-NexusWSL; throw '应提示取消' } catch {
    if ($_.Exception.Message -notmatch '授权已取消') { throw }
}
Assert-Equal $script:installed 0

Reset-Fixture 1 $true
try { Initialize-NexusWSL; throw '应报告 WSL1' } catch {
    if ($_.Exception.Message -notmatch 'WSL1') { throw }
}
Assert-Equal $script:elevated 0
Assert-Equal $script:installed 0

$first = [pscustomobject]@{status='ok'; version='2.1.6'; role='all'; mode='live'; uptime_sec=12; checked_at='2026-12-11T11:00:12Z'}
$second = [pscustomobject]@{status='ok'; version='2.1.6'; role='all'; mode='live'; uptime_sec=16; checked_at='2026-12-11T11:00:16Z'}
Assert-Equal (Test-NexusSamePanel $first $second) $true
$second.uptime_sec = 56
Assert-Equal (Test-NexusSamePanel $first $second) $false
$second.uptime_sec = 16
$second.mode = 'simulation'
Assert-Equal (Test-NexusSamePanel $first $second) $false

function Get-NetTCPConnection { return [pscustomobject]@{LocalAddress='127.0.0.1'; OwningProcess=11111} }
function Get-Process { return [pscustomobject]@{ProcessName=$script:portOwner} }
$script:portOwner = 'colab-nexus-v2-windows-amd64'
Assert-Equal (Test-NexusForeignListener 8765) $true
$script:portOwner = 'wslrelay'
Assert-Equal (Test-NexusForeignListener 8765) $false

$listener = [Net.Sockets.TcpListener]::new([Net.IPAddress]::Loopback,8765)
try {
    $bound = $false
    try { $listener.Start(); $bound = $true } catch [Net.Sockets.SocketException] {}
    $selected = Get-NexusPreferredPort
    if ($selected -lt 1024 -or $selected -gt 65535 -or $selected -eq 8765) { throw '未避开 Windows 端口冲突' }
} finally { if ($bound) { $listener.Stop() } }

# 用本地替身检验真实 PowerShell 5.1 到本机进程的参数、标准输入编码和退出码处理。
$fixtureDir = Join-Path ([IO.Path]::GetTempPath()) ('nexus-wsl-test-' + [Guid]::NewGuid().ToString('N'))
[void][IO.Directory]::CreateDirectory($fixtureDir)
$fake = Join-Path $fixtureDir 'fixture.exe'
try {
    Add-Type -OutputAssembly $fake -OutputType ConsoleApplication -TypeDefinition @'
using System;
using System.IO;
using System.Security.Cryptography;
public class WslFixture {
    public static int Main(string[] args) {
        if (args.Length != 11 || args[0] != "--distribution-id" || args[1] != "{62eba968-439b-42e5-9d53-9b01d7633276}" ||
            String.Join(" ", args, 2, 9) != "--user root --cd / --exec /bin/bash -s -- 18765") return 2;
        using (SHA256 sha = SHA256.Create()) {
            string hash = BitConverter.ToString(sha.ComputeHash(Console.OpenStandardInput()));
            if (hash != Environment.GetEnvironmentVariable("NEXUS_WSL_TEST_SHA")) return 3;
        }
        Console.WriteLine("NEXUS_WSL_PANEL=18765");
        Console.WriteLine("NEXUS_WSL_ACTION=cli-install");
        Console.WriteLine("NEXUS_WSL_PACKAGE=test_wheel");
        Console.WriteLine("NEXUS_WSL_FILE=download|test_wheel|4.9 MB");
        Console.WriteLine("NEXUS_WSL_FILE=cache|test_wheel|");
        Console.WriteLine("NEXUS_WSL_ACTION=cli-unpack");
        Console.WriteLine("unused raw dependency output");
        Console.WriteLine("NEXUS_WSL_READY=18765");
        return Environment.GetEnvironmentVariable("NEXUS_WSL_TEST_FAIL") == "1" ? 4 : 0;
    }
}
'@
    $script:NexusWSL = $fake
    $script:NexusDistro = '我的 Ubuntu'
    $script:NexusDistroId = '{62eba968-439b-42e5-9d53-9b01d7633276}'
    $utf8 = [Text.UTF8Encoding]::new($false)
    $expected = [IO.File]::ReadAllText((Join-Path $PSScriptRoot 'install-wsl2-guest.sh'), $utf8).Replace("`r`n", "`n")
    $sha = [Security.Cryptography.SHA256]::Create()
    try { $env:NEXUS_WSL_TEST_SHA = [BitConverter]::ToString($sha.ComputeHash($utf8.GetBytes($expected))) } finally { $sha.Dispose() }
    $script:events = @()
    $script:messages = @()
    $script:verifiedPort = 0
    function Confirm-NexusGuest([int]$port) { $script:verifiedPort = $port }
    function Write-NexusEvent($type,$stage,$message,$url) {
        if ($type -eq 'panel' -and $script:verifiedPort -ne 18765) { throw '过早公布未经宿主核验的面板' }
        $script:events += $type
        $script:messages += $message
    }
    $GuiWorker = $true
    Assert-Equal (Install-NexusGuest 18765) 18765
    Assert-Equal $script:verifiedPort 18765
    Assert-Equal ($script:events -join ' ') 'panel stage activity activity activity activity stage'
    Assert-Equal $script:messages[3] '正在下载 test_wheel（4.9 MB）'
    Assert-Equal $script:messages[4] '使用本地缓存 test_wheel'
    Assert-Equal $script:messages[5] '下载已完成，正在安装 Python 依赖。'
    $script:events = @()
    $script:verifyAttempts = 0
    function Confirm-NexusGuest([int]$port) {
        if (++$script:verifyAttempts -eq 1) { throw '首次转发尚未准备好' }
    }
    Assert-Equal (Install-NexusGuest 18765) 18765
    Assert-Equal $script:verifyAttempts 2
    Assert-Equal (@($script:events -eq 'panel').Count) 1

    # 本地假进程报告 CLI 完成。模拟用户已打开面板，随后 Windows 回环失联或继续正常。
    $GuiWorker = $false
    function Start-Process([string]$FilePath) { $script:openedUrls += $FilePath }
    function Confirm-NexusGuest([int]$port) {
        Assert-Equal $port 18765
        $script:verifyAttempts++
        if ($script:verifyAttempts -eq 2) {
            Assert-Equal $script:messages[-2] '下载已完成，正在安装 Python 依赖。'
            Assert-Equal $script:messages[-1] '正在核对 Windows 是否仍能访问云卡面板。'
            if ($script:failFinal) { throw '模拟：CLI 安装完成后 Windows 已无法访问面板' }
        }
    }
    foreach ($script:failFinal in @($true, $false)) {
        $script:openedUrls = @()
        $script:events = @()
        $script:messages = @()
        $script:verifyAttempts = 0
        $reason = ''
        try { $resultPort = Install-NexusGuest 18765 } catch { $reason = $_.Exception.Message }
        if ($script:failFinal) {
            if (-not $reason) { throw '面板提前开放后已失联，安装器仍然返回就绪端口' }
            Assert-Equal $reason '模拟：CLI 安装完成后 Windows 已无法访问面板'
        } else {
            Assert-Equal $reason ''
            Assert-Equal $resultPort 18765
        }
        Assert-Equal $script:verifyAttempts 2
        Assert-Equal (@($script:events -eq 'panel').Count) 1
        Assert-Equal ($script:openedUrls -join ' ') 'http://127.0.0.1:18765/'
    }
    $env:NEXUS_WSL_TEST_FAIL = '1'
    try { Install-NexusGuest 18765; throw '子进程错误未传递' } catch {
        if ($_.Exception.Message -notmatch '退出码 4') { throw }
    }
} finally {
    $env:NEXUS_WSL_TEST_SHA = $null
    $env:NEXUS_WSL_TEST_FAIL = $null
    [IO.File]::Delete($fake)
    [IO.Directory]::Delete($fixtureDir)
}
Write-Host 'Windows 安装流程、重启续跑、权限取消、WSL1、端口冲突、CLI 完成后宿主复核和单次打开回归通过。'
