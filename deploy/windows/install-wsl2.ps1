# 由 Windows 桌面启动器以当前用户身份运行。适用于 Windows PowerShell 5.1。
param([switch]$CheckOnly, [switch]$GuiWorker)

$ErrorActionPreference = 'Stop'
$script:NexusDistro = 'Ubuntu-24.04'
$script:NexusDistroId = $null
$script:NexusSupportsDistroId = $null
$script:NexusWSL = Join-Path ([Environment]::SystemDirectory) 'wsl.exe'

$script:NexusStage = 'wsl'
$script:NexusConfirmTimeoutSec = 30
$script:NexusConfirmProbeTimeoutMs = 8000
$script:NexusWSLTimeoutOverrideMs = 0
$script:NexusGuestIdleTimeoutSec = 300
$script:NexusGuestTotalTimeoutSec = 1200
$script:NexusParentCancel = $false
$script:NexusParentPipe = $null
$script:NexusParentReadTask = $null
$script:NexusParentBuffer = $null

function Write-NexusEvent([string]$type, [string]$stage, [string]$message, [string]$url) {
    $script:NexusStage = $stage
    if (-not $GuiWorker) { Write-Host $message; return }
    $event = @{ type=$type; stage=$stage; message=$message }
    if ($url) { $event.url = $url }
    [Console]::Out.WriteLine('NEXUS_EVENT ' + ($event | ConvertTo-Json -Compress))
    [Console]::Out.Flush()
}

function Test-NexusWSLExecutable { Test-Path -LiteralPath $script:NexusWSL -PathType Leaf }

function Get-NexusRegistrations {
    $root = 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Lxss'
    if (-not (Test-Path -LiteralPath $root -ErrorAction Stop)) { return }
    $default = (Get-Item -LiteralPath $root -ErrorAction Stop).GetValue('DefaultDistribution')
    foreach ($distro in (Get-ChildItem -LiteralPath $root -ErrorAction Stop)) {
        if ($distro.PSChildName -notmatch '^\{[0-9a-f-]{36}\}$') { continue }
        $name = [string]$distro.GetValue('DistributionName')
        if ([string]::IsNullOrWhiteSpace($name)) { throw 'WSL 正在更改发行版注册信息，请稍后再试。' }
        [pscustomobject]@{
            Name = $name
            Id = $distro.PSChildName
            Version = [int]$distro.GetValue('Version')
            State = [int]$distro.GetValue('State')
            Default = $distro.PSChildName -eq $default
            Flavor = [string]$distro.GetValue('Flavor')
        }
    }
}

# Windows PowerShell 5.1 的 ProcessStartInfo 只接受一条命令行。
function Format-NexusArgument([string]$value) {
    if ($value -ne '' -and $value -notmatch '[\s"]') { return $value }
    return '"' + ($value -replace '(\\*)"', '$1$1\"' -replace '(\\+)$', '$1$1') + '"'
}

function Start-NexusProcess([Diagnostics.ProcessStartInfo]$info) {
    # .NET Framework 4.x 在重定向标准输入且输入编码带前导字节序标记（如 CP65001）时，
    # 会在启动进程阶段自动向管道写入 3 字节 0xEF 0xBB 0xBF。启动前强制切为无 BOM 的 UTF-8 并在返回后恢复。
    $utf8NoBom = New-Object System.Text.UTF8Encoding($false)
    $previousEncoding = $null
    $changed = $false
    if ($info.RedirectStandardInput) {
        try {
            $currentEncoding = [Console]::InputEncoding
            if ($null -eq $currentEncoding -or $currentEncoding.GetPreamble().Length -gt 0) {
                $previousEncoding = $currentEncoding
                [Console]::InputEncoding = $utf8NoBom
                $changed = $true
            }
        } catch {
            # 脱离控制台句柄时无法修改控制台代码页，交由无 BOM 原始字节流写入与循环 EOF 检测兜底。
        }
    }
    try {
        return [Diagnostics.Process]::Start($info)
    } finally {
        if ($changed -and $null -ne $previousEncoding) {
            try { [Console]::InputEncoding = $previousEncoding } catch {}
        }
    }
}

function Close-NexusStandardInput($process) {
    # 优先关闭底层字节流，避免外层 StreamWriter 在关闭阶段意外冲刷编码前导字节。
    try { $process.StandardInput.BaseStream.Flush() } catch {}
    try { $process.StandardInput.BaseStream.Close() } catch {}
    try { $process.StandardInput.Close() } catch {}
}

function Start-NexusParentWatcher {
    if (-not $GuiWorker -or $null -ne $script:NexusParentPipe) { return }
    try {
        $script:NexusParentPipe = [Console]::OpenStandardInput()
        $script:NexusParentBuffer = New-Object byte[] 64
        $script:NexusParentReadTask = $script:NexusParentPipe.ReadAsync($script:NexusParentBuffer, 0, $script:NexusParentBuffer.Length)
    } catch {}
}

function Test-NexusParentCancelled {
    if ($script:NexusParentCancel) { return $true }
    if ($null -eq $script:NexusParentReadTask) { return $false }
    while ($script:NexusParentReadTask.IsCompleted) {
        try {
            $bytesRead = $script:NexusParentReadTask.GetAwaiter().GetResult()
        } catch {
            if ($_.Exception.GetBaseException() -is [IO.IOException]) {
                $script:NexusParentCancel = $true
                return $true
            }
            $script:NexusParentReadTask = $null
            return $false
        }
        if ($bytesRead -eq 0) {
            $script:NexusParentCancel = $true
            return $true
        }
        $script:NexusParentReadTask = $script:NexusParentPipe.ReadAsync($script:NexusParentBuffer, 0, $script:NexusParentBuffer.Length)
    }
    return $false
}

