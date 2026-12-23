#Requires -Version 5.1
<#
.SYNOPSIS
  One-liner Windows installer for the outbound Stream Cab Daemon (stream-cab-daemon.exe).
  Downloads the GitHub Release binary, verifies SHA-256, installs ffmpeg if missing,
  runs interactive DPAPI setup (sealing cab_token & obs_ws_password), and registers a
  silent conhost.exe --headless startup Scheduled Task.
  Future updates are automatically synchronized by your Cloud Run server to match its
  exact GitHub release tag (including rollbacks).

.EXAMPLE
  irm https://raw.githubusercontent.com/kevinmost/stream-cab/main/scripts/install-daemon.ps1 | iex

.EXAMPLE
  # Optional: pin initial install to a specific GitHub release tag
  $env:STREAM_CAB_VERSION = "v0.6.0"
  irm https://raw.githubusercontent.com/kevinmost/stream-cab/main/scripts/install-daemon.ps1 | iex
#>

$ErrorActionPreference = "Stop"
$ProgressPreference = "SilentlyContinue"
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12

$Repo          = if ($env:STREAM_CAB_REPO)    { $env:STREAM_CAB_REPO }    else { "kevinmost/stream-cab" }
$TargetVersion = if ($env:STREAM_CAB_VERSION) { $env:STREAM_CAB_VERSION.Trim() } else { "" }
$InstallDir    = if ($env:STREAM_CAB_DIR)     { $env:STREAM_CAB_DIR }     else { "C:\stream-cab-daemon" }
$ExePath       = Join-Path $InstallDir "stream-cab-daemon.exe"
$AssetName     = "stream-cab-daemon-windows-amd64.exe"
$TaskName      = "StreamCab-Daemon"

Write-Host "=== Installing Stream Cab Daemon to $InstallDir ===" -ForegroundColor Cyan
New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null

# 1. Fetch GitHub Release metadata (specific tag if STREAM_CAB_VERSION is set, else latest)
$Headers = @{ "User-Agent" = "stream-cab-daemon-installer" }
if ($env:GITHUB_TOKEN) {
    $Headers["Authorization"] = "Bearer $($env:GITHUB_TOKEN)"
}

if ($TargetVersion) {
    Write-Host "Fetching release $TargetVersion from github.com/$Repo..."
    $ReleaseUri = "https://api.github.com/repos/$Repo/releases/tags/$TargetVersion"
} else {
    Write-Host "Fetching latest release from github.com/$Repo..."
    $ReleaseUri = "https://api.github.com/repos/$Repo/releases/latest"
}
$Release = Invoke-RestMethod -UseBasicParsing -Uri $ReleaseUri -Headers $Headers
$BinAsset = $Release.assets | Where-Object { $_.name -eq $AssetName } | Select-Object -First 1
$SumAsset = $Release.assets | Where-Object { $_.name -eq "checksums.txt" } | Select-Object -First 1

if (-not $BinAsset -or -not $SumAsset) {
    throw "Release $($Release.tag_name) is missing $AssetName or checksums.txt."
}

$TmpExe = "$ExePath.download"
$TmpSum = Join-Path $InstallDir "checksums.txt.download"
$BinUrl = if ($env:GITHUB_TOKEN) { $BinAsset.url } else { $BinAsset.browser_download_url }
$SumUrl = if ($env:GITHUB_TOKEN) { $SumAsset.url } else { $SumAsset.browser_download_url }

$DlHeaders = $Headers.Clone()
if ($env:GITHUB_TOKEN) { $DlHeaders["Accept"] = "application/octet-stream" }

Write-Host "Downloading $($Release.tag_name) ($AssetName)..."
Invoke-WebRequest -UseBasicParsing -Uri $BinUrl -Headers $DlHeaders -OutFile $TmpExe
Invoke-WebRequest -UseBasicParsing -Uri $SumUrl -Headers $DlHeaders -OutFile $TmpSum
$Checksums = Get-Content -Raw -Encoding UTF8 -Path $TmpSum
Remove-Item -Force -ErrorAction SilentlyContinue $TmpSum

# 2. Verify SHA-256 checksum
$ExpectedLine = ($Checksums -split "`r?`n") | Where-Object { $_ -match [regex]::Escape($AssetName) } | Select-Object -First 1
if (-not $ExpectedLine) {
    Remove-Item -Force -ErrorAction SilentlyContinue $TmpExe
    throw "checksums.txt did not list $AssetName."
}
$ExpectedHash = ($ExpectedLine.Trim() -split "\s+")[0].ToLowerInvariant()
$ActualHash   = (Get-FileHash -Algorithm SHA256 -Path $TmpExe).Hash.ToLowerInvariant()
if ($ActualHash -ne $ExpectedHash) {
    Remove-Item -Force -ErrorAction SilentlyContinue $TmpExe
    throw "SHA-256 verification failed! Expected $ExpectedHash, got $ActualHash."
}
Write-Host "SHA-256 verified ($($Release.tag_name))." -ForegroundColor Green

