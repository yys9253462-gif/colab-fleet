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

& {
    Reset-Fixture 0 $true
    $script:hasOptions = $false
    function Update-NexusWSL { $script:hasOptions = $true; $script:status = $false; return 0 }
    Assert-Equal (Initialize-NexusWSL) 3010
    Assert-Equal $script:installed 0
}

$script:systemCalls = 0
function Invoke-NexusSystemSetup($systemTool,$options) {
    Assert-Equal $systemTool (Join-Path ([Environment]::SystemDirectory) 'dism.exe')
    $script:systemCalls++
    Assert-Equal ($options -join ' ') '/Online /Enable-Feature /FeatureName:Microsoft-Windows-Subsystem-Linux /FeatureName:VirtualMachinePlatform /All /NoRestart'
    if ($script:systemCalls -eq 1) { return 3010 }
    return 0
}
Assert-Equal (& $realFeatures) 3010
Assert-Equal $script:systemCalls 1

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

# 四处重启码 1641（ERROR_SUCCESS_REBOOT_INITIATED）须与 3010 同等归一化返回 3010，不误报失败。
Reset-Fixture 0 $false
$script:hasWSL = $false
$script:featureResult = 1641
Assert-Equal (Initialize-NexusWSL) 3010
Assert-Equal $script:installed 0

Reset-Fixture 0 $false
$script:adminResult = 1641
Assert-Equal (Initialize-NexusWSL) 3010
Assert-Equal $script:installed 0

& {
    Reset-Fixture 0 $true
    $script:hasOptions = $false
    function Update-NexusWSL { $script:hasOptions = $true; return 1641 }
    Assert-Equal (Initialize-NexusWSL) 3010
    Assert-Equal $script:installed 0
}

Reset-Fixture 0 $true
$script:installResult = 1641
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

# 两个面板可以在同一秒启动。使用公开的实例编号区分；旧版健康回执继续按时间比对。
& {
    Set-StrictMode -Version Latest
    function New-PanelSample([string]$Instance, [int]$Uptime=20) {
        $fields = @{status='ok'; mode='live'; role='all'; version='sample'
            checked_at='2026-12-12T08:02:00Z'; uptime_sec=$Uptime}
        if ($PSBoundParameters.ContainsKey('Instance')) { $fields.instance_id = $Instance }
        return [pscustomobject]$fields
    }
    $mismatches = [Collections.Generic.List[string]]::new()
    function Check-PanelPair([string]$name, $guest, $hostPanel, [bool]$expected) {
        if ((Test-NexusSamePanel $guest $hostPanel) -ne $expected) { $mismatches.Add($name) }
    }
    $sampleA = New-PanelSample -Instance 'fixture-a'
    $sampleB = New-PanelSample -Instance 'fixture-b'
    $legacy = New-PanelSample
    Check-PanelPair '同秒不同实例' $sampleA $sampleB $false
    Check-PanelPair '同一实例编号' $sampleA (New-PanelSample -Instance 'fixture-a' -Uptime 45) $true
    Check-PanelPair '只有客体有编号' $sampleA $legacy $false
    Check-PanelPair '只有宿主有编号' $legacy $sampleA $false
    Check-PanelPair '空白编号' (New-PanelSample -Instance ' ') (New-PanelSample -Instance ' ') $false
    Check-PanelPair '旧版同一进程' $legacy (New-PanelSample -Uptime 21) $true
    Check-PanelPair '旧版不同进程' $legacy (New-PanelSample -Uptime 40) $false
    foreach ($field in 'status','mode','role','version') {
        $changed = New-PanelSample -Instance 'fixture-a'
        $changed.$field = 'other'
        Check-PanelPair "编号相同但 $field 不符" $sampleA $changed $false
    }
    if ($mismatches.Count) { throw "健康回执实例编号比对不符：$($mismatches -join '、')" }
}

function Get-NetTCPConnection { return [pscustomobject]@{LocalAddress='127.0.0.1'; OwningProcess=11111} }
function Get-Process { return [pscustomobject]@{ProcessName=$script:portOwner} }
$script:portOwner = 'colab-nexus-v2-windows-amd64'
Assert-Equal (Test-NexusForeignListener 8765) $true
$script:portOwner = 'wslrelay'
Assert-Equal (Test-NexusForeignListener 8765) $false