function Wait-NexusWorkerShutdown([IO.Stream]$inputPipe, $session, [int]$pollMs = 500, [Threading.Tasks.Task[int]]$pendingRead = $null) {
    # 持续排空标准输入管道直至 ReadAsync 返回 0（真正流结束 EOF），避免任何意外首字节（如 0xEF）触发误退出。
    $buffer = New-Object byte[] 64
    $signal = $pendingRead
    while ($true) {
        if ($null -eq $signal) {
            $signal = $inputPipe.ReadAsync($buffer, 0, $buffer.Length)
        }
        try {
            while (-not $signal.Wait($pollMs)) {
                if ($session.HasExited) { throw "「$script:NexusDistro」会话已结束，请重新打开云卡安装入口。" }
            }
            $bytesRead = $signal.GetAwaiter().GetResult()
        } catch {
            # 父进程异常崩溃导致管道断开（IOException，可能在 Wait 或 GetResult 时抛出）时，若保活会话仍存活则按正常关窗收口释放。
            if ($_.Exception.GetBaseException() -is [IO.IOException]) {
                if ($session.HasExited) { throw "「$script:NexusDistro」会话已结束，请重新打开云卡安装入口。" }
                return
            }
            throw
        }
        $signal = $null
        if ($bytesRead -eq 0) { return }
        if ($session.HasExited) { throw "「$script:NexusDistro」会话已结束，请重新打开云卡安装入口。" }
    }
}

function Get-NexusTarget([string]$name, [string]$registrationId) {
    # 部分 WSL 会将 --distribution 参数上的引号视为名称本身。
    if ($registrationId -and $name -notmatch '^[\p{L}\p{N}_][\p{L}\p{N}_.-]*$') {
        if ($null -eq $script:NexusSupportsDistroId) {
            $options = Read-NexusWSLCommand '--help'
            $script:NexusSupportsDistroId = $options.ExitCode -eq 0 -and $options.Text -match '(?m)^\s*--distribution-id\b'
        }
        if ($script:NexusSupportsDistroId) { return '--distribution-id', $registrationId }
    }
    return '--distribution', $name
}

function Read-NexusWSLCommand([string]$arguments, [switch]$GuestOutput) {
    # 新系统上的 wsl.exe 存根可能显示交互式安装提示。探测过程使用已关闭的输入。
    $info = New-Object Diagnostics.ProcessStartInfo
    $info.FileName = $script:NexusWSL
    $info.Arguments = $arguments
    $info.UseShellExecute = $false
    $info.CreateNoWindow = $true
    $info.RedirectStandardInput = $true
    $info.RedirectStandardOutput = $true
    $info.RedirectStandardError = $true
    if (-not $GuestOutput) { [void]$info.EnvironmentVariables.Remove('WSL_UTF8') }
    $process = Start-NexusProcess $info
    $buffer = [IO.MemoryStream]::new()
    try {
        Close-NexusStandardInput $process
        $out = $process.StandardOutput.BaseStream.CopyToAsync($buffer)
        $err = $process.StandardError.BaseStream.CopyToAsync([IO.Stream]::Null)
        $probe = $arguments -in '--status','--help'
        $wait = if ($probe) { 8000 } elseif ($script:NexusWSLTimeoutOverrideMs -gt 0) { $script:NexusWSLTimeoutOverrideMs } else { 30000 }
        if (-not $process.WaitForExit($wait)) {
            if (-not $process.HasExited) { $process.Kill() }
            [void]$process.WaitForExit(2000)
            [void][Threading.Tasks.Task]::WaitAll([Threading.Tasks.Task[]]@($out,$err),2000)
            # 全新系统的 wsl.exe 存根可能等待按键。只允许安装能力探测回退，
            # 查询现有发行版或客体时超时必须中止，不能因此另装一套系统。
            if ($probe) { return [pscustomobject]@{ExitCode=1460; Text=''} }
            throw [System.TimeoutException]::new('等待 Windows 报告 WSL 状态超时，请稍后重新打开云卡安装入口。')
        }
        if (-not $out.Wait(3000) -or -not $err.Wait(3000)) { throw [System.TimeoutException]::new('读取 WSL 检查结果超时，请稍后重试。') }
        $raw = $buffer.ToArray()
        # 不同版本的 WSL 可能返回无 BOM 的 UTF-16LE 或 UTF-8。
        $encoding = [Text.Encoding]::UTF8
        if (-not $GuestOutput -and (($raw.Length -ge 2 -and $raw[0] -eq 255 -and $raw[1] -eq 254) -or $raw -contains 0)) {
            $encoding = [Text.Encoding]::Unicode
        }
        return [pscustomobject]@{ExitCode=$process.ExitCode; Text=$encoding.GetString($raw).TrimStart([char]0xFEFF)}
    } finally { $process.Dispose(); $buffer.Dispose() }
}

function Get-NexusRunningDistros {
    $list = Read-NexusWSLCommand '--list --running --quiet'
    if ($list.ExitCode -ne 0) { throw '无法读取 WSL 正在运行的发行版，请用 wsl --list --verbose 检查后重试。' }
    $list.Text -split '[\r\n]+' | Where-Object { $_ }
}

function Get-NexusGuestKind([string]$name, [string]$registrationId) {
    # 仅检查发行版标识、启动系统与面板安装标记，绝不执行 os-release 的内容。
    $probe = @'
if ! test -r /etc/os-release; then exit 1; fi
if ! grep -Eq '^ID="?(debian|ubuntu)"?$' /etc/os-release || ! test -x /usr/bin/apt-get; then echo unsupported
elif ! test -d /run/systemd/system || ! grep -qx systemd /proc/1/comm; then echo needs-systemd
elif test -f /etc/colab-nexus-v2/managed && grep -Fxq '星穹算力台 VPS 安装器 1' /etc/colab-nexus-v2/managed && grep -Fxq 'yys9253462-gif/colab-fleet' /etc/colab-nexus-v2/repo; then echo managed
else echo ready; fi
'@
    $target = Get-NexusTarget $name $registrationId
    $command = '{0} {1} --user root --cd / --exec /bin/sh -c {2}' -f $target[0], (Format-NexusArgument $target[1]), (Format-NexusArgument ($probe.Replace("`r`n","`n")))
    $result = Read-NexusWSLCommand $command -GuestOutput
    $kind = $result.Text.Trim()
    if ($result.ExitCode -ne 0 -or $kind -notin 'ready','managed','unsupported','needs-systemd') {
        throw "无法检查发行版「$name」，请确认它能在 WSL 中正常启动。"
    }
    return $kind
}

