# 统一启动器只接收受控进度，系统检测与补装由独立工作进程执行。
param([string]$NativeAddress = '', [switch]$NoAutoOpen, [string]$DataDir = '')
$ErrorActionPreference = 'Stop'
# 启动窗口创建前无处显示依赖错误，交给外层 EXE 提示。
try {
    Add-Type -AssemblyName PresentationFramework,PresentationCore,WindowsBase
} catch {
    exit 41
}
$layout = @'
<Window xmlns="http://schemas.microsoft.com/winfx/2006/xaml/presentation" xmlns:x="http://schemas.microsoft.com/winfx/2006/xaml"
    Title="星穹算力台 · 启动器" Width="654" Height="536" MinWidth="450" MinHeight="408"
    FontFamily="Microsoft YaHei UI" FontSize="14" Foreground="#17273D" Background="#F6F8FD"
    UseLayoutRounding="True" WindowStartupLocation="CenterScreen">
  <Window.Resources>
    <Style x:Key="ButtonBase" TargetType="Button">
      <Setter Property="BorderThickness" Value="0"/><Setter Property="Padding" Value="18,8"/>
      <Setter Property="Cursor" Value="Hand"/><Setter Property="MinHeight" Value="36"/>
      <Setter Property="Template"><Setter.Value><ControlTemplate TargetType="Button">
        <Border x:Name="surface" CornerRadius="9" Background="{TemplateBinding Background}" Padding="{TemplateBinding Padding}">
          <ContentPresenter HorizontalAlignment="Center" VerticalAlignment="Center"/>
        </Border>
        <ControlTemplate.Triggers>
          <Trigger Property="IsMouseOver" Value="True"><Setter TargetName="surface" Property="Opacity" Value=".87"/></Trigger>
          <Trigger Property="IsPressed" Value="True"><Setter TargetName="surface" Property="Opacity" Value=".75"/></Trigger>
          <Trigger Property="IsEnabled" Value="False"><Setter TargetName="surface" Property="Opacity" Value=".45"/></Trigger>
        </ControlTemplate.Triggers>
      </ControlTemplate></Setter.Value></Setter>
    </Style>
    <DrawingImage x:Key="AppIcon"><DrawingImage.Drawing><DrawingGroup>
      <GeometryDrawing Brush="#2D68FA" Geometry="M4,0 H28 Q32,0 32,4 V28 Q32,32 28,32 H4 Q0,32 0,28 V4 Q0,0 4,0 Z"/>
      <GeometryDrawing Brush="White" Geometry="M16,4 L18.5,13 L27,16 L18.5,18.5 L16,28 L13.5,18.5 L5,16 L13.5,13 Z"/>
    </DrawingGroup></DrawingImage.Drawing></DrawingImage>
  </Window.Resources>
  <Window.Icon><StaticResource ResourceKey="AppIcon"/></Window.Icon>
  <Grid Background="#F6F8FD"><Grid.RowDefinitions><RowDefinition Height="Auto"/><RowDefinition Height="*"/><RowDefinition Height="Auto"/></Grid.RowDefinitions>
    <Border Grid.Row="0" ClipToBounds="True"><Border.Background><LinearGradientBrush StartPoint="0,0" EndPoint="1,0.6">
      <GradientStop Color="#0E244A" Offset="0"/><GradientStop Color="#133974" Offset=".65"/><GradientStop Color="#215ADE" Offset="1"/>
    </LinearGradientBrush></Border.Background>
    <Grid>
      <Canvas ClipToBounds="True" IsHitTestVisible="False">
        <Ellipse Width="260" Height="75" Canvas.Right="-60" Canvas.Top="-8" Stroke="#426C80B5" StrokeThickness="1.3"><Ellipse.RenderTransform><RotateTransform Angle="-23"/></Ellipse.RenderTransform></Ellipse>
        <Ellipse Width="260" Height="75" Canvas.Right="-78" Canvas.Top="17" Stroke="#346C80B5" StrokeThickness="1.3"><Ellipse.RenderTransform><RotateTransform Angle="-23"/></Ellipse.RenderTransform></Ellipse>
      </Canvas>
      <StackPanel Margin="26,18,26,19">
        <StackPanel Orientation="Horizontal"><Image Source="{StaticResource AppIcon}" Width="21" Height="21"/><TextBlock Text="星穹算力台" Foreground="#E5E9FF" FontSize="13" Margin="8,0,0,0" VerticalAlignment="Center"/></StackPanel>
        <TextBlock x:Name="BrandTitle" Text="启动云卡面板" Foreground="White" FontWeight="SemiBold" FontSize="25" Margin="0,6,0,0"/>
      </StackPanel>
    </Grid></Border>
    <ScrollViewer x:Name="ContentScroll" Grid.Row="1" VerticalScrollBarVisibility="Auto">
      <StackPanel Margin="26,18,26,14">
        <DockPanel LastChildFill="True"><TextBlock x:Name="Elapsed" DockPanel.Dock="Right" VerticalAlignment="Center" Foreground="#55657A" FontSize="12"/>
          <TextBlock x:Name="Heading" Text="正在检查运行环境" TextWrapping="Wrap" FontWeight="SemiBold" FontSize="21"/></DockPanel>
        <TextBlock x:Name="Message" Text="自动查找已有面板，按需补齐依赖。就绪后会自动打开浏览器。" TextWrapping="Wrap" Foreground="#536176" Margin="0,5,0,0"/>
        <UniformGrid x:Name="Track" Columns="4" Height="5" Visibility="Collapsed" Margin="0,10,0,0"/>
        <Border x:Name="StepsBox" Margin="0,15,0,0" BorderBrush="#DFE5EF" BorderThickness="1" CornerRadius="9" Background="White" Padding="14,7">
          <StackPanel x:Name="Steps"/>
        </Border>
        <Border x:Name="PanelLink" Visibility="Collapsed" Margin="0,10,0,0" CornerRadius="8" Padding="12,9" Background="#E6EFFF">
          <DockPanel>
            <Button x:Name="Copy" Content="复制地址" DockPanel.Dock="Right" Style="{StaticResource ButtonBase}"
              Background="#FFFFFF" Foreground="#1E52CA" MinHeight="28" Padding="10,4" FontSize="12"/>
            <TextBlock x:Name="Address" VerticalAlignment="Center" Foreground="#184397" FontFamily="Consolas, Microsoft YaHei UI" FontSize="14"/>
          </DockPanel>
        </Border>
        <TextBox x:Name="Details" AutomationProperties.Name="安装详情" Margin="0,10,0,0" Padding="10,7"
            IsReadOnly="True" TextWrapping="Wrap" Height="100" Visibility="Collapsed"
            VerticalScrollBarVisibility="Auto" Background="#F7F8FD" BorderBrush="#E1E5EF" Foreground="#48586D"
            FontFamily="Consolas, Microsoft YaHei UI" FontSize="12"/>
      </StackPanel>
    </ScrollViewer>
    <Border Grid.Row="2" BorderThickness="0,1,0,0" BorderBrush="#DFE5F2" Padding="20,12" Background="White">
      <DockPanel LastChildFill="False">
        <Button x:Name="Action" DockPanel.Dock="Right" Content="正在检查" Style="{StaticResource ButtonBase}"
          Background="#245BE0" Foreground="White" FontWeight="SemiBold" MinWidth="114" IsEnabled="False"/>
        <Button x:Name="DetailsToggle" Content="查看详情" DockPanel.Dock="Left" Style="{StaticResource ButtonBase}" Padding="8,5"
          Background="#EDF2FA" Foreground="#385073" IsEnabled="False"/>
        <Button x:Name="Native" Content="自有主机面板" DockPanel.Dock="Left" Style="{StaticResource ButtonBase}" Padding="12,5"
          Background="Transparent" Foreground="#244E98" IsEnabled="False"
          ToolTip="使用 Windows 原生面板。与云卡面板的账号、口令和设置分别保存。"/>
        <TextBlock x:Name="MinimizeHint" Text="可最小化" FontSize="12" Foreground="#596B82" Margin="8,0,0,0" VerticalAlignment="Center" Visibility="Collapsed"/>
      </DockPanel>
    </Border>
  </Grid>
