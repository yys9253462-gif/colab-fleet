# 在独立进程里操作真实 WPF 窗口，工作进程只播放测试事件。
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName UIAutomationClient,UIAutomationTypes
$directory = [IO.Directory]::CreateDirectory((Join-Path ([IO.Path]::GetTempPath()) ('nexus-window-' + [guid]::NewGuid()))).FullName
$process = $null
$heldLock = $null
function Wait-For($probe) {
    $watch = [Diagnostics.Stopwatch]::StartNew()
    while ($watch.Elapsed.TotalSeconds -lt 18) {
        $value = & $probe
        if ($value) { return $value }
        Start-Sleep -Milliseconds 80
    }
    throw "等待窗口状态超时：$probe"
}
function Find-Control($root, $scope, $property, $value) {
    $condition = [Windows.Automation.PropertyCondition]::new($property, $value)
    return $root.FindFirst($scope, $condition)
}
function Control($id) {
    Find-Control $window ([Windows.Automation.TreeScope]::Descendants) ([Windows.Automation.AutomationElement]::AutomationIdProperty) $id
}
function Click($id) {
    (Control $id).GetCurrentPattern([Windows.Automation.InvokePattern]::Pattern).Invoke()
}
try {
    # 与正在运行的用户安装保持隔离，测试副本只在本次临时目录下申请文件锁。
    $ui = [IO.File]::ReadAllText((Join-Path $PSScriptRoot 'wsl2-window.ps1')).Replace("[Environment]::GetFolderPath('LocalApplicationData')", '$PSScriptRoot')
    [IO.File]::WriteAllText((Join-Path $directory 'wsl2-window.ps1'),$ui,[Text.UTF8Encoding]::new($true))
    $fixture = @'
param([switch]$GuiWorker)
if (-not $GuiWorker) { exit 8 }
[Console]::OutputEncoding = [Text.UTF8Encoding]::new($false)
function Emit($type, $stage, $message, $url='') {
    [Console]::WriteLine('NEXUS_EVENT ' + (@{type=$type;stage=$stage;message=$message;url=$url}|ConvertTo-Json -Compress))
}
if (Test-Path (Join-Path $PSScriptRoot 'restart')) {
    Emit 'restart' 'wsl' '系统组件需要重启'
    exit 3010
}
if (-not (Test-Path (Join-Path $PSScriptRoot 'once'))) {
    [IO.File]::WriteAllText((Join-Path $PSScriptRoot 'once'),'1')
    Emit 'error' 'wsl' '测试连接失败'
    exit 1
}
Emit 'stage' 'wsl' '检查已有的 Linux 环境'
Emit 'stage' 'panel' '正在验证面板'
Emit 'panel' 'panel' '面板可以打开' 'http://127.0.0.1:18765/'
Emit 'stage' 'cli' '正在安装官方 Colab CLI'
Emit 'activity' 'cli' '正在下载 ipython'
[Console]::WriteLine('此行是未经筛选的标准输出')
[Console]::Error.WriteLine('此行是未经筛选的标准错误')
while (-not (Test-Path (Join-Path $PSScriptRoot 'finish'))) { Start-Sleep -Milliseconds 100 }
if (-not (Test-Path (Join-Path $PSScriptRoot 'lost'))) {
    [IO.File]::WriteAllText((Join-Path $PSScriptRoot 'lost'),'1')
    Emit 'error' 'ready' 'Windows 在安装 CLI 后无法连接面板'
    exit 1
}
Emit 'ready' 'ready' '面板和官方 CLI 均已就绪' 'http://127.0.0.1:18765/'
[void][Console]::In.ReadToEnd()
'@
    [IO.File]::WriteAllText((Join-Path $directory 'install-wsl2.ps1'),$fixture,[Text.UTF8Encoding]::new($true))
    $info = [Diagnostics.ProcessStartInfo]::new()
    $info.FileName = Join-Path ([Environment]::SystemDirectory) 'WindowsPowerShell\v1.0\powershell.exe'
    $info.Arguments = '-NoLogo -NoProfile -STA -File "' + (Join-Path $directory 'wsl2-window.ps1') + '"'
    $info.UseShellExecute = $false
    $info.CreateNoWindow = $true
    $process = [Diagnostics.Process]::Start($info)
    $window = Wait-For { Find-Control ([Windows.Automation.AutomationElement]::RootElement) ([Windows.Automation.TreeScope]::Children) ([Windows.Automation.AutomationElement]::ProcessIdProperty) $process.Id }
    Wait-For { (Control 'Action').Current.Name -eq '开始安装或打开' } | Out-Null
    if (Test-Path (Join-Path $directory 'once')) { throw '用户点击前启动了安装' }
    $lockDir = [IO.Directory]::CreateDirectory((Join-Path $directory 'ColabNexus'))
    $heldLock = [IO.File]::Open((Join-Path $lockDir.FullName 'wsl2-install.lock'),'OpenOrCreate','ReadWrite','ReadWrite')
    $heldLock.Lock(0,1)
    Click 'Action'
    Wait-For { (Control 'Heading').Current.Name -eq '已有云卡窗口正在使用' } | Out-Null
    if (Test-Path (Join-Path $directory 'once')) { throw '已有安装时启动了第二个工作进程' }
    $heldLock.Dispose(); $heldLock = $null
    Click 'Action'
    Wait-For { (Control 'Action').Current.Name -eq '重试' -and (Control 'Action').Current.IsEnabled } | Out-Null
    if ((Control 'Message').Current.Name -notmatch '测试连接失败') { throw '错误原因未显示' }
    Click 'Action'
    Wait-For { (Control 'Message').Current.Name -eq '正在下载 ipython' } | Out-Null
    if ((Control 'Elapsed').Current.Name -notmatch '3/4') { throw '当前 CLI 阶段标记不准确' }
    if (-not (Control 'Action').Current.IsEnabled -or (Control 'Action').Current.Name -ne '打开面板') { throw 'CLI 下载期间不能打开已验证的面板' }
    Click 'DetailsToggle'
    $details = (Control 'Details').GetCurrentPattern([Windows.Automation.ValuePattern]::Pattern).Current.Value
    if ($details -notmatch 'ipython' -or $details -match '未经筛选') { throw '进度明细过滤错误' }
    [IO.File]::WriteAllText((Join-Path $directory 'finish'),'1')
    Wait-For { (Control 'Action').Current.Name -eq '重试' -and (Control 'Action').Current.IsEnabled } | Out-Null
    if ((Control 'Message').Current.Name -ne 'Windows 在安装 CLI 后无法连接面板') { throw '面板失联后仍显示过期入口或隐藏了失败原因' }
    Click 'Action'
    Wait-For { (Control 'Heading').Current.Name -eq '云卡面板已就绪' } | Out-Null
    if ((Control 'Elapsed').Current.Name -notmatch '4/4') { throw '完成后停留在旧的阶段标记' }
    $window.GetCurrentPattern([Windows.Automation.WindowPattern]::Pattern).Close()
    if (-not $process.WaitForExit(10000) -or $process.ExitCode -ne 0) { throw '关闭窗口后未能正常释放工作进程' }
    $process.Dispose()
    [IO.File]::WriteAllText((Join-Path $directory 'restart'),'1')
    $process = [Diagnostics.Process]::Start($info)
    $window = Wait-For { Find-Control ([Windows.Automation.AutomationElement]::RootElement) ([Windows.Automation.TreeScope]::Children) ([Windows.Automation.AutomationElement]::ProcessIdProperty) $process.Id }
    Wait-For { (Control 'Action').Current.Name -eq '开始安装或打开' } | Out-Null
    Click 'Action'
    Wait-For { (Control 'Heading').Current.Name -eq '需要重启 Windows' -and (Control 'Action').Current.Name -eq '关闭' } | Out-Null
    Click 'Action'
    if (-not $process.WaitForExit(10000)) { throw '提示重启后窗口未能关闭' }
    Write-Host '图形窗口首屏、已有安装保护、失败重试、后台进度、提前打开、日志过滤、就绪、重启提示与关闭均通过。'
} finally {
    if ($heldLock) { $heldLock.Dispose() }
    [IO.File]::WriteAllText((Join-Path $directory 'finish'),'1')
    if ($process) {
        if (-not $process.HasExited) { $process.Kill(); [void]$process.WaitForExit(5000) }
        $process.Dispose()
    }
    foreach ($file in 'once','finish','lost','restart','wsl2-window.ps1','install-wsl2.ps1') {
        $path = Join-Path $directory $file
        if ([IO.File]::Exists($path)) { [IO.File]::Delete($path) }
    }
    $lockDir = Join-Path $directory 'ColabNexus'
    if ([IO.Directory]::Exists($lockDir)) {
        [IO.File]::Delete((Join-Path $lockDir 'wsl2-install.lock'))
        [IO.Directory]::Delete($lockDir)
    }
    [IO.Directory]::Delete($directory)
}