function Find-NexusDistro([switch]$Preview) {
    # 容器引擎的内部发行版由对应工具维护。
    $items = @(Get-NexusRegistrations | Where-Object {
        $_.Name -notmatch '^(docker-desktop|rancher-desktop|podman-machine)(-|$)' -and
        $_.Flavor -notin 'docker-desktop','rancher-desktop','podman'
    })
    if ($items.Count -eq 0) { return }
    $running = @(Get-NexusRunningDistros)
    $items = $items | Sort-Object -Property @{Expression={ $running -contains $_.Name }; Descending=$true}, @{Expression='Default'; Descending=$true}, Name
    $chosen = $null
    $unverified = @()
    $deferred = @()
    $reasons = @()
    foreach ($item in $items) {
        $name = $item.Name
        if ($item.State -notin 1,2) { $reasons += "「$name」正在变更，请等待安装或维护完成"; continue }
        if ($item.Version -ne 2) { $reasons += "「$name」需要 WSL2（当前 WSL$($item.Version)），请先确认是否转换"; continue }
        # 预检不唤醒停止的系统；正式打开时仍须检查它是否存有用户原来的面板。
        if ($Preview -and $running -notcontains $name) { $deferred += $name; continue }
        try { $kind = Get-NexusGuestKind $name $item.Id }
        catch { $unverified += $_.Exception.Message; continue }
        if ($kind -eq 'managed') { return [pscustomobject]@{Name=$name; Id=$item.Id; Confirmed=$true} }
        if ($kind -eq 'ready') {
            if (-not $chosen -or $item.Default) { $chosen = $item }
        } elseif ($kind -eq 'needs-systemd') {
            $reasons += "「$name」需要在 /etc/wsl.conf 的 [boot] 中启用 systemd"
        } else { $reasons += "「$name」需要使用含 apt 的 Ubuntu 或 Debian" }
    }
    if ($deferred.Count -gt 0) {
        Write-Host "已发现停止的发行版「$($deferred -join '、')」。正式打开时会按需启动并检查。"
        if (-not $chosen) { return [pscustomobject]@{Name=$deferred[0]; Confirmed=$false} }
    }
    # 探测失败的系统可能装有原面板，不能在另一套空系统中静默新装。
    if ($unverified.Count -gt 0) { throw ($unverified -join ' ') }
    if ($chosen) { return [pscustomobject]@{Name=$chosen.Name; Id=$chosen.Id; Confirmed=$true} }
    throw ("已发现 WSL 发行版。{0}。" -f (($reasons | ForEach-Object { $_.TrimEnd('。') }) -join '。'))
}

function Test-NexusWSLStatus { return (Read-NexusWSLCommand '--status').ExitCode -eq 0 }

function Use-NexusExistingDistro {
    $existing = Find-NexusDistro
    if (-not $existing) { return $false }
    $script:NexusDistro = $existing.Name
    $script:NexusDistroId = $existing.Id
    Write-NexusEvent activity wsl "正在复用已有的 WSL2 发行版「$script:NexusDistro」。"
    return $true
}

function Get-NexusInstallHelp([ValidateSet('install','update')][string]$command = 'install') {
    $help = Read-NexusWSLCommand '--help'
    $section = [regex]::Match($help.Text, ('(?ms)^(?<indent>[ \t]*)--{0}\b(?<body>.*?)(?=^\k<indent>--[a-z]|\z)' -f $command))
    return $section.Groups['body'].Value
}

function Test-NexusInstallOptions {
    $installHelp = Get-NexusInstallHelp
    return $installHelp.Contains('--version') -and $installHelp.Contains('--no-launch')
}

function Invoke-NexusSystemSetup([string]$systemTool,[string[]]$options) {
    try {
        # Ubuntu 必须由当前 Windows 用户注册。另一个管理员只负责启用系统组件。
        $style = if ($GuiWorker) { 'Hidden' } else { 'Normal' }
        $process = Start-Process -FilePath $systemTool -ArgumentList $options -Verb RunAs -WindowStyle $style -WorkingDirectory ([Environment]::SystemDirectory) -PassThru -Wait
        try { return $process.ExitCode } finally { $process.Dispose() }
    } catch {
        $cause = $_.Exception.GetBaseException()
        if ($cause -is [ComponentModel.Win32Exception] -and $cause.NativeErrorCode -eq 1223) {
            throw '管理员授权已取消。准备好后，可再次打开云卡安装入口。'
        }
        throw
    }
}

function Enable-NexusWindowsFeatures {
    Write-NexusEvent activity wsl '正在用系统自带的 DISM 启用 Linux 子系统和虚拟机平台。请在 Windows 授权窗口中确认。'
    $dism = Join-Path ([Environment]::SystemDirectory) 'dism.exe'
    return Invoke-NexusSystemSetup $dism @('/Online','/Enable-Feature','/FeatureName:Microsoft-Windows-Subsystem-Linux','/FeatureName:VirtualMachinePlatform','/All','/NoRestart')
}

function Install-NexusWSLPlatform {
    $installHelp = Get-NexusInstallHelp
    if (-not $installHelp.Contains('--no-distribution')) { return Enable-NexusWindowsFeatures }
    Write-NexusEvent activity wsl '正在启用 Windows 的 WSL2 组件。请在 Windows 授权窗口中确认。'
    $options = @('--install','--no-distribution')
    $code = Invoke-NexusSystemSetup $script:NexusWSL $options
    # 提权命令只在明确的超时、解析失败、无法连接或连接中断时切换一次下载渠道。
    if ($code -in 0x80072EE2,0x80072EE7,0x80072EFD,0x80072EFE -and $installHelp.Contains('--web-download')) {
        Write-NexusEvent activity wsl 'WSL 组件下载未完成，正在尝试在线下载。Windows 可能再次请求管理员授权。'
        return Invoke-NexusSystemSetup $script:NexusWSL ($options + '--web-download')
    }
    return $code
}