</Window>
'@
$window = [Windows.Markup.XamlReader]::Parse($layout)
$window.Height = [Math]::Min($window.Height, [Windows.SystemParameters]::WorkArea.Height)
$window.Width = [Math]::Min($window.Width, [Windows.SystemParameters]::WorkArea.Width)
$controls = @{}
foreach ($name in 'Heading','Message','Elapsed','Track','Steps','Details','DetailsToggle','Action','MinimizeHint','ContentScroll','BrandTitle','StepsBox','PanelLink','Copy','Address','Native') {
    $controls[$name] = $window.FindName($name)
}
$phases = [ordered]@{ wsl='Windows 与 WSL2'; panel='云卡面板'; cli='官方 Colab CLI'; ready='就绪检查' }
$rows = @{}
foreach ($key in $phases.Keys) {
    $segment = [Windows.Controls.Border]::new()
    $segment.CornerRadius = 2; $segment.Margin = '0,0,3,0'
    [void]$controls.Track.Children.Add($segment)
    $row = [Windows.Controls.DockPanel]::new()
    $row.Margin = '1,5'
    $state = [Windows.Controls.TextBlock]::new()
    $state.VerticalAlignment = 'Center'; $state.FontSize = 12
    [Windows.Controls.DockPanel]::SetDock($state,'Right')
    [void]$row.Children.Add($state)
    $circle = [Windows.Controls.Border]::new()
    $circle.Width = 22; $circle.Height = 22; $circle.CornerRadius = 11; $circle.Margin = '0,0,10,0'
    $mark = [Windows.Controls.TextBlock]::new()
    $mark.HorizontalAlignment = 'Center'; $mark.VerticalAlignment = 'Center'; $mark.FontSize = 12
    $circle.Child = $mark
    [void]$row.Children.Add($circle)
    $label = [Windows.Controls.TextBlock]::new()
    $label.VerticalAlignment = 'Center'; $label.Text = $phases[$key]
    [void]$row.Children.Add($label); [void]$controls.Steps.Children.Add($row)
    $rows[$key] = @{State=$state; Circle=$circle; Mark=$mark; Segment=$segment}
}

