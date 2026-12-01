# Run from a Windows host with Windows Sandbox enabled, Go, and NSIS installed.
[CmdletBinding()]
param()

$ErrorActionPreference = 'Stop'
$repo = (Resolve-Path (Join-Path $PSScriptRoot '..\..')).Path
$artifacts = Join-Path ([IO.Path]::GetTempPath()) ("focusd-sandbox-" + [guid]::NewGuid().ToString('N'))
$inputs = Join-Path $artifacts 'input'
$results = Join-Path $artifacts 'results'
$log = Join-Path $results 'smoke.log'
New-Item -ItemType Directory -Path $inputs, $results | Out-Null
Write-Host "Test artifacts and log directory $artifacts"

$oldCGO = $env:CGO_ENABLED
$env:CGO_ENABLED = '0'
Push-Location -LiteralPath $repo
try {
    & go build -trimpath -o (Join-Path $inputs 'launch-update.exe') (Join-Path $PSScriptRoot 'launch-update.go')
    if ($LASTEXITCODE -ne 0) { throw 'Update test launcher build failed.' }

    foreach ($version in '1.0.0', '1.0.1') {
        $payload = Join-Path $inputs $version
        & .\scripts\build-windows.ps1 -Version $version -OutputDirectory $payload -Installer
        $setup = Join-Path $inputs "focusd-setup-$version.exe"
        $zip = Join-Path $inputs "focusd-setup-$version.zip"
        $installer = Join-Path $payload 'focusd_setup.exe'
        Compress-Archive -LiteralPath $installer -DestinationPath $zip
        Move-Item -LiteralPath $installer -Destination $setup
        (Get-FileHash -LiteralPath $zip -Algorithm SHA256).Hash | Set-Content -LiteralPath "$zip.sha256"
    }
} finally {
    Pop-Location
    $env:CGO_ENABLED = $oldCGO
}

Copy-Item -LiteralPath (Join-Path $PSScriptRoot 'smoke.ps1') -Destination $inputs
$inputXml = [Security.SecurityElement]::Escape($inputs)
$resultXml = [Security.SecurityElement]::Escape($results)
$config = Join-Path $artifacts 'Focusd.wsb'
@"
<Configuration>
  <Networking>Disable</Networking>
  <MappedFolders>
    <MappedFolder><HostFolder>$inputXml</HostFolder><SandboxFolder>C:\FocusdInput</SandboxFolder><ReadOnly>true</ReadOnly></MappedFolder>
    <MappedFolder><HostFolder>$resultXml</HostFolder><SandboxFolder>C:\FocusdResults</SandboxFolder><ReadOnly>false</ReadOnly></MappedFolder>
  </MappedFolders>
  <LogonCommand><Command>powershell.exe -NoProfile -ExecutionPolicy RemoteSigned -File C:\FocusdInput\smoke.ps1</Command></LogonCommand>
</Configuration>
"@ | Set-Content -LiteralPath $config -Encoding UTF8

Write-Host 'Launching Windows Sandbox. Close the sandbox when the test finishes.'
Start-Process -FilePath "$env:SystemRoot\System32\WindowsSandbox.exe" -ArgumentList ('"' + $config + '"')
$deadline = [DateTime]::UtcNow.AddMinutes(5)
$shown = 0
while ([DateTime]::UtcNow -lt $deadline) {
    if (Test-Path -LiteralPath $log) {
        try {
            $lines = @(Get-Content -LiteralPath $log -ErrorAction Stop)
        } catch [System.IO.IOException] {
            Start-Sleep -Milliseconds 100
            continue
        }
        $lines | Select-Object -Skip $shown | Write-Host
        $shown = $lines.Count
        if ($lines -match '^FAIL ') { throw "Windows Sandbox test failed. See $log." }
        if ($lines -contains 'COMPLETE') { return }
    }
    Start-Sleep -Seconds 1
}
throw "Windows Sandbox test did not finish. See $log and check the sandbox window."