function Invoke-NexusWSLSetup([string[]]$options) {
    if (-not $GuiWorker) {
        $process = Start-Process -FilePath $script:NexusWSL -ArgumentList $options -NoNewWindow -PassThru -Wait
        try { return $process.ExitCode } finally { $process.Dispose() }
    }
    $info = [Diagnostics.ProcessStartInfo]::new()
    $info.FileName = $script:NexusWSL
    $info.Arguments = ($options | ForEach-Object { Format-NexusArgument $_ }) -join ' '
    $info.UseShellExecute = $false
    $info.CreateNoWindow = $true
    $info.RedirectStandardInput = $true
    $info.RedirectStandardOutput = $true
    $info.RedirectStandardError = $true
    $process = Start-NexusProcess $info
    try {
        Close-NexusStandardInput $process
        $out = $process.StandardOutput.BaseStream.CopyToAsync([IO.Stream]::Null)
        $err = $process.StandardError.BaseStream.CopyToAsync([IO.Stream]::Null)
        while (-not $process.WaitForExit(200)) {
            if (Test-NexusParentCancelled) {
                throw '用户已取消当前安装操作。'
            }
        }
        [void]$out.Wait(3000)
        [void]$err.Wait(3000)
        return $process.ExitCode
    } finally {
        if (-not $process.HasExited) {
            try { $process.Kill(); [void]$process.WaitForExit(2000) } catch {}
        }
        $process.Dispose()
    }
}

function Invoke-NexusDownload([string[]]$options) {
    $code = Invoke-NexusWSLSetup $options
    # 只重试一次下载错误。取消、需要重启、权限不足或虚拟化不可用都不能触发第二次安装。
    if ($code -in 0,3010,1641,1223,1602,0x800704C7,0xC000013A,5,0x80070005,0x80370102) { return $code }
    $update = $options[0] -eq '--update'
    $verb = if ($update) { 'update' } else { 'install' }
    if (-not (Get-NexusInstallHelp $verb).Contains('--web-download')) { return $code }
    if ($update) {
        if (@(Get-NexusRegistrations).Count -and @(Get-NexusRunningDistros).Count) { return $code }
    } elseif (@(Get-NexusRegistrations | Where-Object { $_.Name -eq $script:NexusDistro }).Count) { return $code }
    Write-NexusEvent activity wsl '默认下载渠道未成功，正在改用微软提供的在线下载方式。'
    return Invoke-NexusWSLSetup ($options + '--web-download')
}

function Update-NexusWSL {
    if (@(Get-NexusRegistrations).Count -gt 0 -and @(Get-NexusRunningDistros).Count -gt 0) {
        throw '当前 WSL 需要更新。请保存现有 Linux 任务并正常关闭正在使用的发行版，再次打开云卡入口。也可自行运行 wsl --update。'
    }
    Write-NexusEvent activity wsl '现有 WSL 版本缺少安装 Ubuntu 所需的选项，正在通过微软的 wsl --update 更新。'
    return Invoke-NexusDownload @('--update')
}

function Install-NexusUbuntu {
    Write-NexusEvent activity wsl "正在为当前 Windows 用户下载 $script:NexusDistro。"
    return Invoke-NexusDownload @('--install','--distribution',$script:NexusDistro,'--version','2','--no-launch')
}

function Show-NexusWSLPlan {
    if (-not (Test-NexusWSLExecutable)) {
        Write-Host "未找到系统 wsl.exe。打开云卡安装入口将用 Windows 自带的 DISM 启用 Linux 子系统及虚拟机平台。系统提示重启时，保存工作并重启，再次打开即可继续。"
        return
    }
    $existing = Find-NexusDistro -Preview
    if ($existing) {
        if ($existing.Confirmed) { Write-Host "已检测到可复用的 WSL2 发行版「$($existing.Name)」。直接在已有系统中检查面板和官方 Colab CLI，无需下载 Ubuntu。" }
        return
    }
    if (Test-NexusWSLStatus) {
        if (-not (Test-NexusInstallOptions)) {
            Write-Host "当前 WSL 缺少安装选项。打开云卡入口将先检查是否有运行中的发行版，空闲时调用 wsl --update，然后安装 $script:NexusDistro 和面板。"
            return
        }
        Write-Host "WSL 已可用。打开云卡安装入口将为当前用户安装 WSL2 $script:NexusDistro，再安装面板和官方 Colab CLI。"
    } else {
        Write-Host "打开云卡安装入口将首先请求 Windows 管理员授权，启用系统 WSL2 组件，然后为当前用户安装 $script:NexusDistro。系统可能需要重启。"
    }
}

