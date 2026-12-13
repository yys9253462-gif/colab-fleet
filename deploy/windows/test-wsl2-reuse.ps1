# 只运行发行版选择流程。所有 Linux 探测和系统更改均替换为测试输入。
$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot 'install-wsl2.ps1')

function New-Registration([string]$name, [bool]$isDefault=$false, [int]$version=2, [int]$state=1, [string]$flavor='ubuntu') {
    [pscustomobject]@{Name=$name; Default=$isDefault; Version=$version; State=$state; Flavor=$flavor}
}
function Reset-Case {
    $script:NexusDistro = 'Ubuntu-24.04'
    $script:registrations = @()
    $script:runningNames = @()
    $script:guestKinds = @{}
    $script:probed = @()
    $script:downloads = 0
    $script:registrationError = $false
}
function Get-NexusRegistrations {
    if ($script:registrationError) { throw '读取注册信息失败' }
    $script:registrations
}
function Get-NexusRunningDistros { $script:runningNames }
function Get-NexusGuestKind([string]$name) {
    $script:probed += $name
    if (-not $script:guestKinds.ContainsKey($name)) { throw "不应探测发行版 $name" }
    if ($script:guestKinds[$name] -eq 'error') { throw "读取发行版 $name 失败" }
    return $script:guestKinds[$name]
}
function Test-NexusWSLExecutable { $true }
function Test-NexusWSLStatus { $true }
function Test-NexusInstallOptions { $true }
function Install-NexusUbuntu {
    $script:downloads++
    $script:registrations += New-Registration 'Ubuntu-24.04'
    $script:guestKinds['Ubuntu-24.04'] = 'ready'
    return 0
}
function Enable-NexusWindowsFeatures { throw '测试不应启用系统组件' }
function Update-NexusWSL { throw '测试不应更新 WSL' }
function Install-NexusWSLPlatform { throw '测试不应安装 WSL' }

