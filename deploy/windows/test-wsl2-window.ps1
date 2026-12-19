# 仅在内存中创建 WPF 控件，工作进程、浏览器、状态目录全部隔离，不打开桌面窗口。
param([string]$PreviewDir)
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName PresentationFramework,PresentationCore,WindowsBase
$source = [IO.File]::ReadAllText((Join-Path $PSScriptRoot 'wsl2-window.ps1'))
if (-not $source.Contains('$window.Add_Loaded(')) { throw '窗口必须在加载时自动检查，无需点击开始。' }
if (-not $source.Contains('$MyInvocation.InvocationName')) { throw '缺少窗口的隔离测试入口' }
$directory = [IO.Directory]::CreateDirectory((Join-Path ([IO.Path]::GetTempPath()) ('nexus-window-' + [guid]::NewGuid()))).FullName
$utf8 = [Text.UTF8Encoding]::new($true)
$uiFile = Join-Path $directory 'wsl2-window.ps1'
$stub = Join-Path $directory 'install-wsl2.ps1'
$opened = [Collections.Generic.List[string]]::new()
$heldLock = $null
function Wait-For($probe) {
    $watch = [Diagnostics.Stopwatch]::StartNew()
    while ($watch.Elapsed.TotalSeconds -lt 12) {
        Update-Window
        if (& $probe) { return }
        Start-Sleep -Milliseconds 50
    }
    throw "等待状态超时 $probe"
}
function Click([string]$id) {
    if (-not $controls[$id].IsEnabled) { throw "控件未启用 $id" }
    $controls[$id].RaiseEvent([Windows.RoutedEventArgs]::new([Windows.Controls.Button]::ClickEvent))
}
function Show-Sample([string]$file) {
    if (-not $PreviewDir) { return }
    $width = [int]$window.Width
    $height = [int]$window.Height
    $grid = $window.Content
    $grid.Measure([Windows.Size]::new($width,$height))
    $grid.Arrange([Windows.Rect]::new(0,0,$width,$height))
    $grid.UpdateLayout()
    $bitmap = [Windows.Media.Imaging.RenderTargetBitmap]::new($width,$height,96,96,[Windows.Media.PixelFormats]::Pbgra32)
    $bitmap.Render($grid)
    $encoder = [Windows.Media.Imaging.PngBitmapEncoder]::new()
    $encoder.Frames.Add([Windows.Media.Imaging.BitmapFrame]::Create($bitmap))
    $stream = [IO.File]::Create((Join-Path $PreviewDir ($file+'.png')))
    try { $encoder.Save($stream) } finally { $stream.Dispose() }
}
function Trigger-Loaded {
    $window.RaiseEvent([Windows.RoutedEventArgs]::new([Windows.FrameworkElement]::LoadedEvent))
}
$savedLocalAppDataEnv = $env:LOCALAPPDATA
$env:LOCALAPPDATA = $directory
try {
    $ui = $source.Replace("[Environment]::GetFolderPath('LocalApplicationData')", '$PSScriptRoot')
    if ($ui -eq $source) { throw '无法确认测试窗口使用独立目录' }
    [IO.File]::WriteAllText($uiFile,$ui,$utf8)
    $fixture = @'
param([switch]$GuiWorker)
if (-not $GuiWorker) { exit 8 }
[Console]::OutputEncoding = [Text.UTF8Encoding]::new($false)
function Emit($type, $stage, $message, $url='') {
    [Console]::WriteLine('NEXUS_EVENT ' + (@{type=$type;stage=$stage;message=$message;url=$url}|ConvertTo-Json -Compress))
}
if (Test-Path (Join-Path $PSScriptRoot 'restart')) {
    Emit 'restart' 'wsl' '需要系统重启'
    exit 3010
}
if (-not (Test-Path (Join-Path $PSScriptRoot 'once'))) {
    [IO.File]::WriteAllText((Join-Path $PSScriptRoot 'once'),'1')
    Emit 'error' 'wsl' '测试连接失败'
    exit 1
}
Emit 'stage' 'wsl' '已找到原有 Ubuntu'
Emit 'stage' 'panel' '正在验证面板'
Emit 'panel' 'panel' '不应打开' 'http://example.invalid/'
if (-not (Test-Path (Join-Path $PSScriptRoot 'lost'))) {
    Emit 'panel' 'panel' '面板已就绪' 'http://127.0.0.1:18765/'
    Emit 'panel' 'panel' '重复回执' 'http://127.0.0.1:18765/'
    Emit 'stage' 'cli' '正在安装官方 Colab CLI'
    Emit 'activity' 'cli' '正在处理依赖 ipython'
    [Console]::WriteLine('未经筛选的输出')
    [Console]::Error.WriteLine('未经筛选的错误')
    while (-not (Test-Path (Join-Path $PSScriptRoot 'finish'))) { Start-Sleep -Milliseconds 70 }
    [IO.File]::WriteAllText((Join-Path $PSScriptRoot 'lost'),'1')
    Emit 'error' 'ready' '面板连通失败'
    exit 1
}
Emit 'ready' 'ready' '云卡面板已就绪' 'http://127.0.0.1:18765/'
Emit 'ready' 'ready' '重复就绪' 'http://127.0.0.1:18765/'
[void][Console]::OpenStandardInput().ReadByte()
'@
    [IO.File]::WriteAllText($stub,$fixture,$utf8)
    . $uiFile
    function Start-Process { param([string]$FilePath) $opened.Add($FilePath) }
    $lockDir = [IO.Directory]::CreateDirectory((Join-Path $directory 'ColabNexus'))
    $heldLock = [IO.File]::Open((Join-Path $lockDir.FullName 'wsl2-install.lock'),'OpenOrCreate','ReadWrite','ReadWrite')
    $heldLock.Lock(0,1)
    Trigger-Loaded
    if ($session.Mode -ne 'failed' -or (Test-Path (Join-Path $directory 'once'))) { throw '未保护旧版安装锁' }
    $heldLock.Dispose(); $heldLock = $null
    # 新一轮双击模拟，不以按键启动。
    . $uiFile
    Trigger-Loaded
    if (-not $session.Worker) { throw '打开窗口没有自动检测' }
    $pid1 = $session.Worker.Id
    Trigger-Loaded
    if ($session.Worker.Id -ne $pid1) { throw '重复加载启动了第二个工作进程' }
    Wait-For { $session.Mode -eq 'failed' -and -not $session.Worker }
    if ($controls.Message.Text -notmatch '测试连接失败') { throw '未显示可读的错误提示' }
    Click 'Action'
    Wait-For { $controls.Message.Text -match 'ipython' }
    if ($controls.Elapsed.Text -notmatch '3/4' -or $opened.Count -ne 1 -or $opened[0] -cne 'http://127.0.0.1:18765/') {
        throw '未在已验证的面板可用时自动打开一次'
    }
    if (-not $controls.Action.IsEnabled -or $controls.Action.Content -ne '打开面板') { throw '补齐依赖期间无法重新打开面板' }
    Show-Sample 'working'
    Click 'DetailsToggle'
    if ($controls.Details.Text -notmatch 'ipython' -or $controls.Details.Text -match '未经筛选') { throw '进度明细过滤错误' }
    Click 'DetailsToggle'
    [IO.File]::WriteAllText((Join-Path $directory 'finish'),'1')
    Wait-For { $session.Mode -eq 'failed' -and -not $session.Worker }
    if ($session.Url -or $controls.Message.Text -ne '面板连通失败') { throw '连接失败时仍显示失效入口' }
    Click 'Action'
    Wait-For { $session.Mode -eq 'ready' }
    if ($opened.Count -ne 2 -or $controls.Elapsed.Text -notmatch '4/4') { throw '缺少 panel 事件时未在 ready 自动打开，或弹了两次' }
    Show-Sample 'ready'
    $activePID = $session.Worker.Id
    if (-not (Request-ExistingWindow (Get-WindowSignal $lockDir.FullName))) { throw '再次双击没有通知已有窗口' }
    Update-Window
    if ($opened.Count -ne 3 -or $session.Worker.Id -ne $activePID) { throw '未复用已就绪的窗口' }
    function Start-Process { throw '模拟没有默认浏览器' }
    Click 'Action'
    if (-not $session.OpenFailed -or $controls.PanelLink.Visibility -ne 'Visible') { throw '浏览器失败后必须仍能复制地址' }
    function Start-Process { param([string]$FilePath) $opened.Add($FilePath) }
    Click 'Action'
    if ($opened.Count -ne 4 -or $controls.Message.Text -match '无法打开') { throw '手动重开成功后应恢复就绪提示' }
    Close-Launcher
    if ($session.Worker -or $session.Lock) { throw '未释放工作进程或安装锁' }
    [IO.File]::WriteAllText((Join-Path $directory 'restart'),'1')
    . $uiFile
    Trigger-Loaded
    Wait-For { $session.Mode -eq 'restart' -and -not $session.Worker }
    if ($controls.Action.Content -ne '关闭') { throw '重启说明错误' }
    Show-Sample 'restart'
    # Windows PowerShell 的组策略可能在加载安装脚本之前终止工作进程。
    [IO.File]::WriteAllText($stub, "exit 1", $utf8)
    . $uiFile
    Trigger-Loaded
    Wait-For { $session.Mode -eq 'failed' -and -not $session.Worker }
    if ($session.Lock -or -not $controls.Action.IsEnabled -or $controls.Message.Text -notmatch 'PowerShell' -or
        $controls.Message.Text -notmatch '策略' -or $controls.Heading.Text -match '会话已结束') {
        throw '未收到任何进度的工作进程异常退出时，应提示检查 PowerShell 和脚本策略并允许重试'
    }
    $savedDataDirEnv = $env:COLAB_NEXUS_DATA_DIR
    $env:COLAB_NEXUS_DATA_DIR = ''
    try {
        . $uiFile -NativeAddress 'http://127.0.0.1:17654/'
        Trigger-Loaded
        if ($session.Worker -or $opened.Count -ne 5 -or $opened[4] -ne 'http://127.0.0.1:17654/') { throw '原生入口意外触发云卡检查' }
        Show-Sample 'native'
        $nativeSession = $session
        . $uiFile
        Trigger-Loaded
        if ($session.Worker -or $session.Mode -ne 'forwarded' -or -not $nativeSession.Wake.WaitOne(0)) {
            throw '原生面板已打开时无参数双击必须唤醒原窗口，不能进入安装流程'
        }
        $nativeSession.Wake.Dispose()

        # 验证不同数据目录派生独立唤醒事件名，不会跨目录误唤醒（16-WQA-09）。
        $dirA = Join-Path $directory 'data-a'
        $dirB = Join-Path $directory 'data-b'
        if ((Get-NativeWindowSignal $dirA) -ceq (Get-NativeWindowSignal $dirB)) {
            throw '不同数据目录派生的原生唤醒事件名发生冲突'
        }
        . $uiFile -NativeAddress 'http://127.0.0.1:17655/' -NoAutoOpen -DataDir $dirA
        Trigger-Loaded
        $nativeSessionA = $session
        . $uiFile -NativeAddress 'http://127.0.0.1:17656/' -NoAutoOpen -DataDir $dirB
        Trigger-Loaded
        $nativeSessionB = $session
        try {
            if (-not (Request-ExistingWindow (Get-NativeWindowSignal $dirA))) { throw '自定义数据目录 A 唤醒失败' }
            if (-not $nativeSessionA.Wake.WaitOne(0) -or $nativeSessionB.Wake.WaitOne(0)) {
                throw '唤醒数据目录 A 时错误触发了数据目录 B 的唤醒事件'
            }
        } finally {
            $nativeSessionA.Wake.Dispose()
            $nativeSessionB.Wake.Dispose()
        }

        . $uiFile -NativeAddress 'http://127.0.0.1:17654/' -NoAutoOpen
        Trigger-Loaded
        if ($session.Worker -or $opened.Count -ne 5 -or $session.Mode -ne 'native') { throw '升级后应只恢复原生状态窗口' }
        Click 'Action'
        if ($opened.Count -ne 6) { throw '更新窗口无法手动打开面板' }
        $session.Wake.Dispose()

        # 验证仅覆写 %LOCALAPPDATA% 时 Get-NativeSignalDirectory 与 Get-NativeWindowSignal 自动跟随（对齐 os.UserCacheDir）。
        $customLocal = Join-Path $directory 'portable-local'
        $env:LOCALAPPDATA = $customLocal
        try {
            $expectedData = [IO.Path]::GetFullPath((Join-Path (Join-Path $customLocal 'ColabNexus') 'data'))
            if ((Get-NativeSignalDirectory '') -cne $expectedData) {
                throw "覆写 LOCALAPPDATA 后默认数据目录未对齐：实际 $(Get-NativeSignalDirectory '') 期望 $expectedData"
            }
            if ((Get-NativeWindowSignal '') -cne (Get-NativeWindowSignal $expectedData)) {
                throw '覆写 LOCALAPPDATA 后默认原生唤醒事件与显式 DataDir 不一致'
            }
        } finally {
            $env:LOCALAPPDATA = $directory
        }

        # 验证 working 阶段弹窗确认前暂停 DispatcherTimer，且若期间状态已变为 ready 则取消关窗并不覆写状态。
        foreach ($f in 'once','finish','lost','restart') {
            $p = Join-Path $directory $f
            if ([IO.File]::Exists($p)) { [IO.File]::Delete($p) }
        }
        [IO.File]::WriteAllText($stub, $fixture, $utf8)
        [IO.File]::WriteAllText((Join-Path $directory 'once'), '1')
        . $uiFile
        function Start-Process { param([string]$FilePath) $opened.Add($FilePath) }
        $script:windowTimer = [Windows.Threading.DispatcherTimer]::new()
        $script:windowTimer.Interval = [TimeSpan]::FromSeconds(10)
        $script:windowTimer.Start()
        Trigger-Loaded
        Wait-For { $session.Mode -eq 'working' -and $session.Worker -and $controls.Message.Text -match 'ipython' }
        $script:timerPausedDuringDialog = $false
        function Confirm-CancelWorkingClose {
            $script:timerPausedDuringDialog = -not $script:windowTimer.IsEnabled
            return $false
        }
        $denyArgs = [ComponentModel.CancelEventArgs]::new($false)
        $closingMethod = [Windows.Window].GetMethod('OnClosing', [Reflection.BindingFlags]'Instance,NonPublic')
        $closingMethod.Invoke($window, @($denyArgs))
        if (-not $script:timerPausedDuringDialog -or -not $script:windowTimer.IsEnabled) {
            throw 'working 弹窗确认期间未暂停定时器，或取消后未恢复定时器'
        }
        if (-not $denyArgs.Cancel -or $session.Mode -ne 'working' -or -not $session.Worker -or $session.Worker.HasExited) {
            throw 'working 阶段用户取消关窗确认后，应继续保留窗口和工作进程'
        }
        # 模拟确认框期间后台状态已转为 ready：即使返回 Yes，也不得覆写 ready 状态或强制关窗。
        function Confirm-CancelWorkingClose {
            $session.Mode = 'ready'
            return $true
        }
        $readyRaceArgs = [ComponentModel.CancelEventArgs]::new($false)
        $closingMethod.Invoke($window, @($readyRaceArgs))
        if (-not $readyRaceArgs.Cancel -or $session.Mode -ne 'ready' -or -not $script:windowTimer.IsEnabled) {
            throw '弹窗期间状态转为 ready 后仍被错误取消或强制关闭'
        }
        $session.Mode = 'working'
        function Confirm-CancelWorkingClose { return $true }
        $allowArgs = [ComponentModel.CancelEventArgs]::new($false)
        $closingMethod.Invoke($window, @($allowArgs))
        if ($allowArgs.Cancel -or $session.Mode -ne 'cancelled') {
            throw 'working 阶段用户确认关闭后，窗口不应再强制拦截关闭'
        }
        $script:windowTimer.Stop()
        $workerId = $session.Worker.Id
        Close-Launcher
        if ($session.Worker -or $session.Lock) { throw 'working 阶段用户确认关窗后未清理工作进程或安装锁' }
        if (Get-Process -Id $workerId -ErrorAction SilentlyContinue) { throw 'working 阶段确认关窗后工作进程仍残留' }

        # S62：Receive-Progress 扩展凭据脱敏必须拦截 api_key / cookie / hf_ / ghp_ 等敏感字样。
        foreach ($secretMsg in @(
            '请求失败 api_key=my_secret_value_1234',
            '鉴权失败 cookie=sessionid_abc123',
            ('令牌泄漏 ' + 'hf_' + '1234567890abcdef1234'),
            ('仓库令牌 ' + 'ghp_' + '1234567890abcdef1234')
        )) {
            $evtLine = 'NEXUS_EVENT ' + (@{type='error'; stage='panel'; message=$secretMsg} | ConvertTo-Json -Compress)
            Receive-Progress $evtLine
            if ($controls.Message.Text -match 'my_secret_value|sessionid_abc123|1234567890abcdef') {
                throw "S62 窗口进度脱敏遗漏敏感凭据：$($controls.Message.Text)"
            }
        }

        # S62：Update-Window 管道读取抛出 IOException 时不得穿透 DispatcherTimer 导致未处理崩溃。
        $faultSource = [Threading.Tasks.TaskCompletionSource[string]]::new()
        $faultSource.SetException([IO.IOException]::new('模拟管道中断'))
        $psi = [Diagnostics.ProcessStartInfo]::new((Join-Path ([Environment]::SystemDirectory) 'WindowsPowerShell\v1.0\powershell.exe'), '-NoProfile -Command exit 0')
        $psi.UseShellExecute = $false; $psi.CreateNoWindow = $true
        $dummyProc = [Diagnostics.Process]::Start($psi)
        [void]$dummyProc.WaitForExit(5000)
        $session.Worker = $dummyProc
        $session.NextLine = $faultSource.Task
        $session.ReceivedProgress = $true
        $session.Mode = 'working'
        try {
            Update-Window
        } catch {
            throw "S62 Update-Window 吞错保护缺失，管道 IOException 穿透崩溃：$($_.Exception.Message)"
        }
        if ($null -ne $session.NextLine) {
            throw 'S62 管道异常后未清空 NextLine'
        }

        # 验证 Start-WindowWorkerProcess 绑定 Win32 Job Object：强制回收父工作进程时同步终止孙进程树无孤儿残留。
        $grandChildPidFile = Join-Path $directory 'grandchild.pid'
        $treeScript = @"
param([switch]`$GuiWorker)
`$child = Start-Process -FilePath (Join-Path ([Environment]::SystemDirectory) 'WindowsPowerShell\v1.0\powershell.exe') -ArgumentList '-NoLogo','-NoProfile','-Command','Start-Sleep -Seconds 60' -WindowStyle Hidden -PassThru
[IO.File]::WriteAllText('$($grandChildPidFile.Replace("'","''"))', [string]`$child.Id)
Start-Sleep -Seconds 60
"@
        [IO.File]::WriteAllText($stub, $treeScript, $utf8)
        $treeInfo = [Diagnostics.ProcessStartInfo]::new()
        $treeInfo.FileName = Join-Path ([Environment]::SystemDirectory) 'WindowsPowerShell\v1.0\powershell.exe'
        $treeInfo.Arguments = '-NoLogo -NoProfile -NonInteractive -ExecutionPolicy RemoteSigned -File "' + $stub + '" -GuiWorker'
        $treeInfo.UseShellExecute = $false; $treeInfo.CreateNoWindow = $true
        $treeInfo.RedirectStandardInput = $true; $treeInfo.RedirectStandardOutput = $true; $treeInfo.RedirectStandardError = $true
        $treeWorker = Start-WindowWorkerProcess $treeInfo
        $grandChildId = 0
        try {
            $watch = [Diagnostics.Stopwatch]::StartNew()
            while ($watch.Elapsed.TotalSeconds -lt 10 -and -not (Test-Path -LiteralPath $grandChildPidFile)) {
                Start-Sleep -Milliseconds 50
            }
            if (-not (Test-Path -LiteralPath $grandChildPidFile)) { throw '测试孙进程未能启动' }
            $grandChildId = [int]([IO.File]::ReadAllText($grandChildPidFile).Trim())
            if (-not (Get-Process -Id $grandChildId -ErrorAction SilentlyContinue)) { throw '测试孙进程未处于运行态' }
            Stop-WindowWorker $treeWorker
            Start-Sleep -Milliseconds 200
            if (Get-Process -Id $grandChildId -ErrorAction SilentlyContinue) {
                throw "取消关窗回收工作进程后孙进程（PID=$grandChildId）仍滞留后台成孤儿"
            }
        } finally {
            if ($grandChildId -gt 0) {
                $leftover = Get-Process -Id $grandChildId -ErrorAction SilentlyContinue
                if ($leftover) { try { $leftover.Kill() } catch {} }
            }
            if ([IO.File]::Exists($grandChildPidFile)) { [IO.File]::Delete($grandChildPidFile) }
        }
    } finally {
        $env:COLAB_NEXUS_DATA_DIR = $savedDataDirEnv
    }
    Write-Host '通过：无点击首启、锁、重复事件、打开地址、后台依赖、错误恢复、日志过滤、关闭、重启、原生模式、多目录事件隔离、LOCALAPPDATA 对齐、定时暂停复核和进程树回收。'
} finally {
    $env:LOCALAPPDATA = $savedLocalAppDataEnv
    if ($heldLock) { $heldLock.Dispose() }
    [IO.File]::WriteAllText((Join-Path $directory 'finish'),'1')
    if (Get-Command Close-Launcher -CommandType Function -ErrorAction SilentlyContinue) { Close-Launcher }
    foreach ($file in 'once','finish','lost','restart','wsl2-window.ps1','install-wsl2.ps1','ColabNexus\wsl2-install.lock') {
        $path = Join-Path $directory $file
        if ([IO.File]::Exists($path)) { [IO.File]::Delete($path) }
    }
    if ([IO.Directory]::Exists((Join-Path $directory 'ColabNexus'))) { [IO.Directory]::Delete((Join-Path $directory 'ColabNexus')) }
    [IO.Directory]::Delete($directory, $true)
}