$script:windowTimer = $null
$session = @{ Mode='idle'; Stage=''; Url=''; Worker=$null; Lock=$null; NextLine=$null; Clock=[Diagnostics.Stopwatch]::new()
    History=[Collections.Generic.Queue[string]]::new(); LastMessage=''; ExpandedBy=0
    Opened=$false; NativeRequested=$false; Wake=$null; OpenFailed=$false; StatusMessage=''; ReceivedProgress=$false }
function Paint-Steps {
    $passed = $true
    foreach ($key in $phases.Keys) {
        $row = $rows[$key]
        if ($key -eq $session.Stage) { $passed = $false }
        if ($session.Mode -eq 'ready' -or ($session.Stage -and $passed)) {
            $status='已完成'; $symbol='✓'; $ink='#13735B'; $fill='#DBF3EB'; $track='#409B80'
        } elseif ($key -eq $session.Stage) {
            $status='进行中'; $symbol='●'; $ink='#245BE0'; $fill='#E5EEFF'; $track='#3278F5'
            if ($session.Mode -in 'failed','restart') { $status='待处理'; $symbol='!'; $ink='#994922'; $fill='#FCEBDD'; $track='#C87549' }
        } else { $status='待检查'; $symbol='○'; $ink='#627287'; $fill='#E7EBF1'; $track='#E1E6EE' }
        $row.State.Text = $status; $row.State.Foreground = $ink
        $row.Mark.Text = $symbol; $row.Mark.Foreground = $ink; $row.Circle.Background = $fill
        $row.Segment.Background = $track
    }
}
function Add-History([string]$message) {
    if (-not $message -or $message -eq $session.LastMessage) { return }
    $session.LastMessage = $message
    if ($session.History.Count -ge 80) { [void]$session.History.Dequeue() }
    $session.History.Enqueue(('{0:mm\:ss}  {1}' -f $session.Clock.Elapsed,$message))
    if ($controls.Details.Visibility -eq 'Visible') {
        $controls.Details.Text = $session.History.ToArray() -join [Environment]::NewLine
        $controls.Details.ScrollToEnd()
    }
    $controls.DetailsToggle.IsEnabled = $true
}
function Show-Elapsed {
    $span = $session.Clock.Elapsed
    $step = [array]::IndexOf(@($phases.Keys), $session.Stage) + 1
    $controls.Elapsed.Text = '步骤 {0}/4　·　{1:D2}:{2:D2}' -f $step,[int][Math]::Floor($span.TotalMinutes),$span.Seconds
}
function Set-InstallState([string]$mode, [string]$title, [string]$message) {
    $session.StatusMessage = $message
    $session.Mode = $mode; $controls.Heading.Text = $title; $controls.Message.Text = $message
    $controls.Track.Visibility = 'Visible'
    $controls.Native.IsEnabled = $mode -ne 'working' -and ($mode -ne 'failed' -or -not $session.Worker)
    $controls.MinimizeHint.Visibility = if ($mode -eq 'working' -and $window.ActualWidth -ge 510) { 'Visible' } else { 'Collapsed' }
    if ($mode -ne 'working') { $session.Clock.Stop() }
    Show-Elapsed
    switch ($mode) {
        'working' {
            $controls.Action.Content = if ($session.Url) { '打开面板' } else { '正在准备' }
            $controls.Action.IsEnabled = [bool]$session.Url
        }
        'ready' { $controls.Action.Content = '打开面板'; $controls.Action.IsEnabled = $true }
        'restart' { $controls.Action.Content = '关闭'; $controls.Action.IsEnabled = $true }
        'failed' { $session.Url = ''; $controls.Action.Content = '重试'; $controls.Action.IsEnabled = -not $session.Worker }
    }
    $controls.PanelLink.Visibility = if ($session.Url) { 'Visible' } else { 'Collapsed' }
    $controls.Address.Text = $session.Url
    if ($session.Url -and $session.OpenFailed) { $controls.Message.Text = '浏览器未能打开。请复制下方地址到浏览器，或点「打开面板」重试。' }
    Paint-Steps
    Add-History $message
}
function Get-PanelAddress([string]$value) {
    if ($value -cmatch '^http://127\.0\.0\.1:([0-9]{1,5})/\z') {
        $port = [int]$Matches[1]
        if ($port -gt 0 -and $port -le 65535) { return $value }
    }
    return ''
}
function Open-NexusPanel {
    $address = Get-PanelAddress $session.Url
    if (-not $address) { return }
    try {
        Start-Process -FilePath $address -ErrorAction Stop
        $session.OpenFailed = $false
        $controls.Message.Text = $session.StatusMessage
    } catch {
        $session.OpenFailed = $true
        $controls.Message.Text = '无法打开默认浏览器。请复制下方地址，粘贴到浏览器中打开。'
    }
}
function Receive-Progress([string]$line) {
    if (-not $line.StartsWith('NEXUS_EVENT ') -or $line.Length -gt 2048) { return }
    try { $eventData = $line.Substring(12) | ConvertFrom-Json -ErrorAction Stop } catch { return }
    if ($eventData.stage -notin $phases.Keys -or $eventData.type -notin 'stage','activity','panel','ready','restart','error') { return }
    $summary = ([string]$eventData.message -replace '[\x00-\x1f\x7f]',' ').Trim()
    if ($summary -match '(?i)://|\bbearer\s|(?:token|password|secret|api[_-]?key|cookie|authorization|密钥|令牌)\s*[:=]|(?:sk-|hf_|gh[pousr]_|github_pat_)[a-z0-9_-]{8}') { $summary = '' }
    if ($summary.Length -gt 240) { $summary = $summary.Substring(0,240) + '…' }
    $session.ReceivedProgress = $true
    $session.Stage = [string]$eventData.stage
    switch ($eventData.type) {
        'restart' { Set-InstallState restart '需要重启 Windows' '请先保存工作，重启电脑后再次打开云卡安装器。'; return }
        'error' {
            if (-not $summary) { $summary = '当前步骤未完成。检查 Windows 和网络状态后重试。' }
            Set-InstallState failed '安装未完成' $summary; return
        }
        { $_ -in 'ready','panel' } {
            $address = Get-PanelAddress $eventData.url
            if (-not $address -or ($session.Url -and $session.Url -cne $address)) { return }
            $session.Url = $address
            if (-not $session.Opened) {
                # panel 只会在安装工作进程核对两端实例和就绪检查后发出。
                $session.Opened = $true
                Open-NexusPanel
            }
            if ($_ -eq 'ready') {
                Set-InstallState ready '云卡面板已就绪' '浏览器已打开。使用期间请保留本窗口，可以最小化。'
                return
            }
        }
    }
    if (-not $summary) { $summary = $phases[$session.Stage] }
    $titles = @{ wsl='正在准备 WSL 环境'; panel='正在准备云卡面板'; cli='正在准备官方 Colab CLI'; ready='正在验证本机连接' }
    Set-InstallState working $titles[$session.Stage] $summary
}
function Acquire-InstallLock([string]$file) {
    $stream = $null
    try {
        $stream = [IO.File]::Open($file, [IO.FileMode]::OpenOrCreate, [IO.FileAccess]::ReadWrite, [IO.FileShare]::ReadWrite)
        $stream.Lock(0, 1)
        return $stream
    } catch {
        if ($stream) { $stream.Dispose() }
        $failure = $_.Exception.GetBaseException()
        if ($failure -is [IO.IOException] -and ($failure.HResult -band 0xffff) -in 32,33) { return $null }
        throw
    }
}
function Release-InstallLock {
    if ($session.Wake) { $session.Wake.Dispose(); $session.Wake = $null }
    if ($session.Lock) { $session.Lock.Dispose(); $session.Lock = $null }
}