# 只传递合成健康回执，覆盖客体在 Windows 转发等待期间重启的两个方向。
& {
    $script:NexusDistro = '样本 Debian'
    $script:NexusDistroId = '{00000000-0000-0000-0000-000000000059}'
    $state = @{ guestReads=0; hostReads=0; scenario='' }
    function Sample-Panel([bool]$newProcess) {
        [pscustomobject]@{status='ok'; mode='live'; role='all'; version='sample'
            checked_at='2026-12-12T08:02:00Z'; uptime_sec=$(if ($newProcess) { 20 } else { 120 })}
    }
    function Start-Sleep([int]$Milliseconds) {}
    function Test-NexusForeignListener([int]$port) { return $false }
    function Read-NexusWSLCommand([string]$arguments, [switch]$GuestOutput) {
        if ($arguments -eq '--help') { return [pscustomobject]@{ExitCode=0; Text='--distribution-id'} }
        if (-not $GuestOutput -or -not $arguments.Contains("--distribution-id $script:NexusDistroId ") -or
            -not $arguments.EndsWith('http://127.0.0.1:18765/api/health')) { throw '未读取指定发行版和端口的健康状态' }
        $state.guestReads++
        if ($state.scenario -eq '客体重启短暂失联' -and $state.guestReads -eq 1) {
            return [pscustomobject]@{ExitCode=7; Text=''}
        }
        $restarted = $state.hostReads -ge 2 -and $state.scenario -in '已转发到新进程','仍转发到旧进程'
        return [pscustomobject]@{ExitCode=0; Text=((Sample-Panel $restarted) | ConvertTo-Json -Compress)}
    }
    function Read-NexusLoopbackJson([string]$url) {
        if ($url -eq 'http://127.0.0.1:18765/api/health') {
            $state.hostReads++
            return Sample-Panel ($state.scenario -eq '始终是其他面板' -or
                ($state.scenario -eq '转发先错后恢复' -and $state.hostReads -eq 1) -or
                ($state.scenario -eq '已转发到新进程' -and $state.hostReads -ge 2))
        }
        if ($url -ne 'http://127.0.0.1:18765/api/ready') { throw '不应访问其他地址' }
        return [pscustomobject]@{ready=($state.scenario -in '同一健康面板','转发先错后恢复','客体重启短暂失联' -or $state.hostReads -ge 2)}
    }
    $failures = @()
    foreach ($scenario in '同一健康面板','已转发到新进程','转发先错后恢复','客体重启短暂失联','仍转发到旧进程','始终是其他面板') {
        $state.scenario = $scenario
        $state.hostReads = 0
        $state.guestReads = 0
        $reason = ''
        try { Confirm-NexusGuest 18765 } catch { $reason = $_.Exception.Message }
        $expected = $scenario -notin '仍转发到旧进程','始终是其他面板'
        if (($reason -eq '') -ne $expected -or $state.guestReads -eq 0 -or $state.hostReads -eq 0 -or
            ($scenario -eq '同一健康面板' -and $state.guestReads -ne 1) -or
            ($scenario -eq '转发先错后恢复' -and $state.hostReads -ne 2) -or
            ($scenario -eq '始终是其他面板' -and $state.guestReads -gt 2) -or
            ($reason -and $reason -notmatch 'Windows 尚未在端口')) { $failures += $scenario }
    }
    if ($failures.Count) { throw "Windows 转发身份复核结果不符：$($failures -join '、')" }

    # 验证客体探活命令遇超时立即中止（不再空 catch 连续重试 15 次挂死 7.5 分钟，16-WQA-08）。
    $timeoutCalls = 0
    function Read-NexusWSLCommand([string]$arguments, [switch]$GuestOutput) {
        if ($arguments -eq '--help') { return [pscustomobject]@{ExitCode=0; Text='--distribution-id'} }
        $script:timeoutProbeCalls++
        throw '等待 Windows 报告 WSL 状态超时，请稍后重新打开云卡安装入口。'
    }
    function Read-NexusLoopbackJson([string]$url) {
        if ($url.EndsWith('/ready')) { return [pscustomobject]@{ready=$true} }
        return Sample-Panel $false
    }
    $script:timeoutProbeCalls = 0
    $timeoutErr = ''
    try { Confirm-NexusGuest 18765 } catch { $timeoutErr = $_.Exception.Message }
    if ($script:timeoutProbeCalls -ne 1 -or $timeoutErr -notmatch '超时') {
        throw "WSL 客体探活超时未立即收敛中止：calls=$($script:timeoutProbeCalls) err=$timeoutErr"
    }

    # S62：结构化超时判断不依赖中文文案（即使抛出纯英文 TimeoutException 也必须立即收敛，不空转 15 次）。
    function Read-NexusWSLCommand([string]$arguments, [switch]$GuestOutput) {
        if ($arguments -eq '--help') { return [pscustomobject]@{ExitCode=0; Text='--distribution-id'} }
        $script:timeoutProbeCalls++
        throw [System.TimeoutException]::new('wsl guest probe timed out')
    }
    $script:timeoutProbeCalls = 0
    $structTimeoutErr = ''
    try { Confirm-NexusGuest 18765 } catch { $structTimeoutErr = $_.Exception.Message }
    if ($script:timeoutProbeCalls -ne 1 -or $structTimeoutErr -notmatch '超时') {
        throw "S62 结构化超时判断未生效：calls=$($script:timeoutProbeCalls) err=$structTimeoutErr"
    }

    # 验证 Confirm-NexusGuest 整体截止时间生效，不会无限拖延。
    $savedConfirmSec = $script:NexusConfirmTimeoutSec
    $script:NexusConfirmTimeoutSec = 0.05
    try {
        $script:deadlineLoopCalls = 0
        function Read-NexusLoopbackJson([string]$url) {
            $script:deadlineLoopCalls++
            [Threading.Thread]::Sleep(35)
            throw '模拟端口尚未连通'
        }
        $deadlineErr = ''
        try { Confirm-NexusGuest 18765 } catch { $deadlineErr = $_.Exception.Message }
        if (-not $deadlineErr -or $script:deadlineLoopCalls -ge 10) {
            throw "Confirm-NexusGuest 总超时上限未生效：calls=$($script:deadlineLoopCalls) err=$deadlineErr"
        }
    } finally {
        $script:NexusConfirmTimeoutSec = $savedConfirmSec
    }
}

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
        if (args.Length == 1 && args[0] == "--help") { Console.WriteLine("--distribution-id"); return 0; }
        if (Environment.GetEnvironmentVariable("NEXUS_WSL_TEST_HANG") == "1") {
            using (var sr = Console.OpenStandardInput()) {
                byte[] buf = new byte[4096];
                while (sr.Read(buf, 0, buf.Length) > 0) {}
            }
            System.Threading.Thread.Sleep(20000);
            return 0;
        }
        if (Environment.GetEnvironmentVariable("NEXUS_WSL_TEST_LONG_ERR") == "1") {
            Console.OutputEncoding = new System.Text.UTF8Encoding(false);
            using (var sr = Console.OpenStandardInput()) {
                byte[] buf = new byte[4096];
                while (sr.Read(buf, 0, buf.Length) > 0) {}
            }
            Console.WriteLine("NEXUS_WSL_ERROR=超长真实错误详情：" + new string('错', 360));
            return 1;
        }
        if (Environment.GetEnvironmentVariable("NEXUS_WSL_TEST_EARLY_ERR") == "1") {
            Console.OutputEncoding = new System.Text.UTF8Encoding(false);
            Console.WriteLine("NEXUS_WSL_ERROR=客体早退真实根因：缺少 systemd 支持");
            Console.Out.Flush();
            return 1;
        }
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
    $env:NEXUS_WSL_TEST_FAIL = $null
    # S62：超 320 字符 NEXUS_WSL_ERROR= 不得被静默丢弃；客体在写入期早退不得吞掉已入队错误。
    $env:NEXUS_WSL_TEST_LONG_ERR = '1'
    try {
        $longErr = ''
        try { $null = Install-NexusGuest 18765 } catch { $longErr = $_.Exception.Message }
        if ($longErr -notmatch '超长真实错误详情') {
            throw "S62 超 320 字符 NEXUS_WSL_ERROR 被静默吞掉：$longErr"
        }
    } finally { $env:NEXUS_WSL_TEST_LONG_ERR = $null }

    $env:NEXUS_WSL_TEST_EARLY_ERR = '1'
    try {
        $earlyErr = ''
        try { $null = Install-NexusGuest 18765 } catch { $earlyErr = $_.Exception.Message }
        if ($earlyErr -notmatch '客体早退真实根因') {
            throw "S62 客体早退吞掉了已入队的 NEXUS_WSL_ERROR：$earlyErr"
        }
    } finally { $env:NEXUS_WSL_TEST_EARLY_ERR = $null }

    # S62：Read-NexusLoopbackJson 拒绝超 1 MiB 恶意响应体。
    $bigSrv = [Net.Sockets.TcpListener]::new([Net.IPAddress]::Loopback, 0)
    $bigSrv.Start()
    $bigPort = ([Net.IPEndPoint]$bigSrv.LocalEndpoint).Port
    try {
        $rs = [RunspaceFactory]::CreateRunspace()
        $rs.Open()
        $ps = [PowerShell]::Create()
        $ps.Runspace = $rs
        [void]$ps.AddScript({
            param($srv)
            $client = $srv.AcceptTcpClient()
            try {
                $stream = $client.GetStream()
                $buf = New-Object byte[] 1024
                [void]$stream.Read($buf, 0, $buf.Length)
                $body = '{"pad":"' + ('A' * 1200000) + '"}'
                $hdr = [Text.Encoding]::ASCII.GetBytes("HTTP/1.1 200 OK`r`nContent-Type: application/json`r`nContent-Length: $($body.Length)`r`nConnection: close`r`n`r`n")
                $stream.Write($hdr, 0, $hdr.Length)
                $payload = [Text.Encoding]::ASCII.GetBytes($body)
                $stream.Write($payload, 0, $payload.Length)
                $stream.Flush()
            } catch {} finally { $client.Close() }
        }).AddArgument($bigSrv)
        $srvAsync = $ps.BeginInvoke()
        $bigErr = ''
        try { $null = Read-NexusLoopbackJson "http://127.0.0.1:$bigPort/api/health" } catch { $bigErr = $_.Exception.Message }
        try { [void]$ps.EndInvoke($srvAsync) } catch {}
        $ps.Dispose(); $rs.Dispose()
        if ($bigErr -notmatch '上限|过大|超过') {
            throw "S62 Read-NexusLoopbackJson 未限制超 1 MiB 响应体：$bigErr"
        }
    } finally { $bigSrv.Stop() }

    # 验证客体脚本长期无输出时触发空闲超时保护并中止子进程（16-WQA-08）。
    $savedIdleSec = $script:NexusGuestIdleTimeoutSec
    $script:NexusGuestIdleTimeoutSec = 1
    $env:NEXUS_WSL_TEST_HANG = '1'
    try {
        $hangWatch = [Diagnostics.Stopwatch]::StartNew()
        $hangErr = ''
        try { $null = Install-NexusGuest 18765 } catch { $hangErr = $_.Exception.Message }
        if ($hangErr -notmatch '超时' -or $hangWatch.Elapsed.TotalSeconds -gt 8) {
            throw "客体安装挂死未触发空闲超时保护：elapsed=$($hangWatch.Elapsed.TotalSeconds) err=$hangErr"
        }
    } finally {
        $env:NEXUS_WSL_TEST_HANG = $null
        $script:NexusGuestIdleTimeoutSec = $savedIdleSec
    }

    # 验证安装循环并行感知父进程关闭信号（EOF），立即中止挂起中的 wsl.exe 而不必干等 7 秒强杀。
    $env:NEXUS_WSL_TEST_HANG = '1'
    $savedCancel = $script:NexusParentCancel
    $savedReadTask = $script:NexusParentReadTask
    try {
        $script:NexusParentCancel = $false
        $script:NexusParentReadTask = [Threading.Tasks.Task]::FromResult(0)
        $cancelWatch = [Diagnostics.Stopwatch]::StartNew()
        $cancelErr = ''
        $GuiWorker = $true
        try { $null = Invoke-NexusWSLSetup @('--install') } catch { $cancelErr = $_.Exception.Message }
        if ($cancelErr -notmatch '取消' -or $cancelWatch.Elapsed.TotalSeconds -gt 4) {
            throw "Invoke-NexusWSLSetup 未快速感知父进程关闭信号：elapsed=$($cancelWatch.Elapsed.TotalSeconds) err=$cancelErr"
        }
        $script:NexusParentCancel = $false
        $script:NexusParentReadTask = [Threading.Tasks.Task]::FromResult(0)
        $cancelWatch.Restart()
        $cancelErr = ''
        try { $null = Install-NexusGuest 18765 } catch { $cancelErr = $_.Exception.Message }
        if ($cancelErr -notmatch '取消' -or $cancelWatch.Elapsed.TotalSeconds -gt 4) {
            throw "Install-NexusGuest 未快速感知父进程关闭信号：elapsed=$($cancelWatch.Elapsed.TotalSeconds) err=$cancelErr"
        }
    } finally {
        $env:NEXUS_WSL_TEST_HANG = $null
        $script:NexusParentCancel = $savedCancel
        $script:NexusParentReadTask = $savedReadTask
    }
} finally {
    $env:NEXUS_WSL_TEST_SHA = $null
    $env:NEXUS_WSL_TEST_FAIL = $null
    $env:NEXUS_WSL_TEST_HANG = $null
    [IO.File]::Delete($fake)
    [IO.Directory]::Delete($fixtureDir)
}
Write-Host 'Windows 安装流程、重启续跑、权限取消、WSL1、端口冲突、CLI 完成后宿主复核和单次打开回归通过。'