function Initialize-NexusWSL {
    if (-not (Test-NexusWSLExecutable)) {
        $result = Enable-NexusWindowsFeatures
        if ($result -in 3010,1641) { return 3010 }
        if ($result -ne 0) { throw "启用 Windows 可选功能失败（DISM 退出码 $result）。请检查 Windows 更新或联系设备管理员，再次打开云卡入口。" }
        if (-not (Test-NexusWSLExecutable)) { throw 'Windows 已处理可选功能，但系统 wsl.exe 仍不可用。请重启并安装 Windows 更新，再次打开云卡入口。' }
    }
    if (Use-NexusExistingDistro) { return 0 }
    if (-not (Test-NexusWSLStatus)) {
        $result = Install-NexusWSLPlatform
        if ($result -in 3010,1641) { return 3010 }
        if ($result -ne 0) { throw "启用 WSL2 失败（退出码 $result）。请检查 Windows 更新、系统策略及 BIOS/UEFI 的硬件虚拟化设置，再次打开云卡安装入口。" }
        if (-not (Test-NexusWSLStatus) -and (Test-NexusInstallOptions)) { return 3010 }
    }
    if (-not (Test-NexusInstallOptions)) {
        $result = Update-NexusWSL
        $script:NexusSupportsDistroId = $null
        if ($result -in 3010,1641) { return 3010 }
        if ($result -eq 0 -and -not (Test-NexusWSLStatus)) { return 3010 }
        if ($result -ne 0 -or -not (Test-NexusInstallOptions)) {
            throw "当前 WSL 缺少 Ubuntu 安装功能，自动更新后仍未就绪（退出码 $result）。请通过 Windows 更新及 Microsoft Store 将「适用于 Linux 的 Windows 子系统」更新后，再次打开云卡入口。"
        }
    }
    # 启用或更新系统组件期间，其他程序可能已经注册了发行版。
    if (Use-NexusExistingDistro) { return 0 }
    $script:NexusDistro = 'Ubuntu-24.04'
    $script:NexusDistroId = $null
    $result = Install-NexusUbuntu
    if ($result -in 3010,1641) { return 3010 }
    if ($result -ne 0) { throw "安装 Ubuntu 失败（退出码 $result）。请检查网络和硬件虚拟化。如果 wsl 不识别安装选项，请先用 wsl --update 更新，再次打开云卡安装入口。" }
    # 安装程序退出后，当前用户的注册记录可能仍在写入。等待原任务，不再次发起下载。
    for ($i=0; $i -le 30; $i++) {
        if ($i -eq 1) { Write-NexusEvent activity wsl "下载已完成，正在等待 $script:NexusDistro 注册就绪。" }
        if ($i -gt 0) { Start-Sleep -Milliseconds 500 }
        if (Get-NexusRegistrations | Where-Object { $_.Name -eq $script:NexusDistro -and $_.Version -eq 2 -and $_.State -in 1,2 }) {
            return 0
        }
    }
    throw "尚未检测到当前 Windows 用户就绪的 WSL2 $script:NexusDistro。请等待注册完成，再次打开云卡启动器。"
}

function Get-NexusPreferredPort {
    foreach ($port in 8765, 0) {
        $listener = [Net.Sockets.TcpListener]::new([Net.IPAddress]::Loopback, $port)
        try {
            $listener.Server.ExclusiveAddressUse = $true
            $listener.Start()
            return $listener.LocalEndpoint.Port
        } catch [Net.Sockets.SocketException] {
            if ($port -eq 0) { throw }
        } finally { $listener.Stop() }
    }
}

function Publish-NexusPanel([int]$port) {
    Confirm-NexusGuest $port
    $url = "http://127.0.0.1:$port/"
    Write-NexusEvent panel panel "面板已就绪，正在打开浏览器。" $url
    if (-not $GuiWorker) {
        try { Start-Process -FilePath $url } catch { Write-Host "请在浏览器打开 $url" }
    }
}

