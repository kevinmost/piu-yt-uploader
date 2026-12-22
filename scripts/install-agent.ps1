#Requires -Version 5.1
<#
.SYNOPSIS
  One-liner Windows installer for the outbound PIU Cab Agent (piu-yt-agent.exe).
  Downloads the GitHub Release binary, verifies SHA-256, installs ffmpeg if missing,
  runs interactive DPAPI setup (sealing cab_token & obs_ws_password), and registers a
  silent conhost.exe --headless startup Scheduled Task.
  Future updates are automatically synchronized by your Cloud Run server to match its
  exact GitHub release tag (including rollbacks).

.EXAMPLE
  irm https://raw.githubusercontent.com/kevinmost/piu-yt-uploader/main/scripts/install-agent.ps1 | iex

.EXAMPLE
  # Optional: pin initial install to a specific GitHub release tag
  $env:PIU_YT_VERSION = "v0.3.0"
  irm https://raw.githubusercontent.com/kevinmost/piu-yt-uploader/main/scripts/install-agent.ps1 | iex
#>

$ErrorActionPreference = "Stop"
$ProgressPreference = "SilentlyContinue"
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12

$Repo          = if ($env:PIU_YT_REPO)    { $env:PIU_YT_REPO }    else { "kevinmost/piu-yt-uploader" }
$TargetVersion = if ($env:PIU_YT_VERSION) { $env:PIU_YT_VERSION.Trim() } else { "" }
$InstallDir    = if ($env:PIU_YT_DIR)     { $env:PIU_YT_DIR }     else { "C:\piu-yt-agent" }
$ExePath       = Join-Path $InstallDir "piu-yt-agent.exe"
$AssetName     = "piu-yt-agent-windows-amd64.exe"
$TaskName      = "PIU-YT-Agent"
$OldUpdateTask = "PIU-YT-Agent-AutoUpdate"

Write-Host "=== Installing PIU Cab Agent to $InstallDir ===" -ForegroundColor Cyan
New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null

# 1. Fetch GitHub Release metadata (specific tag if PIU_YT_VERSION is set, else latest)
$Headers = @{ "User-Agent" = "piu-yt-agent-installer" }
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
    Start-Sleep -Milliseconds 800
}
Move-Item -Force -Path $TmpExe -Destination $ExePath

# 3. Best-effort install ffmpeg via winget (used for 5-min time-lapses, thumbs, and 14:55 start-trimming)
if (-not (Get-Command ffmpeg -ErrorAction SilentlyContinue)) {
    if (Get-Command winget -ErrorAction SilentlyContinue) {
        Write-Host "Installing ffmpeg via winget (for 5-min time-lapses, thumbnails, and 14:55 start-trimming)..."
        $prevEAP = $ErrorActionPreference
        $ErrorActionPreference = "Continue"
        try {
            winget install --id Gyan.FFmpeg --exact --silent --accept-package-agreements --accept-source-agreements
        } finally {
            $ErrorActionPreference = $prevEAP
        }
    } else {
        Write-Host "Note: ffmpeg not found and winget unavailable; install ffmpeg later for time-lapses and trimming." -ForegroundColor Yellow
    }
}

# 4. Run interactive DPAPI setup wizard inside $InstallDir
Push-Location $InstallDir
try {
    & $ExePath setup
    if ($LASTEXITCODE -ne 0) {
        throw "piu-yt-agent setup exited with code $LASTEXITCODE"
    }
} finally {
    Pop-Location
}

$DataDir = Join-Path $InstallDir "data-agent"
if (Test-Path $DataDir) {
    $CurrentUser = "$env:USERDOMAIN\$env:USERNAME"
    icacls $DataDir /inheritance:r /grant:r "${CurrentUser}:(OI)(CI)F" "SYSTEM:(OI)(CI)F" | Out-Null
}

# 5. Remove any legacy independent AutoUpdate task so updates always stay locked to Cloud Run
if (Get-ScheduledTask -TaskName $OldUpdateTask -ErrorAction SilentlyContinue) {
    Write-Host "Removing legacy '$OldUpdateTask' Scheduled Task (updates are now directed by Cloud Run)..." -ForegroundColor Yellow
    Stop-ScheduledTask -TaskName $OldUpdateTask -ErrorAction SilentlyContinue
    Unregister-ScheduledTask -TaskName $OldUpdateTask -Confirm:$false
}

# 6. Register silent conhost.exe --headless startup Scheduled Task under current user (matches Windows DPAPI)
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
    -Description "PIU Cab Agent (outbound OBS replay sync + direct YouTube uploader)" `
    -Force | Out-Null

Start-ScheduledTask -TaskName $TaskName

Write-Host ""
Write-Host "PIU Cab Agent installed and running silently!" -ForegroundColor Green
Write-Host "  - Installed:   $ExePath ($($Release.tag_name))"
Write-Host "  - Secrets:     $DataDir\agent-secrets.dpapi (Windows DPAPI encrypted; no OAuth secrets on disk)"
Write-Host "  - Logs:        $DataDir\agent.log"
Write-Host "  - Tail logs:   Get-Content `"$DataDir\agent.log`" -Tail 50 -Wait"
Write-Host "  - Startup:     Scheduled Task '$TaskName' (headless, running now)"
Write-Host "  - Updates:     Managed automatically by your Cloud Run server to match its exact release tag"
