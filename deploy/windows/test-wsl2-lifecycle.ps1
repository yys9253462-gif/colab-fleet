# 独立测试临时子进程，不调用 WSL、不显示窗口或访问系统安装状态。
$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot 'install-wsl2.ps1')
$src = [IO.File]::ReadAllText((Join-Path $PSScriptRoot 'wsl2-window.ps1'))
$ast = [Management.Automation.Language.Parser]::ParseInput($src, [ref]$null, [ref]$null)
foreach ($func in $ast.FindAll({param($n) $n -is [Management.Automation.Language.FunctionDefinitionAst] -and $n.Name -in 'Close-Launcher','Stop-WindowWorker'}, $false)) {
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
public class DistroSession {
    public static int Main(string[] args) {
        if (args.Length == 1 && args[0] == "--help") { Console.Write("--distribution"); return 0; }
        if (args.Length == 1 && args[0] == "--stuck") { System.Threading.Thread.Sleep(18000); return 0; }
        if (args[args.Length-1] != "/bin/cat") { return 2; }
        Console.OpenStandardInput().ReadByte();
        return 0;
    }
}
'@
    $guest = Start-NexusGuestSession
    try {
        if (-not ($guest.StartInfo.RedirectStandardOutput -and $guest.StartInfo.RedirectStandardError)) { $issues.Add('保活进程继承事件管道') }
        $guest.StandardInput.Close()
        if (-not $guest.WaitForExit(3000) -or $guest.ExitCode -ne 0) { $issues.Add('保活命令不兼容旧发行版') }
    } finally { if (-not $guest.HasExited) { $guest.Kill(); $guest.WaitForExit() }; $guest.Dispose() }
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
    Write-Host '通过：保活管道隔离、旧系统命令、发行版兼容和异常退出回收。'
} finally {
    if ([IO.File]::Exists($fake)) { [IO.File]::Delete($fake) }
    [IO.Directory]::Delete($dir)
}