function Install-NexusGuest([int]$preferredPort) {
    $file = Join-Path $PSScriptRoot 'install-wsl2-guest.sh'
    $utf8 = New-Object System.Text.UTF8Encoding($false)
    $guest = [IO.File]::ReadAllText($file, $utf8).Replace("`r`n", "`n")
    $info = New-Object Diagnostics.ProcessStartInfo
    $info.FileName = $script:NexusWSL
    $target = Get-NexusTarget $script:NexusDistro $script:NexusDistroId
    $info.Arguments = '{0} {1} --user root --cd / --exec /bin/bash -s -- {2}' -f $target[0], (Format-NexusArgument $target[1]), $preferredPort
    $info.UseShellExecute = $false
    $info.CreateNoWindow = $true
    $info.RedirectStandardInput = $true
    $info.RedirectStandardOutput = $true
    $info.RedirectStandardError = $true
    $info.StandardOutputEncoding = $utf8
    $process = Start-NexusProcess $info
    try {
        # WSL 本身可能打印包含本机网络信息的诊断。界面只接收客体脚本的受控事件。
        $discard = $process.StandardError.BaseStream.CopyToAsync([IO.Stream]::Null)
        $bytes = $utf8.GetBytes($guest)
        # 与输出读取并行。客体可能先输出诊断，再开始读取脚本。
        $pending = [Collections.Generic.Queue[string]]::new()
        $writeClock = [Diagnostics.Stopwatch]::StartNew()
        $write = $process.StandardInput.BaseStream.WriteAsync($bytes, 0, $bytes.Length)
        $first = $process.StandardOutput.ReadLineAsync()
        $earlyEof = $false
        $writeError = $null
        while (-not $write.IsCompleted) {
            if (Test-NexusParentCancelled) { throw '用户已取消当前安装操作。' }
            if ($writeClock.Elapsed.TotalSeconds -ge 60) { throw [System.TimeoutException]::new('向 Linux 发行版发送安装脚本超时，请检查 WSL 状态。') }
            if ($first.IsCompleted) {
                $line = $first.GetAwaiter().GetResult()
                if ($null -eq $line) { $earlyEof = $true; $first = $null; break }
                if ($line -match '^NEXUS_WSL_' -and $pending.Count -lt 1024) { $pending.Enqueue($line) }
                $first = $process.StandardOutput.ReadLineAsync()
            } else {
                try { [void]$write.Wait(10) } catch { $writeError = $_.Exception; break }
            }
        }
        if (-not $earlyEof -and $null -eq $writeError) {
            try { [void]$write.GetAwaiter().GetResult() } catch { $writeError = $_.Exception }
        }
        Close-NexusStandardInput $process
        $port = 0
        $published = $false
        $complete = $false
        $failure = ''
        $hintText = ''
        $totalClock = [Diagnostics.Stopwatch]::StartNew()
        $idleClock = [Diagnostics.Stopwatch]::StartNew()
        $nextLine = $first
        $first = $null
        while ($true) {
            if (Test-NexusParentCancelled) { throw '用户已取消当前安装操作。' }
            if ($pending.Count) {
                $line = $pending.Dequeue()
                $idleClock.Restart()
            } else {
                if ($earlyEof) { break }
                if (-not $nextLine) { $nextLine = $process.StandardOutput.ReadLineAsync() }
                while (-not $nextLine.Wait(250)) {
                    if (Test-NexusParentCancelled) { throw '用户已取消当前安装操作。' }
                    if ($idleClock.Elapsed.TotalSeconds -ge $script:NexusGuestIdleTimeoutSec -or
                        $totalClock.Elapsed.TotalSeconds -ge $script:NexusGuestTotalTimeoutSec) {
                        throw [System.TimeoutException]::new("等待「$script:NexusDistro」安装进度超时，请检查网络和 WSL 状态后重试。")
                    }
                }
                $line = $nextLine.GetAwaiter().GetResult()
                $nextLine = $null
                $idleClock.Restart()
            }
            if ($null -eq $line) { break }
            switch -CaseSensitive -Regex ($line) {
                '^NEXUS_WSL_PANEL=([1-9][0-9]{0,4})$' {
                    $candidate = [int]$Matches[1]
                    if ($candidate -gt 65535 -or $port -ne 0) { $failure = '客体返回了无效的面板端口。'; continue }
                    $port = $candidate
                    try {
                        Publish-NexusPanel $port
                        $published = $true
                    } catch {
                        # Windows 回环转发可能尚未建立。让客体完成正在进行的系统安装，再次核验。
                        Write-NexusEvent activity panel 'Linux 面板已启动，正在等待 Windows 本机转发生效。'
                    }
                }
                '^NEXUS_WSL_ACTION=system-tools$' { Write-NexusEvent activity panel '正在安装面板所需的 Linux 系统工具。' }
                '^NEXUS_WSL_ACTION=panel-download$' { Write-NexusEvent activity panel '正在下载正式版面板并校验安装文件。' }
                '^NEXUS_WSL_ACTION=panel-check$' { Write-NexusEvent activity panel '正在核对面板服务与本机访问地址。' }
                '^NEXUS_WSL_ACTION=cli-check$' { Write-NexusEvent stage cli '正在检查已有的官方 Colab CLI。' }
                '^NEXUS_WSL_ACTION=cli-install$' { Write-NexusEvent stage cli '正在准备官方 Colab CLI 和 Python 依赖。' }
                '^NEXUS_WSL_PACKAGE=([A-Za-z0-9][A-Za-z0-9._-]{0,100})$' {
                    Write-NexusEvent activity cli "正在处理依赖 $($Matches[1])"
                }
                '^NEXUS_WSL_FILE=(download|cache)\|([A-Za-z0-9][A-Za-z0-9._]{0,100})\|([0-9]+(?:\.[0-9]+)? (?:bytes|kB|MB|GB|KiB|MiB|GiB))?$' {
                    $verb = if ($Matches[1] -eq 'cache') { '使用本地缓存' } else { '正在下载' }
                    $label = "$verb $($Matches[2])"
                    if ($Matches[3]) { $label += "（$($Matches[3])）" }
                    Write-NexusEvent activity cli $label
                }
                '^NEXUS_WSL_HEARTBEAT$' { continue }
                '^NEXUS_WSL_ACTION=uv-python$' { Write-NexusEvent activity cli '正在准备 Python 运行环境。' }
                '^NEXUS_WSL_ACTION=uv-resolve$' { Write-NexusEvent activity cli '已解析命令行依赖。' }
                '^NEXUS_WSL_ACTION=uv-prepare$' { Write-NexusEvent activity cli '正在下载和准备命令行依赖。' }
                '^NEXUS_WSL_ACTION=cli-unpack$' { Write-NexusEvent activity cli '下载已完成，正在安装 Python 依赖。' }
                '^NEXUS_WSL_HINT=space$' { $hintText = '请先为 Linux 发行版释放磁盘空间，再重试。' }
                '^NEXUS_WSL_HINT=lock$' { $hintText = '另一个安装进程正在运行，请等待它结束再重试。' }
                '^NEXUS_WSL_ERROR=(.+)$' {
                    $errRaw = $Matches[1].Trim()
                    if ($errRaw.Length -gt 320) { $errRaw = $errRaw.Substring(0, 320) + '…' }
                    # 若已捕获安装器透出的具体中文根因（安装器：...），不被后续泛化兜底提示覆写（S64-A34-05）。
                    if (-not ($failure -and $failure.StartsWith('安装器：') -and -not $errRaw.StartsWith('安装器：'))) {
                        $failure = $errRaw
                    }
                }
                '^NEXUS_WSL_READY=([1-9][0-9]{0,4})$' { $complete = $port -gt 0 -and $port -eq [int]$Matches[1] }
            }
        }
        if (($earlyEof -or $null -ne $writeError) -and -not $hintText -and -not $failure) {
            throw '准备安装时 Linux 发行版意外退出。'
        }
        if (-not $process.WaitForExit(15000)) {
            throw "等待「$script:NexusDistro」安装进程收尾超时，请检查 WSL 状态后重试。"
        }
        if (-not $discard.Wait(3000)) {
            throw "读取「$script:NexusDistro」安装收尾状态超时，请稍后重试。"
        }
        if ($process.ExitCode -ne 0 -or -not $complete -or $failure) {
            if ($hintText) { throw $hintText }
            if ($failure) { throw $failure }
            throw "发行版「$script:NexusDistro」未能完成准备（退出码 $($process.ExitCode)）。请检查磁盘空间、网络和正在进行的安装任务，再重试。"
        }
        Write-NexusEvent stage ready '正在核对 Windows 是否仍能访问云卡面板。'
        if ($published) { Confirm-NexusGuest $port } else { Publish-NexusPanel $port }
        return $port
    } finally {
        if (-not $process.HasExited) {
            try { $process.Kill(); [void]$process.WaitForExit(2000) } catch {}
        }
        $process.Dispose()
    }
}

