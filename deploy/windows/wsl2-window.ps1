# Windows 云卡安装窗口。仅处理安装器的结构化消息，所有系统操作均由独立工作进程执行。
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName PresentationFramework,PresentationCore,WindowsBase
$layout = @'
<Window xmlns="http://schemas.microsoft.com/winfx/2006/xaml/presentation" xmlns:x="http://schemas.microsoft.com/winfx/2006/xaml"
    Title="星穹算力台 · 云卡安装" Width="660" Height="480" MinWidth="440" MinHeight="400"
    FontFamily="Microsoft YaHei UI" FontSize="14" Foreground="#17273D" Background="White"
    UseLayoutRounding="True" WindowStartupLocation="CenterScreen">
  <Window.Resources>
    <Style x:Key="ButtonBase" TargetType="Button">
      <Setter Property="BorderThickness" Value="0"/><Setter Property="Padding" Value="18,8"/>
      <Setter Property="Cursor" Value="Hand"/><Setter Property="MinHeight" Value="36"/>
      <Setter Property="Template"><Setter.Value><ControlTemplate TargetType="Button">
        <Border x:Name="surface" CornerRadius="7" Background="{TemplateBinding Background}" Padding="{TemplateBinding Padding}">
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
      <GeometryDrawing Brush="#525BE8" Geometry="M4,0 H28 Q32,0 32,4 V28 Q32,32 28,32 H4 Q0,32 0,28 V4 Q0,0 4,0 Z"/>
      <GeometryDrawing Brush="White" Geometry="M16,4 L18.5,13 L27,16 L18.5,18.5 L16,28 L13.5,18.5 L5,16 L13.5,13 Z"/>
    </DrawingGroup></DrawingImage.Drawing></DrawingImage>
  </Window.Resources>
  <Window.Icon><StaticResource ResourceKey="AppIcon"/></Window.Icon>
  <Grid><Grid.RowDefinitions><RowDefinition Height="Auto"/><RowDefinition Height="*"/><RowDefinition Height="Auto"/></Grid.RowDefinitions>
    <Border Grid.Row="0" ClipToBounds="True"><Border.Background><LinearGradientBrush StartPoint="0,0" EndPoint="1,0.6">
      <GradientStop Color="#17243E" Offset="0"/><GradientStop Color="#29365B" Offset=".65"/><GradientStop Color="#383B66" Offset="1"/>
    </LinearGradientBrush></Border.Background>
    <Grid>
      <Canvas ClipToBounds="True" IsHitTestVisible="False">
        <Ellipse Width="260" Height="75" Canvas.Right="-60" Canvas.Top="-8" Stroke="#426C80B5" StrokeThickness="1.3"><Ellipse.RenderTransform><RotateTransform Angle="-23"/></Ellipse.RenderTransform></Ellipse>
        <Ellipse Width="260" Height="75" Canvas.Right="-78" Canvas.Top="17" Stroke="#346C80B5" StrokeThickness="1.3"><Ellipse.RenderTransform><RotateTransform Angle="-23"/></Ellipse.RenderTransform></Ellipse>
      </Canvas>
      <StackPanel Margin="26,18,26,19">
        <StackPanel Orientation="Horizontal"><Image Source="{StaticResource AppIcon}" Width="21" Height="21"/><TextBlock Text="星穹算力台" Foreground="#E5E9FF" FontSize="13" Margin="8,0,0,0" VerticalAlignment="Center"/></StackPanel>
        <TextBlock Text="云卡安装" Foreground="White" FontWeight="SemiBold" FontSize="25" Margin="0,6,0,0"/>
      </StackPanel>
    </Grid></Border>
    <ScrollViewer x:Name="ContentScroll" Grid.Row="1" VerticalScrollBarVisibility="Auto">
      <StackPanel Margin="26,18,26,14">
        <DockPanel LastChildFill="True"><TextBlock x:Name="Elapsed" DockPanel.Dock="Right" VerticalAlignment="Center" Foreground="#55657A" FontSize="12"/>
          <TextBlock x:Name="Heading" Text="准备安装" TextWrapping="Wrap" FontWeight="SemiBold" FontSize="21"/></DockPanel>
        <TextBlock x:Name="Message" Text="优先使用已有的 WSL2 环境，检查并补齐云卡面板所需组件。" TextWrapping="Wrap" Foreground="#536176" Margin="0,5,0,0"/>
        <UniformGrid x:Name="Track" Columns="4" Height="5" Visibility="Collapsed" Margin="0,10,0,0"/>
        <Border Margin="0,15,0,0" BorderBrush="#DFE5EF" BorderThickness="1" CornerRadius="9" Background="#F8FAFD" Padding="13,5">
          <StackPanel x:Name="Steps"/>
        </Border>
        <TextBox x:Name="Details" AutomationProperties.Name="安装详情" Margin="0,10,0,0" Padding="10,7"
            IsReadOnly="True" TextWrapping="Wrap" Height="100" Visibility="Collapsed"
            VerticalScrollBarVisibility="Auto" Background="#F7F8FD" BorderBrush="#E1E5EF" Foreground="#48586D"
            FontFamily="Consolas, Microsoft YaHei UI" FontSize="12"/>
      </StackPanel>
    </ScrollViewer>
    <Border Grid.Row="2" BorderThickness="0,1,0,0" BorderBrush="#E4E8F0" Padding="23,12" Background="#FCFCFE">
      <DockPanel><Button x:Name="Action" DockPanel.Dock="Right" Content="开始安装或打开" Style="{StaticResource ButtonBase}"
          Background="#4D55DB" Foreground="White" FontWeight="SemiBold" MinWidth="118" IsDefault="True"/>
        <StackPanel Orientation="Horizontal"><Button x:Name="DetailsToggle" Content="查看详情" Style="{StaticResource ButtonBase}" Padding="8,5"
          Background="Transparent" Foreground="#465779" HorizontalAlignment="Left" IsEnabled="False"/>
        <TextBlock x:Name="MinimizeHint" Text="安装期间可最小化" FontSize="12" Foreground="#596B82" Margin="10,0,0,0" VerticalAlignment="Center" Visibility="Collapsed"/></StackPanel></DockPanel>
    </Border>
  </Grid>