# 在旧实现上复现时，给原版 Windows 注册表查询提供相同数据。
function Get-ChildItem([string]$LiteralPath) {
    if ($LiteralPath -ne 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Lxss') { throw "未预期的注册表访问 $LiteralPath" }
    foreach ($item in $script:registrations) {
        $entry = [pscustomobject]@{ DistributionName=$item.Name; Version=$item.Version }
        $entry | Add-Member -MemberType ScriptMethod -Name GetValue -Value { param($key) $this.$key }
        $entry
    }
}
function Assert-Selected([string]$name, [int]$downloads=0) {
    if ((Initialize-NexusWSL) -ne 0 -or $script:downloads -ne $downloads -or $script:NexusDistro -ne $name) {
        throw "预期选择 $name 并下载 $downloads 次，实际选择 $script:NexusDistro 并下载 $script:downloads 次。"
    }
}

Reset-Case
$script:registrations = @(New-Registration 'Ubuntu' $true)
$script:runningNames = @('Ubuntu')
$script:guestKinds['Ubuntu'] = 'ready'
Assert-Selected 'Ubuntu'

# 同时有旧启动器未完成的下载。正式启动和只读预检都应继续识别原系统。
$script:registrations += New-Registration 'Ubuntu-24.04' $false 2 3
$plan = Show-NexusWSLPlan 6>&1 | Out-String
if ($plan -notmatch 'Ubuntu(?![-.])' -or $script:downloads -ne 0) { throw "预检未报告已有 Ubuntu：$plan" }
Assert-Selected 'Ubuntu'
if ($script:probed -contains 'Ubuntu-24.04') { throw '不应启动安装中的发行版' }

Reset-Case
Assert-Selected 'Ubuntu-24.04' 1

# 真正已安装面板的系统应优先，不因默认发行版改变而把用户带到空面板。
Reset-Case
$script:registrations = @((New-Registration '我的 Ubuntu' $true), (New-Registration 'Debian' $false 2 1 'debian'))
$script:runningNames = @('我的 Ubuntu','Debian')
$script:guestKinds = @{'我的 Ubuntu'='ready'; 'Debian'='managed'}
Assert-Selected 'Debian'
$script:guestKinds['Debian'] = 'ready'
Assert-Selected '我的 Ubuntu'

# 开发用默认系统仍在运行，原有面板在已经停止的非默认系统中。
Reset-Case
$script:registrations = @((New-Registration 'Ubuntu' $true), (New-Registration 'Debian' $false 2 1 'debian'))
$script:runningNames = @('Ubuntu')
$script:guestKinds = @{'Ubuntu'='ready'; 'Debian'='managed'}
$plan = Show-NexusWSLPlan 6>&1 | Out-String
if (($script:probed -join ',') -ne 'Ubuntu' -or $script:downloads -ne 0 -or $plan -notmatch 'Debian') {
    throw '只读预检应提示仍有停止的系统，并且只探测运行中的 Ubuntu'
}
$script:probed = @()
Assert-Selected 'Debian'
if (($script:probed -join ',') -ne 'Ubuntu,Debian') { throw '正式打开应先复用原有面板，再考虑新装' }
$script:probed = @()
$script:guestKinds['Ubuntu'] = 'managed'
Assert-Selected 'Ubuntu'
if (($script:probed -join ',') -ne 'Ubuntu') { throw '已经找到运行中的面板时不应再唤醒其他系统' }
$script:runningNames = @()
$script:guestKinds['Ubuntu'] = 'ready'
$script:probed = @()
$plan = Show-NexusWSLPlan 6>&1 | Out-String
if ($script:probed.Count -ne 0 -or $plan -notmatch 'Ubuntu' -or $plan -notmatch 'Debian') { throw '全部停止时预检不能唤醒任一系统' }
Assert-Selected 'Debian'

# 自定义名称的导入发行版没有 Flavor 元数据，仍应通过客体探测识别。
Reset-Case
$script:registrations = @(New-Registration 'Research Linux' $true 2 1 '')
$script:guestKinds = @{'Research Linux'='ready'}
$plan = Show-NexusWSLPlan 6>&1 | Out-String
if ($script:downloads -ne 0 -or $script:probed.Count -ne 0 -or $plan -notmatch 'Research Linux') {
    throw "只读预检应说明现有停止的发行版并避免唤醒：$plan"
}
Assert-Selected 'Research Linux'

function Assert-ExistingBlocked {
    $blocked = $false
    try { $null = Initialize-NexusWSL } catch { $blocked = $true }
    if (-not $blocked -or $script:downloads -ne 0) { throw "已有不可用发行版或读取失败时误触新装，下载 $script:downloads 次" }
}
foreach ($kind in 'unsupported','needs-systemd','error') {
    Reset-Case
    $script:registrations = @(New-Registration '我的系统' $true 2 1 '')
    $script:runningNames = @('我的系统')
    $script:guestKinds = @{'我的系统'=$kind}
    Assert-ExistingBlocked
}

Reset-Case
$script:registrationError = $true
Assert-ExistingBlocked

Reset-Case
$script:registrations = @(New-Registration 'Ubuntu-24.04' $false 2 3)
Assert-ExistingBlocked
if ($script:probed.Count -ne 0) { throw '不应探测正在安装的系统' }

Reset-Case
$script:registrations = @(New-Registration 'Ubuntu' $true 1 1)
Assert-ExistingBlocked
if ($script:probed.Count -ne 0) { throw '不应启动 WSL1 的发行版' }

# 容器工具托管的内部系统不参与用户面板安装。
Reset-Case
$script:registrations = @((New-Registration 'docker-desktop' $true 2 1 ''), (New-Registration 'podman-machine-default' $false 2 1 ''))
$script:runningNames = @('docker-desktop','podman-machine-default')
Assert-Selected 'Ubuntu-24.04' 1
if ($script:probed -contains 'docker-desktop' -or $script:probed -contains 'podman-machine-default') {
    throw '不应打开容器工具的内部发行版'
}

Write-Host '通过：默认 Ubuntu 复用、安装中对象、空白新装、多发行版、导入名称、停机预检、内部环境、错误保护。'

# 无法检查的另一套系统可能持有原面板，不可悄悄改为全新安装。
Reset-Case
$script:registrations = @((New-Registration 'Ubuntu' $true), (New-Registration 'Debian' $false))
$script:guestKinds = @{'Ubuntu'='ready'; 'Debian'='error'}
Assert-ExistingBlocked
$script:guestKinds = @{'Ubuntu'='error'; 'Debian'='managed'}
Assert-Selected 'Debian'
Write-Host '通过：混合发行版检测失败不会误装空面板。'