function Test-NexusSamePanel($guest, $hostPanel) {
    if ($guest.status -ne 'ok' -or $guest.mode -ne 'live' -or $guest.version -ne $hostPanel.version -or
        $hostPanel.status -ne 'ok' -or $hostPanel.mode -ne $guest.mode -or $hostPanel.role -ne $guest.role) { return $false }
    $guestId = $guest.PSObject.Properties['instance_id']
    $hostId = $hostPanel.PSObject.Properties['instance_id']
    if ($null -ne $guestId -or $null -ne $hostId) {
        if ($null -eq $guestId -or $null -eq $hostId) { return $false }
        return $guestId.Value -is [string] -and $hostId.Value -is [string] -and
            -not [string]::IsNullOrWhiteSpace($guestId.Value) -and $guestId.Value -ceq $hostId.Value
    }
    # 旧版两端均未提供实例编号时，继续兼容其秒级启动时间。
    $guestStart = ([DateTimeOffset]$guest.checked_at).AddSeconds(-[double]$guest.uptime_sec)
    $hostStart = ([DateTimeOffset]$hostPanel.checked_at).AddSeconds(-[double]$hostPanel.uptime_sec)
    return [Math]::Abs(($guestStart - $hostStart).TotalSeconds) -le 2
}

function Read-NexusLoopbackJson([string]$url) {
    $maxBytes = 1048576
    $request = [Net.HttpWebRequest]::Create($url)
    $request.Proxy = $null
    $request.AllowAutoRedirect = $false
    $request.Timeout = 2000
    $request.ReadWriteTimeout = 2000
    $response = $request.GetResponse()
    try {
        if ([int]$response.StatusCode -ne 200) { throw '面板未返回 200' }
        if ($response.ContentLength -gt $maxBytes) { throw '回环接口响应体超过 1 MiB 上限' }
        $stream = $response.GetResponseStream()
        $mem = [IO.MemoryStream]::new()
        try {
            $buf = New-Object byte[] 8192
            $total = 0
            while (($n = $stream.Read($buf, 0, $buf.Length)) -gt 0) {
                $total += $n
                if ($total -gt $maxBytes) { throw '回环接口响应体超过 1 MiB 上限' }
                $mem.Write($buf, 0, $n)
            }
            $text = [Text.Encoding]::UTF8.GetString($mem.ToArray()).TrimStart([char]0xFEFF)
            return ($text | ConvertFrom-Json)
        } finally { $mem.Dispose(); $stream.Dispose() }
    } finally { $response.Dispose() }
}

function Start-NexusGuestSession {
    # 管道的写端由本安装器持有。关闭窗口时 WSL 中的 cat 收到 EOF，自行退出。
    $info = [Diagnostics.ProcessStartInfo]::new()
    $info.FileName = $script:NexusWSL
    $target = Get-NexusTarget $script:NexusDistro $script:NexusDistroId
    $info.Arguments = '{0} {1} --user nobody --cd / --exec /bin/cat' -f $target[0], (Format-NexusArgument $target[1])
    $info.UseShellExecute = $false
    $info.CreateNoWindow = $true
    $info.RedirectStandardInput = $true
    $info.RedirectStandardOutput = $true
    $info.RedirectStandardError = $true
    $guest = Start-NexusProcess $info
    try {
        # 独立排空，WSL 诊断不能混入 GUI 事件流。
        $null = $guest.StandardOutput.BaseStream.CopyToAsync([IO.Stream]::Null)
        $null = $guest.StandardError.BaseStream.CopyToAsync([IO.Stream]::Null)
        return $guest
    } catch {
        Stop-NexusGuestSession $guest
        throw
    }
}

function Stop-NexusGuestSession($guest) {
    try {
        Close-NexusStandardInput $guest
        if (-not $guest.WaitForExit(2000)) {
            try { $guest.Kill() } catch { if (-not $guest.HasExited) { throw } }
            [void]$guest.WaitForExit(2000)
        }
    } finally { $guest.Dispose() }
}

function Test-NexusForeignListener([int]$port) {
    # 镜像网络可能没有 Windows 监听套接字。NAT 转发由 WSL 或系统服务持有。
    try { $listeners = Get-NetTCPConnection -State Listen -LocalPort $port -ErrorAction SilentlyContinue }
    catch [System.Management.Automation.CommandNotFoundException] { return $null }
    foreach ($listener in $listeners) {
        if ($listener.LocalAddress -notin '0.0.0.0','127.0.0.1','::' -or $listener.OwningProcess -eq 4) { continue }
        $owner = Get-Process -Id $listener.OwningProcess -ErrorAction SilentlyContinue
        if ($owner -and $owner.ProcessName -notin 'wsl','wslhost','wslrelay','wslservice','svchost','vmmem','vmmemWSL') { return $true }
    }
    return $false
}