</Window>
'@
$window = [Windows.Markup.XamlReader]::Parse($layout)
$window.Height = [Math]::Min($window.Height, [Windows.SystemParameters]::WorkArea.Height)
$window.Width = [Math]::Min($window.Width, [Windows.SystemParameters]::WorkArea.Width)
$controls = @{}
foreach ($name in 'Heading','Message','Elapsed','Track','Steps','Details','DetailsToggle','Action','MinimizeHint','ContentScroll') {
    $controls[$name] = $window.FindName($name)
}
$phases = [ordered]@{ wsl='WSL 环境'; panel='云卡面板'; cli='官方 Colab CLI'; ready='就绪检查' }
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

$session = @{ Mode='idle'; Stage=''; Url=''; Worker=$null; Lock=$null; NextLine=$null; Clock=[Diagnostics.Stopwatch]::new()
    History=[Collections.Generic.Queue[string]]::new(); LastMessage=''; ExpandedBy=0 }
function Paint-Steps {
    $passed = $true
    foreach ($key in $phases.Keys) {
        $row = $rows[$key]
        if ($key -eq $session.Stage) { $passed = $false }
        if ($session.Mode -eq 'ready' -or ($session.Stage -and $passed)) {
            $status='已完成'; $symbol='✓'; $ink='#13735B'; $fill='#DBF3EB'; $track='#409B80'
        } elseif ($key -eq $session.Stage) {
            $status='进行中'; $symbol='●'; $ink='#4E52D2'; $fill='#E6E7FC'; $track='#646AE1'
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
    $session.Mode = $mode; $controls.Heading.Text = $title; $controls.Message.Text = $message
    $controls.Track.Visibility = 'Visible'
    $controls.MinimizeHint.Visibility = if ($mode -eq 'working') { 'Visible' } else { 'Collapsed' }
    if ($mode -ne 'working') { $session.Clock.Stop() }
    Show-Elapsed
    switch ($mode) {
        'working' {
            $controls.Action.Content = if ($session.Url) { '打开面板' } else { '正在安装' }
            $controls.Action.IsEnabled = [bool]$session.Url
        }
        'ready' { $controls.Action.Content = '打开面板'; $controls.Action.IsEnabled = $true }
        'restart' { $controls.Action.Content = '关闭'; $controls.Action.IsEnabled = $true }
        'failed' { $session.Url = ''; $controls.Action.Content = '重试'; $controls.Action.IsEnabled = -not $session.Worker }
    }
    Paint-Steps
    Add-History $message
}
function Get-PanelAddress([string]$value) {
    if ($value -cmatch '^http://127\.0\.0\.1:([0-9]{1,5})/$') {
        $port = [int]$Matches[1]
        if ($port -gt 0 -and $port -le 65535) { return $value }
    }
    return ''
}
function Receive-Progress([string]$line) {
    if (-not $line.StartsWith('NEXUS_EVENT ') -or $line.Length -gt 2048) { return }
    try { $eventData = $line.Substring(12) | ConvertFrom-Json -ErrorAction Stop } catch { return }
    if ($eventData.stage -notin $phases.Keys -or $eventData.type -notin 'stage','activity','panel','ready','restart','error') { return }
    $summary = ([string]$eventData.message -replace '[\x00-\x1f\x7f]',' ').Trim()
    if ($summary -match '(?i)://|\bbearer\s|(?:token|password|secret|密钥|令牌)\s*[:=]|sk-[a-z0-9]{8}') { $summary = '' }
    if ($summary.Length -gt 240) { $summary = $summary.Substring(0,240) + '…' }
    $session.Stage = [string]$eventData.stage
    switch ($eventData.type) {
        'restart' { Set-InstallState restart '需要重启 Windows' '请先保存工作，重启电脑后再次打开云卡安装器。'; return }
        'error' {
            if (-not $summary) { $summary = '当前步骤未完成。检查 Windows 和网络状态后重试。' }
            Set-InstallState failed '安装未完成' $summary; return
        }
        { $_ -in 'ready','panel' } {
            $address = Get-PanelAddress $eventData.url
            if (-not $address) { return }
            $session.Url = $address
            if ($_ -eq 'ready') {
                Set-InstallState ready '云卡面板已就绪' ('面板地址 ' + $address + '　使用期间请保留本窗口。')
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
    if ($session.Lock) { $session.Lock.Dispose(); $session.Lock = $null }
}
function Start-Installation {
    $session.Stage = 'wsl'; $session.Url = ''; $session.History.Clear(); $session.LastMessage = ''
    $session.Clock.Restart()
    Set-InstallState working '正在检查 WSL 环境' '正在识别本机已有的 Linux 发行版。'
    $worker = $null
    try {
        $appData = [Environment]::GetFolderPath('LocalApplicationData')
        $lockDirectory = [IO.Directory]::CreateDirectory((Join-Path $appData 'ColabNexus'))
        $session.Lock = Acquire-InstallLock (Join-Path $lockDirectory.FullName 'wsl2-install.lock')
        if (-not $session.Lock) {
            Set-InstallState failed '已有云卡窗口正在使用' '请继续使用原来的云卡窗口。关闭原窗口后，可回到这里重试。'
            return
        }
        $info = [Diagnostics.ProcessStartInfo]::new()
        $info.FileName = Join-Path ([Environment]::SystemDirectory) 'WindowsPowerShell\v1.0\powershell.exe'
        $info.Arguments = '-NoLogo -NoProfile -NonInteractive -ExecutionPolicy RemoteSigned -File "' + (Join-Path $PSScriptRoot 'install-wsl2.ps1') + '" -GuiWorker'
        $info.WorkingDirectory = $PSScriptRoot
        $info.UseShellExecute = $false; $info.CreateNoWindow = $true
        $info.RedirectStandardInput = $true; $info.RedirectStandardOutput = $true; $info.RedirectStandardError = $true
        $info.StandardOutputEncoding = [Text.UTF8Encoding]::new($false)
        $worker = [Diagnostics.Process]::Start($info)
        $session.Worker = $worker
        # stderr 可含包索引或系统诊断，持续排空且不保存、不展示。
        $worker.BeginErrorReadLine()
        $session.NextLine = $worker.StandardOutput.ReadLineAsync()
    } catch {
        if ($worker) { $worker.StandardInput.Close(); $worker.Dispose() }
        $session.Worker = $null
        Release-InstallLock
        Set-InstallState failed '无法启动安装' '请确认 Windows PowerShell 可以运行，再次尝试。'
    }
}
function Update-Window {
    if (-not $session.Worker) { return }
    if ($session.Clock.IsRunning) { Show-Elapsed }
    # 每次调度限制读取行数，下载工具连续输出时也保持窗口响应。
    for ($i=0; $i -lt 48 -and $session.NextLine -and $session.NextLine.IsCompleted; $i++) {
        $line = $session.NextLine.GetAwaiter().GetResult()
        if ($null -eq $line) { $session.NextLine = $null; break }
        Receive-Progress $line
        $session.NextLine = $session.Worker.StandardOutput.ReadLineAsync()
    }
    if ($session.NextLine -or -not $session.Worker.HasExited) { return }
    $code = $session.Worker.ExitCode
    $session.Worker.Dispose(); $session.Worker = $null
    Release-InstallLock
    if ($code -eq 3010) { Set-InstallState restart '需要重启 Windows' '请先保存工作，重启电脑后再次打开云卡安装器。' }
    elseif ($session.Mode -eq 'failed') { $controls.Action.IsEnabled = $true }
    elseif ($session.Mode -ne 'restart') {
        Set-InstallState failed '云卡会话已结束' ("工作进程已退出（代码 $code）。可以重试并重新连接面板。")
    }
}

$controls.Action.Add_Click({
    if ($session.Mode -eq 'restart') { $window.Close(); return }
    if ($session.Url) {
        try { Start-Process -FilePath $session.Url }
        catch { $controls.Message.Text = '请在浏览器打开 ' + $session.Url }
    } elseif (-not $session.Worker) { Start-Installation }
})
$controls.DetailsToggle.Add_Click({
    if ($controls.Details.Visibility -eq 'Visible') {
        $controls.Details.Visibility = 'Collapsed'; $controls.DetailsToggle.Content = '查看详情'
        if ($window.WindowState -eq 'Normal') { $window.Height = [Math]::Max($window.MinHeight, $window.Height - $session.ExpandedBy) }
        $session.ExpandedBy = 0
    } else {
        $controls.Details.Text = $session.History.ToArray() -join [Environment]::NewLine
        $controls.Details.Visibility = 'Visible'; $controls.DetailsToggle.Content = '收起详情'
        if ($window.WindowState -eq 'Normal') {
            $session.ExpandedBy = [Math]::Max(0, [Math]::Min(110, [Windows.SystemParameters]::WorkArea.Bottom - $window.Top - $window.Height))
            $window.Height += $session.ExpandedBy
        }
        $controls.ContentScroll.UpdateLayout(); $controls.ContentScroll.ScrollToBottom()
    }
})
$window.Add_Closing({
    param($sender,$eventArgs)
    if ($session.Mode -eq 'working' -and $session.Worker) {
        $eventArgs.Cancel = $true
        $window.WindowState = 'Minimized'
    }
})
$timer = [Windows.Threading.DispatcherTimer]::new()
$timer.Interval = [TimeSpan]::FromMilliseconds(180)
$timer.Add_Tick({ Update-Window })
Paint-Steps
$timer.Start()
try { [void]$window.ShowDialog() } finally {
    $timer.Stop()
    if ($session.Worker) {
        $session.Worker.StandardInput.Close()
        [void]$session.Worker.WaitForExit(7000)
        $session.Worker.Dispose()
    }
    Release-InstallLock
}
