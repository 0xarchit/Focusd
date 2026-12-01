[CmdletBinding()]
param(
    [ValidatePattern('^[a-zA-Z0-9][a-zA-Z0-9.-]*$')]
    [string]$Version = 'dev-build',
    [string]$OutputDirectory = '.',
    [switch]$Installer
)

$ErrorActionPreference = 'Stop'
$repo = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '..')).Path
$output = (New-Item -ItemType Directory -Force -Path $OutputDirectory).FullName
$peVersion = '0.0.0.0'
if ($Version -match '^\d+\.\d+\.\d+$') {
    $peVersion = "$Version.0"
}

$temp = (Resolve-Path -LiteralPath ([IO.Path]::GetTempPath())).Path
$resourceDir = (New-Item -ItemType Directory -Path (Join-Path $temp "focusd-build-$([guid]::NewGuid())")).FullName
$savedGOOS = $env:GOOS
$savedGOARCH = $env:GOARCH
$savedCGO = $env:CGO_ENABLED
Push-Location -LiteralPath $repo
try {
    $env:GOOS = 'windows'
    $env:GOARCH = 'amd64'
    $env:CGO_ENABLED = '0'
    Copy-Item -LiteralPath 'assets\focusd.ico' -Destination $resourceDir
    $resourceJson = Join-Path $resourceDir 'winres.json'

    $targets = @(
        @{ Name = 'focusd'; Description = 'Focusd Screen Time Tracker'; LinkFlags = '' }
        @{ Name = 'focusd_daemon'; Description = 'Focusd Background Tracker'; LinkFlags = '-H=windowsgui ' }
    )
    foreach ($target in $targets) {
        $name = $target.Name
        $resource = @{
            RT_GROUP_ICON = @{ APP = @{ '0000' = 'focusd.ico' } }
            RT_MANIFEST = @{
                '#1' = @{ '0409' = @{ description = $target.Description; 'minimum-os' = 'win10'; 'execution-level' = 'as invoker' } }
            }
            RT_VERSION = @{
                '#1' = @{
                    '0000' = @{
                        fixed = @{ file_version = $peVersion; product_version = $peVersion }
                        info = @{
                            '0409' = @{
                                CompanyName = '0xarchit'
                                FileDescription = $target.Description
                                FileVersion = $peVersion
                                InternalName = $name
                                LegalCopyright = 'Copyright (c) 2026 0xArchit'
                                OriginalFilename = "$name.exe"
                                ProductName = 'Focusd'
                                ProductVersion = $Version
                            }
                        }
                    }
                }
            }
        }
        [IO.File]::WriteAllText($resourceJson, ($resource | ConvertTo-Json -Depth 8))
        $linkFlags = "$($target.LinkFlags)-X focusd/system.Version=$Version"
        $binary = Join-Path $resourceDir "$name.exe"
        & go build -trimpath -buildvcs=true -ldflags $linkFlags -o $binary "./cmd/$name"
        if ($LASTEXITCODE -ne 0) { throw "Building $name failed." }

        # Go's build overlay does not replace linked .syso objects. Update the
        # resources in the built executable while leaving the checkout intact.
        & go run github.com/tc-hib/go-winres@v0.3.3 patch --in $resourceJson --delete --no-backup $binary
        if ($LASTEXITCODE -ne 0) { throw "Embedding Windows resources in $name failed." }
        Move-Item -LiteralPath $binary -Destination $output -Force
    }

    if ($Installer) {
        $setup = Join-Path $output 'focusd_setup.exe'
        & makensis /V3 /WX "/DVERSION=$Version" "/DPE_VERSION=$peVersion" "/DBINARY_DIR=$output" "/DOUTPUT_FILE=$setup" installer.nsi
        if ($LASTEXITCODE -ne 0) { throw 'Building the NSIS installer failed.' }
    }
} finally {
    Pop-Location
    $env:GOOS = $savedGOOS
    $env:GOARCH = $savedGOARCH
    $env:CGO_ENABLED = $savedCGO
    if ((Split-Path -Parent $resourceDir) -eq $temp) {
        Remove-Item -LiteralPath $resourceDir -Recurse -Force
    }
}
