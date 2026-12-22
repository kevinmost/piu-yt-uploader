#Requires -Version 5.1
<#
.SYNOPSIS
  One-liner Windows installer for piu-yt-uploader.
  Downloads the latest GitHub Release binary, verifies SHA-256, installs ffmpeg if missing,
  runs interactive DPAPI setup (zero plaintext secrets on disk), and registers startup +
  nightly 4:00 AM self-update Windows Scheduled Tasks.

.EXAMPLE
  irm https://raw.githubusercontent.com/kevinmost/piu-yt-uploader/main/scripts/install.ps1 | iex
#>

$ErrorActionPreference = "Stop"
$ProgressPreference = "SilentlyContinue"
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12

$Repo       = if ($env:PIU_YT_REPO) { $env:PIU_YT_REPO } else { "kevinmost/piu-yt-uploader" }
$InstallDir = if ($env:PIU_YT_DIR)  { $env:PIU_YT_DIR }  else { "C:\piu-yt-uploader" }
$ExePath    = Join-Path $InstallDir "piu-yt-uploader.exe"
$AssetName  = "piu-yt-uploader-windows-amd64.exe"
$TaskName   = "PIU-YT-Uploader"
$UpdateTask = "PIU-YT-Uploader-AutoUpdate"

Write-Host "=== Installing PIU Replay Uploader to $InstallDir ===" -ForegroundColor Cyan
New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null

# 1. Fetch latest GitHub Release metadata
$Headers = @{ "User-Agent" = "piu-yt-uploader-installer" }
if ($env:GITHUB_TOKEN) {
    $Headers["Authorization"] = "Bearer $($env:GITHUB_TOKEN)"
}

Write-Host "Fetching latest release from github.com/$Repo..."
$Release = Invoke-RestMethod -UseBasicParsing -Uri "https://api.github.com/repos/$Repo/releases/latest" -Headers $Headers
$BinAsset = $Release.assets | Where-Object { $_.name -eq $AssetName } | Select-Object -First 1
$SumAsset = $Release.assets | Where-Object { $_.name -eq "checksums.txt" } | Select-Object -First 1

if (-not $BinAsset -or -not $SumAsset) {
    throw "Latest release $($Release.tag_name) is missing $AssetName or checksums.txt."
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

# Stop existing task before replacing the binary
if (Get-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue) {
    Stop-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
    Start-Sleep -Milliseconds 800
}
Move-Item -Force -Path $TmpExe -Destination $ExePath

# 3. Best-effort install ffmpeg via winget for 14:55 lossless start-trimming
if (-not (Get-Command ffmpeg -ErrorAction SilentlyContinue)) {
    if (Get-Command winget -ErrorAction SilentlyContinue) {
        Write-Host "Installing ffmpeg via winget (for lossless 14:55 start-trimming)..."
        $prevEAP = $ErrorActionPreference
        $ErrorActionPreference = "Continue"
        try {
            winget install --id Gyan.FFmpeg --exact --silent --accept-package-agreements --accept-source-agreements
        } finally {
            $ErrorActionPreference = $prevEAP
        }
    } else {
        Write-Host "Note: ffmpeg not found and winget unavailable; install ffmpeg later to enable 14:55 start-trimming." -ForegroundColor Yellow
    }
}

# 4. Run interactive DPAPI setup wizard inside $InstallDir
Push-Location $InstallDir
try {
    & $ExePath setup
    if ($LASTEXITCODE -ne 0) {
        throw "piu-yt-uploader setup exited with code $LASTEXITCODE"
    }
} finally {
    Pop-Location
}

# Restrict NTFS ACL on data\ to current user + SYSTEM
$DataDir = Join-Path $InstallDir "data"
if (Test-Path $DataDir) {
    $CurrentUser = "$env:USERDOMAIN\$env:USERNAME"
    icacls $DataDir /inheritance:r /grant:r "${CurrentUser}:(OI)(CI)F" "SYSTEM:(OI)(CI)F" | Out-Null
}

# 5. Register Scheduled Tasks under the current user (required so Windows DPAPI can decrypt data\secrets.dpapi)
# Use conhost.exe --headless so the Interactive task runs with zero visible console window or taskbar icon.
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
    -Description "Pump It Up OBS replay uploader + managed cloudflared tunnel" `
    -Force | Out-Null

$UpdateAction = New-ScheduledTaskAction `
    -Execute $Conhost `
    -Argument "--headless `"$ExePath`" self-update -repo $Repo -restart-task $TaskName" `
    -WorkingDirectory $InstallDir
$UpdateTrigger = New-ScheduledTaskTrigger -Daily -At 4:00am
$UpdateSettings = New-ScheduledTaskSettingsSet `
    -AllowStartIfOnBatteries `
    -DontStopIfGoingOnBatteries `
    -StartWhenAvailable `
    -Hidden

Register-ScheduledTask `
    -TaskName $UpdateTask `
    -Action $UpdateAction `
    -Trigger $UpdateTrigger `
    -Principal $Principal `
    -Settings $UpdateSettings `
    -Description "Nightly 4 AM auto-updater for PIU Replay Uploader" `
    -Force | Out-Null

# 6. Start the uploader right now
Start-ScheduledTask -TaskName $TaskName

Write-Host ""
Write-Host "Installation complete!" -ForegroundColor Green
Write-Host "  - Installed:  $ExePath ($($Release.tag_name))"
Write-Host "  - Secrets:    $DataDir\secrets.dpapi (Windows DPAPI encrypted)"
Write-Host "  - Startup:    Scheduled Task '$TaskName' (running now)"
Write-Host "  - Auto-update: Scheduled Task '$UpdateTask' (daily at 4:00 AM)"
Write-Host ""
Write-Host "Re-run setup anytime:  cd $InstallDir; .\piu-yt-uploader.exe setup"
Write-Host "Manual update anytime: cd $InstallDir; .\piu-yt-uploader.exe self-update -restart-task $TaskName"