# 第二次双击只通知同一用户的原窗口。事件不携带网址或命令。
function Get-WindowSignal([string]$directory) {
    $hash = [Security.Cryptography.SHA256]::Create()
    try {
        $bytes = [Text.Encoding]::UTF8.GetBytes($directory.ToLowerInvariant())
        return 'Local\ColabNexus-' + [BitConverter]::ToString($hash.ComputeHash($bytes)).Replace('-', '')
    } finally { $hash.Dispose() }
}
# 与 Go 启动器（os.UserCacheDir / resolveLocalAppDataDir）统一默认目录口径：优先 %LOCALAPPDATA%，缺失时回退系统目录。
function Get-LocalAppDataDirectory {
    if (-not [string]::IsNullOrWhiteSpace($env:LOCALAPPDATA)) {
        try { return [IO.Path]::GetFullPath($env:LOCALAPPDATA.Trim()) } catch { return $env:LOCALAPPDATA.Trim() }
    }
    return [Environment]::GetFolderPath('LocalApplicationData')
}
# 原生模式按实际数据目录哈希派生唤醒事件，避免不同 COLAB_NEXUS_DATA_DIR 实例互相冲突或误唤醒。
function Get-NativeSignalDirectory([string]$explicitDataDir) {
    $candidate = $explicitDataDir
    if ([string]::IsNullOrWhiteSpace($candidate)) { $candidate = $env:COLAB_NEXUS_DATA_DIR }
    if ([string]::IsNullOrWhiteSpace($candidate)) {
        $appData = Get-LocalAppDataDirectory
        $candidate = Join-Path (Join-Path $appData 'ColabNexus') 'data'
    }
    try { $candidate = [IO.Path]::GetFullPath($candidate) } catch {}
    $trimmed = $candidate.TrimEnd('\', '/')
    if ($trimmed) { return $trimmed }
    return $candidate
}
function Get-NativeWindowSignal([string]$explicitDataDir) {
    return (Get-WindowSignal (Get-NativeSignalDirectory $explicitDataDir)) + '-native'
}
function Confirm-CancelWorkingClose {
    $answer = [Windows.MessageBox]::Show($window, '当前正在准备环境或安装依赖。确定要取消并关闭窗口吗？选「否」将继续留在当前窗口运行。', '取消并关闭', 'YesNo', 'Question', 'No')
    return $answer -eq 'Yes'
}
function Request-ExistingWindow([string]$name) {
    try {
        $wake = [Threading.EventWaitHandle]::OpenExisting($name)
        try { return $wake.Set() } finally { $wake.Dispose() }
    } catch { return $false }
}
function Start-WindowWorkerProcess([Diagnostics.ProcessStartInfo]$info) {
    # .NET Framework 4.x 在 UTF-8 代码页（CP65001）下重定向标准输入会自动向管道先发 3 字节 BOM，
    # 导致保活工作进程误读首字节。启动子进程前显式切为无 BOM 的 UTF8Encoding($false) 并于返回后恢复。
    if (-not ('NexusWorkerJob' -as [type])) {
        Add-Type -TypeDefinition @'
using System;
using System.ComponentModel;
using System.Runtime.InteropServices;

public sealed class NexusWorkerJob : IDisposable {
    private IntPtr _handle;

    [StructLayout(LayoutKind.Sequential)]
    private struct JOBOBJECT_BASIC_LIMIT_INFORMATION {
        public long PerProcessUserTimeLimit;
        public long PerJobUserTimeLimit;
        public uint LimitFlags;
        public UIntPtr MinimumWorkingSetSize;
        public UIntPtr MaximumWorkingSetSize;
        public uint ActiveProcessLimit;
        public UIntPtr Affinity;
        public uint PriorityClass;
        public uint SchedulingClass;
    }

    [StructLayout(LayoutKind.Sequential)]
    private struct IO_COUNTERS {
        public ulong ReadOperationCount;
        public ulong WriteOperationCount;
        public ulong OtherOperationCount;
        public ulong ReadTransferCount;
        public ulong WriteTransferCount;
        public ulong OtherTransferCount;
    }

    [StructLayout(LayoutKind.Sequential)]
    private struct JOBOBJECT_EXTENDED_LIMIT_INFORMATION {
        public JOBOBJECT_BASIC_LIMIT_INFORMATION BasicLimitInformation;
        public IO_COUNTERS IoInfo;
        public UIntPtr ProcessMemoryLimit;
        public UIntPtr JobMemoryLimit;
        public UIntPtr PeakProcessMemoryUsed;
        public UIntPtr PeakJobMemoryUsed;
    }

    [DllImport("kernel32.dll", CharSet = CharSet.Unicode, SetLastError = true)]
    private static extern IntPtr CreateJobObject(IntPtr lpJobAttributes, string lpName);

    [DllImport("kernel32.dll", SetLastError = true)]
    private static extern bool SetInformationJobObject(IntPtr hJob, int infoType, ref JOBOBJECT_EXTENDED_LIMIT_INFORMATION lpJobObjectInfo, uint cbJobObjectInfoLength);

    [DllImport("kernel32.dll", SetLastError = true)]
    private static extern bool AssignProcessToJobObject(IntPtr hJob, IntPtr hProcess);

    [DllImport("kernel32.dll", SetLastError = true)]
    private static extern bool TerminateJobObject(IntPtr hJob, uint uExitCode);

    [DllImport("kernel32.dll", SetLastError = true)]
    private static extern bool CloseHandle(IntPtr hObject);

    private const int JobObjectExtendedLimitInformation = 9;
    private const uint JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE = 0x00002000;

    public NexusWorkerJob() {
        _handle = CreateJobObject(IntPtr.Zero, null);
        if (_handle == IntPtr.Zero) throw new Win32Exception(Marshal.GetLastWin32Error());
        var info = new JOBOBJECT_EXTENDED_LIMIT_INFORMATION();
        info.BasicLimitInformation.LimitFlags = JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE;
        uint size = (uint)Marshal.SizeOf(typeof(JOBOBJECT_EXTENDED_LIMIT_INFORMATION));
        if (!SetInformationJobObject(_handle, JobObjectExtendedLimitInformation, ref info, size)) {
            int err = Marshal.GetLastWin32Error();
            CloseHandle(_handle);
            _handle = IntPtr.Zero;
            throw new Win32Exception(err);
        }
    }

    public bool Assign(IntPtr processHandle) {
        if (_handle == IntPtr.Zero || processHandle == IntPtr.Zero) return false;
        return AssignProcessToJobObject(_handle, processHandle);
    }

    public void Terminate(uint exitCode) {
        if (_handle != IntPtr.Zero) TerminateJobObject(_handle, exitCode);
    }

    public void Dispose() {
        if (_handle != IntPtr.Zero) {
            CloseHandle(_handle);
            _handle = IntPtr.Zero;
        }
    }
}
'@
    }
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
        } catch {}
    }
    try {
        $proc = [Diagnostics.Process]::Start($info)
        # 绑定 Win32 作业对象（JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE），取消关窗或窗口异常终止时自动回收整棵子进程树。
        try {
            $job = New-Object NexusWorkerJob
            if ($job.Assign($proc.Handle)) {
                $proc | Add-Member -NotePropertyName NexusJob -NotePropertyValue $job -Force
            } else {
                $job.Dispose()
            }
        } catch {}
        return $proc
    } finally {
        if ($changed -and $null -ne $previousEncoding) {
            try { [Console]::InputEncoding = $previousEncoding } catch {}
        }
    }
}
function Start-Installation {
    $session.Stage = 'wsl'; $session.Url = ''; $session.History.Clear(); $session.LastMessage = ''
    $session.Opened = $false; $session.OpenFailed = $false; $controls.Copy.Content = '复制地址'
    $session.ReceivedProgress = $false
    $session.Clock.Restart()
    Set-InstallState working '正在检查 WSL 环境' '正在识别本机已有的 Linux 发行版。'
    $worker = $null
    try {
        $appData = Get-LocalAppDataDirectory
        $lockDirectory = [IO.Directory]::CreateDirectory((Join-Path $appData 'ColabNexus'))
        if (Request-ExistingWindow (Get-NativeWindowSignal $DataDir)) {
            $session.Mode = 'forwarded'
            $window.Close()
            return
        }
        $session.Lock = Acquire-InstallLock (Join-Path $lockDirectory.FullName 'wsl2-install.lock')
        $signal = Get-WindowSignal $lockDirectory.FullName
        if (-not $session.Lock) {
            if (Request-ExistingWindow $signal) {
                $session.Mode = 'forwarded'
                $window.Close()
                return
            }
            Set-InstallState failed '已有云卡窗口正在使用' '请继续使用原来的云卡窗口。关闭原窗口后，可回到这里重试。'
            return
        }
        $session.Wake = [Threading.EventWaitHandle]::new($false, [Threading.EventResetMode]::AutoReset, $signal)
        $info = [Diagnostics.ProcessStartInfo]::new()
        $info.FileName = Join-Path ([Environment]::SystemDirectory) 'WindowsPowerShell\v1.0\powershell.exe'
        $info.Arguments = '-NoLogo -NoProfile -NonInteractive -ExecutionPolicy RemoteSigned -File "' + (Join-Path $PSScriptRoot 'install-wsl2.ps1') + '" -GuiWorker'
        $info.WorkingDirectory = $PSScriptRoot
        $info.UseShellExecute = $false; $info.CreateNoWindow = $true
        $info.RedirectStandardInput = $true; $info.RedirectStandardOutput = $true; $info.RedirectStandardError = $true
        $info.StandardOutputEncoding = New-Object System.Text.UTF8Encoding($false)
        $worker = Start-WindowWorkerProcess $info
        $session.Worker = $worker
        # stderr 可含包索引或系统诊断，持续排空且不保存、不展示。
        $worker.BeginErrorReadLine()
        $session.NextLine = $worker.StandardOutput.ReadLineAsync()
    } catch {
        if ($worker) { Stop-WindowWorker $worker }
        $session.Worker = $null
        Release-InstallLock
        Set-InstallState failed '无法启动安装' '请确认 Windows PowerShell 可以运行，再次尝试。'
    }
}
function Update-Window {
    if ($session.Wake -and $session.Wake.WaitOne(0)) {
        if ($window.WindowState -eq 'Minimized') { $window.WindowState = 'Normal' }
        $prior = $window.Topmost
        try { $window.Topmost = $true; [void]$window.Activate() }
        finally { $window.Topmost = $prior }
        if ($session.Url) { Open-NexusPanel }
    }
    if (-not $session.Worker) { return }
    if ($session.Clock.IsRunning) { Show-Elapsed }
    # 每次调度限制读取行数，下载工具连续输出时也保持窗口响应；捕获管道读取异常防止穿透 DispatcherTimer 崩溃。
    for ($i=0; $i -lt 48 -and $session.NextLine -and $session.NextLine.IsCompleted; $i++) {
        try {
            $line = $session.NextLine.GetAwaiter().GetResult()
        } catch {
            $session.NextLine = $null
            break
        }
        if ($null -eq $line) { $session.NextLine = $null; break }
        Receive-Progress $line
        try {
            $session.NextLine = $session.Worker.StandardOutput.ReadLineAsync()
        } catch {
            $session.NextLine = $null
            break
        }
    }
    if ($session.NextLine -or -not $session.Worker.HasExited) { return }
    $code = $session.Worker.ExitCode
    if ($session.Worker.PSObject.Properties['NexusJob'] -and $null -ne $session.Worker.NexusJob) {
        try { $session.Worker.NexusJob.Dispose() } catch {}
    }
    $session.Worker.Dispose(); $session.Worker = $null
    Release-InstallLock
    if ($code -eq 3010) { Set-InstallState restart '需要重启 Windows' '请先保存工作，重启电脑后再次打开云卡安装器。' }
    elseif (-not $session.ReceivedProgress) {
        Set-InstallState failed '安装程序未能启动' "未收到安装进度（代码 $code）。请检查 Windows PowerShell 和脚本运行策略，或联系设备管理员。"
    }
    elseif ($session.Mode -eq 'failed') { $controls.Action.IsEnabled = $true; $controls.Native.IsEnabled = $true }
    elseif ($session.Mode -ne 'restart') {
        Set-InstallState failed '云卡会话已结束' ("工作进程已退出（代码 $code）。可以重试并重新连接面板。")
    }
}

