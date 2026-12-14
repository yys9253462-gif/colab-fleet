# 独立测试临时子进程，不调用 WSL、不显示窗口或访问系统安装状态。
$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot 'install-wsl2.ps1')
$src = [IO.File]::ReadAllText((Join-Path $PSScriptRoot 'wsl2-window.ps1'))
$ast = [Management.Automation.Language.Parser]::ParseInput($src, [ref]$null, [ref]$null)
foreach ($func in $ast.FindAll({param($n) $n -is [Management.Automation.Language.FunctionDefinitionAst] -and $n.Name -in 'Close-Launcher','Stop-WindowWorker','Start-WindowWorkerProcess'}, $false)) {
    . ([scriptblock]::Create($func.Extent.Text))
}
$issues = [Collections.Generic.List[string]]::new()
$dir = [IO.Directory]::CreateDirectory((Join-Path ([IO.Path]::GetTempPath()) ('nexus-session-' + [Guid]::NewGuid()))).FullName
$fake = Join-Path $dir 'distro.exe'
$script:NexusWSL = $fake
$script:NexusDistro = 'Test'
$script:NexusDistroId = $null
function Release-InstallLock { $script:unlocked = $true }
try {
    Add-Type -OutputAssembly $fake -OutputType ConsoleApplication -TypeDefinition @'
using System;
using System.IO;
using System.Threading;
public class DistroSession {
    public static int Main(string[] args) {
        if (args.Length == 1 && args[0] == "--help") { Console.Write("--distribution"); return 0; }
        if (args.Length == 1 && args[0] == "--stuck") { Thread.Sleep(18000); return 0; }
        if (args.Length == 1 && args[0] == "--bom-then-eof") {
            Stream stdout = Console.OpenStandardOutput();
            byte[] bom = new byte[] { 0xEF, 0xBB, 0xBF };
            stdout.Write(bom, 0, bom.Length);
            stdout.Flush();
            Thread.Sleep(600);
            return 0;
        }
        if (args.Length == 1 && args[0] == "--hold-stdout") {
            Thread.Sleep(5000);
            return 0;
        }
        if (args[args.Length-1] != "/bin/cat") { return 2; }
        int b = Console.OpenStandardInput().ReadByte();
        // 仅允许收到真正 EOF（-1）；若父进程注入了 UTF-8 BOM（0xEF）则返回错误码 9 立即暴露故障。
        return b == -1 ? 0 : 9;
    }
}
'@
    # 显式强制将当前输入编码切为带 BOM 的 UTF-8（CP65001），验证保活进程不会因自动注入 BOM 提前退出。
    $savedEncoding = $null
    try { $savedEncoding = [Console]::InputEncoding; [Console]::InputEncoding = New-Object System.Text.UTF8Encoding($true) } catch {}
    try {
        $guest = Start-NexusGuestSession
        try {
            if (-not ($guest.StartInfo.RedirectStandardOutput -and $guest.StartInfo.RedirectStandardError)) { $issues.Add('保活进程继承事件管道') }
            if ($guest.WaitForExit(250)) { $issues.Add("CP65001 下保活进程在关闭输入前意外退出（退出码 $($guest.ExitCode)）") }
            Stop-NexusGuestSession $guest
        } finally {
            try { if (-not $guest.HasExited) { $guest.Kill(); [void]$guest.WaitForExit(2000) } } catch {}
            try { $guest.Dispose() } catch {}
        }
        # 验证 wsl2-window.ps1 的 Start-WindowWorkerProcess 在 CP65001 下同样零 BOM 注入。
        $winWorkerInfo = [Diagnostics.ProcessStartInfo]::new($fake, '/bin/cat')
        $winWorkerInfo.CreateNoWindow = $true
        $winWorkerInfo.UseShellExecute = $false
        $winWorkerInfo.RedirectStandardInput = $true
        $winWorkerInfo.RedirectStandardOutput = $true
        $winWorkerInfo.RedirectStandardError = $true
        $winWorker = Start-WindowWorkerProcess $winWorkerInfo
        try {
            if ($winWorker.WaitForExit(250)) { $issues.Add("CP65001 下 Start-WindowWorkerProcess 提前退出（退出码 $($winWorker.ExitCode)）") }
            Stop-WindowWorker $winWorker
        } finally {
            try { if (-not $winWorker.HasExited) { $winWorker.Kill(); [void]$winWorker.WaitForExit(2000) } } catch {}
            try { $winWorker.Dispose() } catch {}
        }
    } finally {
        if ($null -ne $savedEncoding) { try { [Console]::InputEncoding = $savedEncoding } catch {} }
    }

    # 验证 Wait-NexusWorkerShutdown 遇到父管道异常断开（IOException）时平滑收口不抛未捕获异常。
    Add-Type -TypeDefinition @'
using System;
using System.IO;
using System.Threading;
using System.Threading.Tasks;
public class BrokenPipeStream : MemoryStream {
    public override Task<int> ReadAsync(byte[] buffer, int offset, int count, CancellationToken cancellationToken) {
        var tcs = new TaskCompletionSource<int>();
        tcs.SetException(new IOException("模拟父进程管道断开"));
        return tcs.Task;
    }
}
'@
    $brokenPipe = New-Object BrokenPipeStream
    try {
        $aliveSession = [pscustomobject]@{ HasExited = $false }
        Wait-NexusWorkerShutdown $brokenPipe $aliveSession 40
    } catch {
        $issues.Add("父管道 IOException 未平滑收口：$($_.Exception.Message)")
    } finally {
        $brokenPipe.Dispose()
    }

    # 验证 Wait-NexusWorkerShutdown 遇到意外前置 3 字节 UTF-8 BOM 时持续保活，直到写端真正关闭返回 0（EOF）才退出。
    $bomInfo = [Diagnostics.ProcessStartInfo]::new($fake, '--bom-then-eof')
    $bomInfo.CreateNoWindow = $true
    $bomInfo.UseShellExecute = $false
    $bomInfo.RedirectStandardOutput = $true
    $bomProc = [Diagnostics.Process]::Start($bomInfo)
    try {
        $mockSession = [pscustomobject]@{ HasExited = $false }
        Wait-NexusWorkerShutdown $bomProc.StandardOutput.BaseStream $mockSession 40
        # 若在收到 3 字节 BOM 后即提前返回，此时远端进程仍在睡眠未关闭管道，WaitForExit(50) 必返回 false。
        if (-not $bomProc.WaitForExit(50)) {
            $issues.Add('保活读取在收到 BOM 字节后未等待 EOF 即提前退出')
        }
    } finally {
        if (-not $bomProc.HasExited) { $bomProc.Kill(); [void]$bomProc.WaitForExit(2000) }
        $bomProc.Dispose()
    }

    # 验证当保活会话异常退出时，Wait-NexusWorkerShutdown 能及时抛出错误而非死等管道。
    $holdInfo = [Diagnostics.ProcessStartInfo]::new($fake, '--hold-stdout')
    $holdInfo.CreateNoWindow = $true
    $holdInfo.UseShellExecute = $false
    $holdInfo.RedirectStandardOutput = $true
    $holdProc = [Diagnostics.Process]::Start($holdInfo)
    try {
        $deadSession = [pscustomobject]@{ HasExited = $true }
        $raised = $false
        try { Wait-NexusWorkerShutdown $holdProc.StandardOutput.BaseStream $deadSession 40 } catch {
            if ($_.Exception.Message -match '会话已结束') { $raised = $true }
        }
        if (-not $raised) { $issues.Add('保活会话提前结束时未抛出终止异常') }
    } finally {
        if (-not $holdProc.HasExited) { $holdProc.Kill(); [void]$holdProc.WaitForExit(2000) }
        $holdProc.Dispose()
    }

    $target = Get-NexusTarget 'Test System' '{00000000-0000-0000-0000-000000000001}'
    if ($target[0] -ne '--distribution' -or $target[1] -ne 'Test System') { $issues.Add('旧 WSL 不支持 --distribution-id') }
    $info = [Diagnostics.ProcessStartInfo]::new($fake, '--stuck')
    $info.CreateNoWindow = $true
    $info.UseShellExecute = $false
    $info.RedirectStandardInput = $true
    $script:unlocked = $false
    $session = @{ Worker=[Diagnostics.Process]::Start($info) }
    $witness = [Diagnostics.Process]::GetProcessById($session.Worker.Id)
    try {
        Close-Launcher
        if (-not $witness.HasExited -or -not $script:unlocked) { $issues.Add('关闭时工作进程残留或未释放锁') }
    } finally { if (-not $witness.HasExited) { $witness.Kill(); $witness.WaitForExit() }; $witness.Dispose() }
    if ($issues.Count -ne 0) { throw ($issues -join '；') }
    Write-Host '通过：保活管道隔离、CP65001 无 BOM 传输与 EOF 判停、旧系统命令、发行版兼容和异常退出回收。'
} finally {
    if ([IO.File]::Exists($fake)) { [IO.File]::Delete($fake) }
    [IO.Directory]::Delete($dir)
}
