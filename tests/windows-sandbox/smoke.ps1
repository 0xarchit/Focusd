$ErrorActionPreference = 'Stop'
$log = 'C:\FocusdResults\smoke.log'
$inputDirectory = 'C:\FocusdInput'
$version1 = Join-Path $inputDirectory 'focusd-setup-1.0.0.exe'
$version2 = Join-Path $inputDirectory 'focusd-setup-1.0.1.exe'
$launcher = Join-Path $inputDirectory 'launch-update.exe'
$install = Join-Path $env:APPDATA 'focusd'
$cli = Join-Path $install 'focusd.exe'
$uninstaller = Join-Path $install 'uninstall.exe'
$runKey = 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Run'
$uninstallKey = 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Uninstall\Focusd'
$toastKey = 'HKCU:\Software\Classes\AppUserModelId\Focusd.Desktop'
$toastLogo = Join-Path $install 'focusd-toast.png'
$legacyShortcut = Join-Path $env:APPDATA 'Microsoft\Windows\Start Menu\Programs\Startup\Focus Daemon.lnk'
$baseUserPath = '%USERPROFILE%\sandbox-tools;C:\Sandbox Dev\bin'
$expectedUserPath = $baseUserPath
$installedUserPath = "$baseUserPath;$install"
$unrelatedStartup = 'C:\SandboxTools\sentinel.exe'

function Write-Result($message) {
    # The host reads this mapped file while the guest writes it. A host read
    # can briefly prevent an append even though the test itself succeeded.
    for ($attempt = 0; ; $attempt++) {
        try {
            Add-Content -LiteralPath $log -Value $message -ErrorAction Stop
            return
        } catch [System.IO.IOException] {
            if ($attempt -ge 20) { throw }
            Start-Sleep -Milliseconds 50
        }
    }
}

function Assert-Result($condition, $description) {
    if (-not $condition) { throw $description }
    Write-Result "PASS $description"
}

function Wait-ForResult($condition, $description, $timeoutSeconds = 30) {
    $deadline = [DateTime]::UtcNow.AddSeconds($timeoutSeconds)
    do {
        if (& $condition) {
            Write-Result "PASS $description"
            return
        }
        Start-Sleep -Milliseconds 150
    } while ([DateTime]::UtcNow -lt $deadline)
    throw "Timed out waiting for $description"
}

function Get-StartupEntry {
    $entry = Get-ItemProperty -LiteralPath $runKey -Name focusd -ErrorAction SilentlyContinue
    if ($entry) { return $entry.focusd }
    return ''
}

function Get-InstalledVersion {
    $entry = Get-ItemProperty -LiteralPath $uninstallKey -Name DisplayVersion -ErrorAction SilentlyContinue
    if ($entry) { return $entry.DisplayVersion }
    return ''
}

function Test-DaemonRunning {
    return [bool](Get-Process -Name focusd_daemon -ErrorAction SilentlyContinue)
}