$controls.Action.Add_Click({
    if ($session.Mode -eq 'restart') { $window.Close(); return }
    if ($session.Url) { Open-NexusPanel }
    elseif (-not $session.Worker -and -not $NativeAddress) { Start-Installation }
})
$controls.Copy.Add_Click({
    try {
        [Windows.Clipboard]::SetText($session.Url)
        $controls.Copy.Content = '已复制'
    } catch { $controls.Message.Text = '剪贴板暂时不可用，请在浏览器输入下方地址。' }
})
$controls.Native.Add_Click({
    if ($session.Mode -eq 'working' -or $NativeAddress) { return }
    if ($session.Mode -eq 'ready') {
        $answer = [Windows.MessageBox]::Show($window, '切换后将关闭这个云卡窗口，WSL 可能在空闲时暂停。原生面板单独保存账号和设置。确定切换吗？', '切换到自有主机面板', 'YesNo', 'Question', 'No')
        if ($answer -ne 'Yes') { return }
    }
    $session.NativeRequested = $true
    $window.Close()
})
$controls.DetailsToggle.Add_Click({
    if ($controls.Details.Visibility -eq 'Visible') {
        $controls.Details.Visibility = 'Collapsed'; $controls.DetailsToggle.Content = '查看详情'
        if ($window.WindowState -eq 'Normal') { $window.Height = [Math]::Max($window.MinHeight, $window.Height - $session.ExpandedBy) }
        $session.ExpandedBy = 0
    } else {
        $controls.Details.Text = $session.History.ToArray() -join [Environment]::NewLine
        $controls.Details.Visibility = 'Visible'; $controls.DetailsToggle.Content = '收起详情'
        if ($window.WindowState -eq 'Normal' -and -not [double]::IsNaN($window.Top)) {
            $session.ExpandedBy = [Math]::Max(0.0, [Math]::Min(110.0, [Windows.SystemParameters]::WorkArea.Bottom - $window.Top - $window.Height))
            $window.Height += $session.ExpandedBy
        }
        $controls.ContentScroll.UpdateLayout(); $controls.ContentScroll.ScrollToBottom()
    }
})
$window.Add_Closing({
    param($sender,$eventArgs)
    if ($session.Mode -eq 'working' -and $session.Worker) {
        # 弹确认框期间先暂停 DispatcherTimer，避免后台就绪事件重入改变状态后被过期确认强关。
        $wasTimerRunning = $null -ne $script:windowTimer -and $script:windowTimer.IsEnabled
        if ($wasTimerRunning) { $script:windowTimer.Stop() }
        $confirmed = $false
        try {
            $confirmed = Confirm-CancelWorkingClose
        } finally {
            if ($wasTimerRunning -and (-not $confirmed -or $session.Mode -ne 'working')) {
                $script:windowTimer.Start()
            }
        }
        if (-not $confirmed -or $session.Mode -ne 'working') {
            $eventArgs.Cancel = $true
            return
        }
        $session.Mode = 'cancelled'
    }
})
$window.Add_Loaded({
    if ($session.Mode -ne 'idle') { return }
    if ($NativeAddress) {
        $session.Url = Get-PanelAddress $NativeAddress
        if (-not $session.Url) { throw '原生面板端口无效' }
        $session.Mode = 'native'
        $nativeSignal = Get-NativeWindowSignal $DataDir
        $session.Wake = [Threading.EventWaitHandle]::new($false,[Threading.EventResetMode]::AutoReset,$nativeSignal)
        $controls.BrandTitle.Text = '自有主机面板'
        $controls.Heading.Text = 'Windows 原生面板已就绪'
        $controls.Message.Text = '沿用本机原生面板的账号和设置。关闭这个窗口将退出本机面板。'
        $session.StatusMessage = $controls.Message.Text
        $controls.StepsBox.Visibility = 'Collapsed'
        $controls.DetailsToggle.Visibility = 'Collapsed'
        $controls.Native.Visibility = 'Collapsed'
        $controls.Address.Text = $session.Url
        $controls.PanelLink.Visibility = 'Visible'
        $controls.Action.Content = '打开面板'
        $controls.Action.IsEnabled = $true
        $window.MinHeight = 325
        $window.Height = 360
        if (-not $NoAutoOpen) { Open-NexusPanel }
    } else {
        Start-Installation
    }
})
function Stop-WindowWorker($worker) {
    $job = $null
    if ($worker.PSObject.Properties['NexusJob']) { $job = $worker.NexusJob }
    try {
        try { $worker.StandardInput.BaseStream.Flush() } catch {}
        try { $worker.StandardInput.BaseStream.Close() } catch {}
        try { $worker.StandardInput.Close() } catch {}
        if (-not $worker.WaitForExit(5000)) {
            if ($null -ne $job) {
                try { $job.Terminate(1) } catch {}
            } else {
                # 未绑定作业对象时回退至系统 taskkill /T /F 回收整棵子进程树，防止 wsl.exe 等孙进程孤儿化。
                try {
                    $taskkill = Join-Path ([Environment]::SystemDirectory) 'taskkill.exe'
                    if (Test-Path -LiteralPath $taskkill) {
                        $tkInfo = [Diagnostics.ProcessStartInfo]::new($taskkill, "/PID $($worker.Id) /T /F")
                        $tkInfo.UseShellExecute = $false
                        $tkInfo.CreateNoWindow = $true
                        $tkProc = [Diagnostics.Process]::Start($tkInfo)
                        try { [void]$tkProc.WaitForExit(3000) } finally { $tkProc.Dispose() }
                    }
                } catch {}
            }
            if (-not $worker.HasExited) {
                try { $worker.Kill() } catch { if (-not $worker.HasExited) { throw } }
            }
            if (-not $worker.WaitForExit(3000)) { throw '安装进程未能退出，请稍后再试。' }
        }
    } finally {
        if ($null -ne $job) { try { $job.Dispose() } catch {} }
        $worker.Dispose()
    }
}
function Close-Launcher {
    if ($session.Worker) {
        Stop-WindowWorker $session.Worker
        $session.Worker = $null
    }
    Release-InstallLock
}
Paint-Steps
# 测试在独立目录中点源脚本，通过 WPF 事件驱动控件，不显示桌面窗口。
if ($MyInvocation.InvocationName -eq '.') { return }
$timer = [Windows.Threading.DispatcherTimer]::new()
$timer.Interval = [TimeSpan]::FromMilliseconds(180)
$timer.Add_Tick({ Update-Window })
$script:windowTimer = $timer
$timer.Start()
try { [void]$window.ShowDialog() } finally {
    $timer.Stop()
    Close-Launcher
}
if ($session.NativeRequested) { exit 42 }