function Confirm-NexusGuest([int]$port) {
    $url = "http://127.0.0.1:$port"
    $foreign = Test-NexusForeignListener $port
    if ($foreign) { throw "Windows 的端口 $port 已被其他程序占用。请先释放该端口，或调整「$script:NexusDistro」中的面板端口，再次打开云卡安装入口。" }
    $target = Get-NexusTarget $script:NexusDistro $script:NexusDistroId
    $probe = '{0} {1} --user root --cd / --exec /usr/bin/curl -fsS --max-time 4 --noproxy * {2}/api/health' -f $target[0], (Format-NexusArgument $target[1]), $url
    $lastMismatch = $null
    $guestUnavailable = $false
    $guestTimedOut = $false
    $deadline = [Diagnostics.Stopwatch]::StartNew()
    $savedTimeout = $script:NexusWSLTimeoutOverrideMs
    $script:NexusWSLTimeoutOverrideMs = $script:NexusConfirmProbeTimeoutMs
    try {
        for ($i = 0; $i -lt 15; $i++) {
            if ($i -gt 0) {
                if ($deadline.Elapsed.TotalSeconds -ge $script:NexusConfirmTimeoutSec) { break }
                Start-Sleep -Milliseconds 700
            }
            if ($deadline.Elapsed.TotalSeconds -ge $script:NexusConfirmTimeoutSec) { break }
            try {
                $hostPanel = Read-NexusLoopbackJson "$url/api/health"
                $ready = Read-NexusLoopbackJson "$url/api/ready"
                if ($ready.ready -ne $true -or $hostPanel.status -ne 'ok' -or $hostPanel.mode -ne 'live') { continue }
                # 同一不匹配的实例不反复启动 WSL 探针，最后一次仍重新核对两端。
                if ($lastMismatch -and $i -lt 14 -and (Test-NexusSamePanel $lastMismatch $hostPanel)) { continue }
                $guestUnavailable = $true
                $health = Read-NexusWSLCommand $probe -GuestOutput
                if ($health.ExitCode -ne 0) { continue }
                $guest = $health.Text | ConvertFrom-Json -ErrorAction Stop
                $guestUnavailable = $false
                # 没有 NetTCPIP 模块时，只接受两端实例编号完全一致的面板。
                if ($null -eq $foreign -and -not $hostPanel.PSObject.Properties['instance_id']) { break }
                if (Test-NexusSamePanel $guest $hostPanel) { return }
                $lastMismatch = $hostPanel
            } catch {
                # 客体探活命令发生超时（优先结构化 TimeoutException，兼顾旧文案兼容）时立即收敛退出，禁止空转 15 轮形成 7.5 分钟挂死。
                $baseEx = $_.Exception.GetBaseException()
                if ($guestUnavailable -and ($_.Exception -is [System.TimeoutException] -or $baseEx -is [System.TimeoutException] -or $_.Exception.Message -match '超时')) {
                    $guestTimedOut = $true
                    break
                }
            }
        }
    } finally {
        $script:NexusWSLTimeoutOverrideMs = $savedTimeout
    }
    if ($guestTimedOut) { throw "等待「$script:NexusDistro」响应健康检查超时，请检查 WSL 运行状态后重新打开云卡安装入口。" }
    if ($guestUnavailable) { throw "读取「$script:NexusDistro」内的面板状态失败。请重新打开云卡安装入口。" }
    throw "Windows 尚未在端口 $port 连到「$script:NexusDistro」中的真实面板。请检查该端口是否被本机程序占用，以及 WSL 的 localhost 转发设置，再次打开云卡入口。"
}

if ($MyInvocation.InvocationName -ne '.') {
    try {
        if ($GuiWorker) {
            $utf8NoBom = New-Object System.Text.UTF8Encoding($false)
            try { [Console]::OutputEncoding = $utf8NoBom } catch {}
            try { [Console]::InputEncoding = $utf8NoBom } catch {}
            Start-NexusParentWatcher
        }
        $os = Get-ItemProperty -LiteralPath 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion' -Name CurrentBuildNumber
        if ([int]$os.CurrentBuildNumber -lt 19041) {
            throw '自动安装需要 Windows 10 2004（内部版本 19041）或更新版本，或 Windows 11。请先更新 Windows。'
        }
        if ($CheckOnly) {
            Write-Host "Windows 内部版本 $($os.CurrentBuildNumber) 支持 WSL2。"
            Show-NexusWSLPlan
            exit 0
        }
        Write-NexusEvent stage wsl '正在检查 Windows 和现有的 Linux 发行版。'
        $result = Initialize-NexusWSL
        if ($result -eq 3010) {
            Write-NexusEvent restart wsl '请保存工作并重新启动 Windows，登录后再次打开云卡安装入口即可继续。'
            exit 3010
        }
        # systemd 服务本身无法让 WSL 保持运行。安装、验证、打开浏览器期间共用一个会话。
        $session = Start-NexusGuestSession
        try {
            Write-NexusEvent stage panel "正在「$script:NexusDistro」中准备真实模式面板。"
            $port = Install-NexusGuest (Get-NexusPreferredPort)
            if ($session.HasExited) { throw "「$script:NexusDistro」会话已结束，请重新打开云卡安装入口。" }
            $url = "http://127.0.0.1:$port/"
            Write-NexusEvent ready ready '面板和官方 Colab CLI 均已就绪，可以接入 Google 账号。' $url
            if ($GuiWorker) {
                # 窗口保留标准输入管道。窗口关闭（包括意外退出）时仅在读到真正 EOF（0 字节）后释放 WSL 保活。
                if (-not (Test-NexusParentCancelled)) {
                    $pipe = $script:NexusParentPipe
                    $pending = $script:NexusParentReadTask
                    $script:NexusParentReadTask = $null
                    if ($null -eq $pipe) {
                        $pipe = [Console]::OpenStandardInput()
                        $script:NexusParentPipe = $pipe
                    }
                    Wait-NexusWorkerShutdown $pipe $session 500 $pending
                }
            } else {
                Write-Host '使用云卡面板期间请保留本窗口。'
                while (-not $session.WaitForExit(1000)) {}
            }
        } finally {
            Stop-NexusGuestSession $session
        }
    } catch {
        if ($GuiWorker) {
            if ($script:NexusParentCancel) { exit 0 }
            # 手动抛出的安装提示已限定来源。框架异常可能包含远程响应正文或文件内容。
            $reason = 'Windows 未能完成这个步骤。请检查系统权限和网络后重试。'
            $isStructuredTimeout = $_.Exception -is [System.TimeoutException] -or $_.Exception.GetBaseException() -is [System.TimeoutException]
            if (($_.Exception -is [Management.Automation.RuntimeException] -and $_.Exception.WasThrownFromThrowStatement) -or $isStructuredTimeout) {
                $reason = $_.Exception.Message -replace '[\r\n\x00-\x1f]+',' '
                $reason = $reason -replace '(?i)https?://[^\s]+','（网络地址）'
            }
            Write-NexusEvent error $script:NexusStage $reason
        } else { [Console]::Error.WriteLine($_.Exception.Message) }
        exit 1
    } finally {
        if ($null -ne $script:NexusParentPipe) {
            try { $script:NexusParentPipe.Dispose() } catch {}
            $script:NexusParentPipe = $null
        }
    }
}