if (Get-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue) {
    Stop-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
}
Stop-Process -Name "stream-cab-daemon" -Force -ErrorAction SilentlyContinue
Start-Sleep -Milliseconds 800
Move-Item -Force -Path $TmpExe -Destination $ExePath

# 3. Best-effort install ffmpeg via winget (used for 5-second sprite sheets and lossless clip extraction)
if (-not (Get-Command ffmpeg -ErrorAction SilentlyContinue)) {
    if (Get-Command winget -ErrorAction SilentlyContinue) {
        Write-Host "Installing ffmpeg via winget (for 5-second sprite sheets and lossless clip extraction)..."
        $prevEAP = $ErrorActionPreference
        $ErrorActionPreference = "Continue"
        try {
            winget install --id Gyan.FFmpeg --exact --silent --accept-package-agreements --accept-source-agreements
        } finally {
            $ErrorActionPreference = $prevEAP
        }
    } else {
        Write-Host "Note: ffmpeg not found and winget unavailable; install ffmpeg later for sprite sheets and clip extraction." -ForegroundColor Yellow
    }
}

# 4. Run interactive DPAPI setup wizard inside $InstallDir
Push-Location $InstallDir
try {
    & $ExePath setup -no-restart
    if ($LASTEXITCODE -ne 0) {
        throw "stream-cab-daemon.exe setup exited with code $LASTEXITCODE"
    }
} finally {
    Pop-Location
}

$DataDir = Join-Path $InstallDir "data-daemon"
if (Test-Path $DataDir) {
    $CurrentUser = "$env:USERDOMAIN\$env:USERNAME"
    icacls $DataDir /inheritance:r /grant:r "${CurrentUser}:(OI)(CI)F" "SYSTEM:(OI)(CI)F" | Out-Null
}

# 5. Register silent conhost.exe --headless startup Scheduled Task under current user (matches Windows DPAPI)
$Conhost = "$env:SystemRoot\System32\conhost.exe"
$CurrentUserId = "$env:USERDOMAIN\$env:USERNAME"
$Principal = New-ScheduledTaskPrincipal -UserId $CurrentUserId -LogonType Interactive -RunLevel Limited

$RunAction = New-ScheduledTaskAction -Execute $Conhost -Argument "--headless `"$ExePath`"" -WorkingDirectory $InstallDir
$RunTrigger = New-ScheduledTaskTrigger -AtLogOn -User $CurrentUserId
$RunSettings = New-ScheduledTaskSettingsSet `
    -AllowStartIfOnBatteries `
    -DontStopIfGoingOnBatteries `
    -ExecutionTimeLimit ([TimeSpan]::Zero) `
    -RestartCount 3 `
    -RestartInterval (New-TimeSpan -Minutes 1) `
    -StartWhenAvailable `
    -Hidden

Register-ScheduledTask `
    -TaskName $TaskName `
    -Action $RunAction `
    -Trigger $RunTrigger `
    -Principal $Principal `
    -Settings $RunSettings `
    -Description "Stream Cab Daemon (outbound OBS MKV DVR sync, 5s sprite sheets, R2 clips + direct YouTube uploader)" `
    -Force | Out-Null

Stop-Process -Name "stream-cab-daemon" -Force -ErrorAction SilentlyContinue
Start-ScheduledTask -TaskName $TaskName

Write-Host ""
Write-Host "Stream Cab Daemon installed and running silently!" -ForegroundColor Green
Write-Host "  - Installed:   $ExePath ($($Release.tag_name))"
Write-Host "  - Secrets:     $DataDir\daemon-secrets.dpapi (Windows DPAPI encrypted; no OAuth secrets on disk)"
Write-Host "  - Logs:        $DataDir\daemon.log"
Write-Host "  - Tail logs:   Get-Content `"$DataDir\daemon.log`" -Tail 50 -Wait"
Write-Host "  - OBS setup:   Auto-configured during setup (re-run: `"$ExePath`" configure-obs)"
Write-Host "  - Startup:     Scheduled Task '$TaskName' (headless, running now)"
Write-Host "  - Updates:     Managed automatically by your Stream Cab server to match its exact release tag"