function Set-UserPath($value) {
    $key = [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey('Environment')
    try {
        $key.SetValue('Path', $value, [Microsoft.Win32.RegistryValueKind]::ExpandString)
    } finally {
        $key.Dispose()
    }
}

function Assert-UserRegistry($path) {
    $key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment')
    try {
        $actualPath = $key.GetValue('Path', $null, [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
        Assert-Result ($actualPath -ceq $path) 'user PATH contains exactly the expected entries'
        Assert-Result ($key.GetValueKind('Path') -eq 'ExpandString') 'user PATH retains its expansion type'
        Assert-Result ($key.GetValue('FocusdSmokeSentinel') -ceq 'keep') 'unrelated environment value is intact'
    } finally {
        $key.Dispose()
    }
    $run = Get-ItemProperty -LiteralPath $runKey -Name FocusdSmokeSentinel
    Assert-Result ($run.FocusdSmokeSentinel -ceq $unrelatedStartup) 'unrelated Run entry is intact'
}

function Assert-Payload($version) {
    foreach ($name in 'focusd.exe', 'focusd_daemon.exe') {
        $path = Join-Path $install $name
        $actual = (Get-FileHash -LiteralPath $path).Hash
        $expected = (Get-FileHash -LiteralPath (Join-Path $inputDirectory "$version\$name")).Hash
        Assert-Result ($actual -eq $expected) "$name matches the $version build"
        Assert-FocusdVersionInfo $path $version $name
    }
}

function Assert-FocusdVersionInfo($path, $version, $name) {
    $info = [Diagnostics.FileVersionInfo]::GetVersionInfo($path)
    $valid = $info.ProductName -ceq 'Focusd' -and $info.CompanyName -ceq '0xarchit' -and
        $info.OriginalFilename -ceq $name -and $info.ProductVersion -ceq $version -and
        $info.FileVersion -ceq "$version.0" -and $info.FileDescription -and $info.LegalCopyright
    Assert-Result $valid "$name publishes Windows version details for $version"
}

function Find-FocusdToast($title) {
    if (-not (Test-Path -LiteralPath $toastKey)) { return }
    $history = [Windows.UI.Notifications.ToastNotificationManager, Windows.UI.Notifications, ContentType = WindowsRuntime]::History
    foreach ($toast in $history.GetHistory('Focusd.Desktop')) {
        [xml]$content = $toast.Content.GetXml()
        $heading = $content.SelectSingleNode('/toast/visual/binding/text[1]')
        if ($heading -and $heading.InnerText -ceq $title) { return $content }
    }
}

function Invoke-Focusd($arguments) {
    $process = Start-Process -FilePath $cli -ArgumentList $arguments -PassThru -WindowStyle Hidden
    if (-not $process.WaitForExit(15000)) { throw "Focusd command '$arguments' timed out." }
    if ($process.ExitCode -ne 0) { throw "Focusd command '$arguments' failed (exit $($process.ExitCode))." }
}

function Assert-Notifications {
    Wait-ForResult { Test-Path -LiteralPath (Join-Path $install 'ipc.endpoint.json') } 'daemon publishes its endpoint'
    Invoke-Focusd 'focus 1'
    Write-Result 'Waiting for the one-minute focus timer and break reminder.'
    Wait-ForResult { Find-FocusdToast 'Pomodoro Complete!' } 'Windows notification history contains the Pomodoro completion toast' 100
    Wait-ForResult { Find-FocusdToast 'Break Reminder' } 'Windows notification history contains the break reminder' 35
    $reminder = Find-FocusdToast 'Break Reminder'
    Assert-Result ([bool]$reminder.SelectSingleNode('/toast/actions/action[@content="Snooze"]')) 'break reminder includes Snooze'
    Assert-Result ([bool]$reminder.SelectSingleNode('/toast/actions/action[@content="Dismiss"]')) 'break reminder includes Dismiss'
    $toast = Get-ItemProperty -LiteralPath $toastKey
    Assert-Result ($toast.DisplayName -ceq 'Focusd') 'Windows registered the Focusd notification identity'
    Assert-Result ($toast.IconUri -ceq $toastLogo) 'notification identity uses the bundled Focusd image'
    Add-Type -AssemblyName System.Drawing
    $bitmap = [System.Drawing.Image]::FromFile($toastLogo)
    try {
        Assert-Result ($bitmap.Width -eq 64 -and $bitmap.Height -eq 64) 'Windows can decode the notification image'
    } finally {
        $bitmap.Dispose()
    }
    foreach ($title in 'Pomodoro Complete!', 'Break Reminder') {
        $notification = Find-FocusdToast $title
        $image = $notification.SelectSingleNode('/toast/visual/binding/image[@placement="appLogoOverride"]')
        Assert-Result ($image -and ([uri]$image.GetAttribute('src')).LocalPath -ceq $toastLogo) "delivered '$title' toast references the Focusd image"
    }
}

function Wait-Installer($process) {
    if (-not $process.WaitForExit(30000)) { throw 'Installer did not finish within 30 seconds.' }
    Assert-Result ($process.ExitCode -eq 0) "installer returned success (exit $($process.ExitCode))"
}

function Invoke-SilentInstaller($path) {
    Wait-Installer (Start-Process -FilePath $path -ArgumentList '/S' -PassThru -WindowStyle Hidden)
}

function Invoke-Uninstall {
    $registration = Get-ItemProperty -LiteralPath $uninstallKey -Name QuietUninstallString
    Assert-Result ($registration.QuietUninstallString -ceq ('"{0}" /S' -f $uninstaller)) 'registered quiet uninstall points to the installed uninstaller with /S'
    Invoke-SilentInstaller $uninstaller
    # NSIS starts an uninstaller copy in TEMP, so the original process can
    # exit before cleanup completes.
    Wait-ForResult {
        -not (Test-Path -LiteralPath $uninstallKey) -and -not (Test-Path -LiteralPath $cli) -and
        -not (Test-Path -LiteralPath $uninstaller) -and -not (Test-Path -LiteralPath (Join-Path $install 'focusd_daemon.exe')) -and
        -not (Test-Path -LiteralPath $toastKey)
    } 'uninstall removes registration and executables'
    Assert-Result (-not (Get-StartupEntry)) 'uninstall removes sign-in startup'
    Assert-Result (-not (Test-DaemonRunning)) 'uninstall stops the daemon'
    Assert-Result (-not (Test-Path -LiteralPath $toastKey)) 'uninstall removes Focusd toast registration'
    Assert-Result (-not (Test-Path -LiteralPath $toastLogo)) 'uninstall removes the bundled notification image'
    Assert-Result (-not (Test-Path -LiteralPath $legacyShortcut)) 'uninstall removes the legacy startup shortcut'
    $environment = Get-ItemProperty -LiteralPath 'HKCU:\Environment'
    Assert-Result (-not $environment.PSObject.Properties['Path.focusd-backup']) 'uninstall removes the PATH backup after successful cleanup'
    Assert-UserRegistry $expectedUserPath
}

function Find-Control($process, $type, $name) {
    $root = [System.Windows.Automation.AutomationElement]::RootElement
    $processCondition = New-Object System.Windows.Automation.PropertyCondition(
        [System.Windows.Automation.AutomationElement]::ProcessIdProperty, $process.Id)
    $typeCondition = New-Object System.Windows.Automation.PropertyCondition(
        [System.Windows.Automation.AutomationElement]::ControlTypeProperty, $type)
    $deadline = [DateTime]::UtcNow.AddSeconds(15)
    do {
        if ($process.HasExited) { throw "Installer exited before showing '$name'." }
        foreach ($window in $root.FindAll([System.Windows.Automation.TreeScope]::Children, $processCondition)) {
            foreach ($control in $window.FindAll([System.Windows.Automation.TreeScope]::Descendants, $typeCondition)) {
                if ($control.Current.IsEnabled -and $control.Current.Name -match $name) { return $control }
            }
        }
        Start-Sleep -Milliseconds 125
    } while ([DateTime]::UtcNow -lt $deadline)
    foreach ($window in $root.FindAll([System.Windows.Automation.TreeScope]::Children, $processCondition)) {
        $names = @($window.FindAll([System.Windows.Automation.TreeScope]::Descendants, $typeCondition) |
            ForEach-Object { $_.Current.Name })
        Write-Result "Installer window '$($window.Current.Name)' had controls $($names -join ', ')."
    }
    throw "Could not find installer control '$name'."
}

function Invoke-InstallerButton($process, $name) {
    $button = Find-Control $process ([System.Windows.Automation.ControlType]::Button) $name
    $invoke = $button.GetCurrentPattern([System.Windows.Automation.InvokePattern]::Pattern)
    $invoke.Invoke()
}

function Invoke-InteractiveInstall($startAtSignIn, $launchNow) {
    $localSetup = Join-Path $env:TEMP 'focusd-sandbox-setup.exe'
    Copy-Item -LiteralPath $version2 -Destination $localSetup
    $process = Start-Process -FilePath $localSetup -PassThru
    Invoke-InstallerButton $process 'Next'
    $checkbox = [System.Windows.Automation.ControlType]::CheckBox
    $startup = Find-Control $process $checkbox 'sign in'
    $launch = Find-Control $process $checkbox 'Launch Focusd'
    $pattern = [System.Windows.Automation.TogglePattern]::Pattern
    $startupToggle = $startup.GetCurrentPattern($pattern)
    $launchToggle = $launch.GetCurrentPattern($pattern)
    Assert-Result ($startupToggle.Current.ToggleState -eq 'Off') 'interactive sign-in startup is unchecked by default'
    Assert-Result ($launchToggle.Current.ToggleState -eq 'Off') 'interactive launch is unchecked by default'
    if ($startAtSignIn) { $startupToggle.Toggle() }
    if ($launchNow) { $launchToggle.Toggle() }
    Invoke-InstallerButton $process '^(?:&?Install|&?Next)'
    Invoke-InstallerButton $process 'Finish'
    Wait-Installer $process
}

try {
    Write-Result 'START'
    Assert-FocusdVersionInfo $version1 '1.0.0' 'focusd_setup.exe'
    Assert-FocusdVersionInfo $version2 '1.0.1' 'focusd_setup.exe'
    Set-UserPath $baseUserPath
    New-ItemProperty -LiteralPath 'HKCU:\Environment' -Name FocusdSmokeSentinel -Value 'keep' -Force | Out-Null
    if (-not (Test-Path -LiteralPath $runKey)) { New-Item -Path $runKey -Force | Out-Null }
    New-ItemProperty -LiteralPath $runKey -Name FocusdSmokeSentinel -Value $unrelatedStartup -Force | Out-Null
    Invoke-SilentInstaller $version1
    Assert-Result ((Get-InstalledVersion) -eq '1.0.0') 'silent fresh install registers the release'
    $publisher = Get-ItemProperty -LiteralPath $uninstallKey -Name URLInfoAbout
    Assert-Result ($publisher.URLInfoAbout -ceq 'https://github.com/0xarchit/Focusd') 'installed app links to the Focusd repository'
    Assert-Payload '1.0.0'
    Assert-Result (-not (Get-StartupEntry)) 'silent fresh install leaves sign-in startup off'
    Assert-Result (-not (Test-DaemonRunning)) 'silent fresh install does not start tracking'
    Assert-UserRegistry $installedUserPath

    $extraPath = 'C:\Added After Install\bin'
    $expectedUserPath = "$baseUserPath;$extraPath"
    $installedUserPath = "$installedUserPath;$extraPath"
    Set-UserPath $installedUserPath
    @{ break_reminder_enabled = $true; break_reminder_minutes = 1; idle_threshold_minutes = 5 } |
        ConvertTo-Json | Set-Content -LiteralPath (Join-Path $install 'config.json') -Encoding Ascii

    $badDigest = '0' * 64
    $badUpdate = Start-Process -FilePath $launcher -ArgumentList "`"$version2`" $badDigest" -PassThru -Wait -WindowStyle Hidden
    Assert-Result ($badUpdate.ExitCode -eq 1) 'native updater rejects an invalid installer checksum'
    Assert-Result ((Get-InstalledVersion) -eq '1.0.0') 'invalid update leaves the installed release intact'

    $trackingNotice = Join-Path $install 'update-tracking-pending'
    New-Item -ItemType File -Path $trackingNotice | Out-Null
    $trackingStatus = (& $cli status | Out-String)
    Assert-Result ($LASTEXITCODE -eq 0 -and $trackingStatus -match 'Tracking was stopped for an update') 'status reports a stopped updater handoff'
    $digest = (Get-Content -LiteralPath "$version2.sha256" -Raw).Trim()
    $noticeLock = [IO.File]::Open($trackingNotice, 'Open', 'Read', 'Read')
    try {
        $update = Start-Process -FilePath $launcher -ArgumentList "`"$version2`" $digest" -PassThru -WindowStyle Hidden
        if (-not $update.WaitForExit(15000)) { throw 'Native test launcher blocked waiting for the installer.' }
        Assert-Result ($update.ExitCode -eq 0) 'native updater starts the verified EXE installer'
        Wait-ForResult { (Get-InstalledVersion) -eq '1.0.1' -and (Test-DaemonRunning) } 'upgrade installs the next release and starts the daemon after the launcher exits'
        Wait-ForResult { Test-Path -LiteralPath (Join-Path $install 'ipc.endpoint.json') } 'upgraded daemon is ready before the next installer run'
        Invoke-Focusd 'status'
        Assert-Result (Test-Path -LiteralPath $trackingNotice) 'notice remains while its file is locked'
    } finally {
        $noticeLock.Dispose()
    }
    Wait-ForResult { -not (Test-Path -LiteralPath $trackingNotice) } 'healthy daemon clears the stopped update notice'
    Assert-Payload '1.0.1'
    Assert-Result (-not (Get-StartupEntry)) 'native upgrade preserves startup off'
    Assert-UserRegistry $installedUserPath

    Invoke-Focusd 'autostart enable'
    $enabled = Get-StartupEntry
    Assert-Result ($enabled -ceq ('"' + (Join-Path $install 'focusd_daemon.exe') + '"')) 'sign-in startup targets the installed daemon'
    New-Item -ItemType Directory -Path (Split-Path -Parent $legacyShortcut) -Force | Out-Null
    Set-Content -LiteralPath $legacyShortcut -Value 'legacy shortcut fixture'
    Invoke-SilentInstaller $version2
    Assert-Result ((Get-StartupEntry) -eq $enabled) 'silent upgrade preserves startup on'
    Assert-Result (Test-Path -LiteralPath $legacyShortcut) 'upgrade preserves the legacy startup shortcut'
    Assert-UserRegistry $installedUserPath

    Assert-Notifications
    $updates = Join-Path $install 'updates'
    $unknownCacheFile = Join-Path $updates 'keep.txt'
    Set-Content -LiteralPath $unknownCacheFile -Value 'unrelated cache fixture'
    Assert-Result (@(Get-ChildItem -LiteralPath $updates -Directory -Filter 'stage-*').Count -eq 1) 'verified upgrade left one completed stage for cleanup'
    Invoke-Uninstall
    Assert-Result (@(Get-ChildItem -LiteralPath $updates -Directory -Filter 'stage-*').Count -eq 0) 'uninstall removes the completed update stage'
    Assert-Result (Test-Path -LiteralPath $unknownCacheFile) 'uninstall preserves unrelated update-folder files'
    Assert-Result (Test-Path -LiteralPath (Join-Path $install 'focusd.db')) 'uninstall preserves the usage history database'

    Add-Type -AssemblyName UIAutomationClient
    Add-Type -AssemblyName UIAutomationTypes
    Invoke-InteractiveInstall $true $false
    Assert-Result ([bool](Get-StartupEntry)) 'sign-in opt-in enables startup'
    Assert-Result (-not (Test-DaemonRunning)) 'sign-in opt-in alone leaves immediate launch off'
    Invoke-Uninstall

    Invoke-InteractiveInstall $false $true
    Wait-ForResult { Test-DaemonRunning } 'immediate launch opt-in starts tracking'
    Assert-Result (-not (Get-StartupEntry)) 'immediate launch opt-in alone leaves sign-in startup off'
    Invoke-Uninstall
    Write-Result 'COMPLETE'
} catch {
    Write-Result ("FAIL " + $_.Exception.Message)
    Write-Result $_.ScriptStackTrace
    exit 1
}
