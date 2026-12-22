# PIU Replay Uploader (`piu-yt-uploader`)

A single-binary Go web server that runs on your Windows OBS capture PC so Pump It Up players can pull out their phone, tap one button, and have the current 15-minute OBS Replay Buffer uploaded directly to their **personal YouTube account** as an **unlisted** video.

See [DESIGN.md](DESIGN.md) for the full architecture and design rationale.

## Features

- **One-tap mobile UX:** Sign in with Google once (persisted via encrypted refresh token + session cookie), tap **Export Replay**, and lock your phone while the OBS PC uploads in the background.
- **Zero plaintext secrets on disk (Windows DPAPI):** `piu-yt-uploader.exe setup` seals your Google OAuth Client ID/Secret, OBS password, Cloudflare Tunnel token, and SQLite encryption key into `data\secrets.dpapi` using Windows DPAPI (`CryptProtectData`), bound to that Windows account on that machine.
- **Built-in `cloudflared` tunnel management:** Automatically downloads and supervises `cloudflared.exe` (passing the tunnel token via `TUNNEL_TOKEN` env var, hidden console window, and a Windows Job Object so no orphan process is ever left behind).
- **Non-destructive OBS integration:** Connects over OBS WebSocket v5 (`SaveReplayBuffer` → `ReplayBufferSaved`), leaves OBS's original saved replay file untouched, and ignores external saves (such as a physical wired button).
- **Automatic start-trimming (`ffmpeg`):** If a 15-minute OBS replay buffer lands over 14:55 (e.g., 15:03 on keyframes), trims excess seconds **from the beginning** using fast lossless stream copy into a temp file—preserving the end of your run and preventing YouTube's `videoTooLong` rejection on unverified channels.
- **Resumable chunked YouTube uploads:** Streams multi-GB 1080p60 recordings in 16 MiB chunks with live progress bars over SSE, YouTube Studio edit links, and one-tap **Retry** on failure.
- **Built-in SHA-256 verified self-updater:** `piu-yt-uploader.exe self-update` checks GitHub Releases, verifies checksums, and swaps the binary cleanly.

---

## Quick Deployment (3 Steps)

### Step 1: One-Time Cloud & OBS Credentials

1. **Google Cloud Console:**
   - Enable **YouTube Data API v3**.
   - Configure Google Auth Platform (External, scope `https://www.googleapis.com/auth/youtube.upload` + `openid email profile`).
     - *Note:* As of November 2026, YouTube no longer locks uploads from unverified API projects to private, and default quota includes **100 video uploads/day**. Publish to Production (up to 100 lifetime users behind the unverified-app prompt) or complete free Sensitive Scope verification (~3–5 business days) to lift both limits.
   - Create an **OAuth 2.0 Web application** client with Authorized redirect URI:
     ```
     https://piu-yt.kevinmost.com/auth/google/callback
     ```
   - Copy the **Client ID** and **Client Secret**.
2. **Cloudflare Zero Trust:**
   - Create a Tunnel → add Public Hostname `piu-yt.kevinmost.com` → `http://127.0.0.1:8080` → copy the **Tunnel Token** (you do **not** need to install `cloudflared` separately).
   - Create a **Cloudflare Access** Self-Hosted application for `piu-yt.kevinmost.com` with your club access policy. *(Optional for Google OAuth verification: add a Bypass policy for `/privacy` and `/`.)*
3. **OBS Studio (v28+):**
   - Go to **Tools → WebSocket Server Settings**, enable the server (port `4455`), enable authentication, and copy the **Server Password**.
   - Make sure **Replay Buffer** is running.

### Step 2: Publish a Release Tag (Once)

Push a version tag (e.g., `v0.1.0`) to GitHub so [`.github/workflows/release.yml`](.github/workflows/release.yml) builds `piu-yt-uploader-windows-amd64.exe` and `checksums.txt` automatically:

```bash
git tag v0.1.0 && git push origin v0.1.0
```

### Step 3: Run One Command on the Windows OBS PC

Open PowerShell on the Windows OBS PC and run:

```powershell
irm https://raw.githubusercontent.com/kevinmost/piu-yt-uploader/main/scripts/install.ps1 | iex
```

*(If your repo is private, set `$env:GITHUB_TOKEN = "ghp_..."` with a read-only `Contents: Read` fine-grained PAT before running that line.)*

That single script automatically:
1. Downloads `piu-yt-uploader.exe` to `C:\piu-yt-uploader\` and verifies its SHA-256 checksum.
2. Installs `ffmpeg` via `winget` if not already installed.
3. Launches `piu-yt-uploader.exe setup` to prompt (with masked input) for your Google Client ID/Secret, OBS password, and Cloudflare Tunnel token, sealing all of them into `C:\piu-yt-uploader\data\secrets.dpapi` via **Windows DPAPI** and pre-downloading `cloudflared.exe`.
4. Locks down NTFS permissions on `C:\piu-yt-uploader\data\`.
5. Registers and starts two Windows Scheduled Tasks:
   - **`PIU-YT-Uploader`** — starts hidden at logon, auto-restarts on crash, and supervises `cloudflared.exe`.
   - **`PIU-YT-Uploader-AutoUpdate`** — runs nightly at 4:00 AM (`piu-yt-uploader.exe self-update -restart-task PIU-YT-Uploader`).

---

## Security Note on Windows DPAPI

`data\secrets.dpapi` is encrypted by Windows LSASS using **user-scoped DPAPI (`CryptProtectData`)**:
- There are **no plaintext secrets on disk** (`config.json` only holds non-secret settings). Copying `C:\piu-yt-uploader\` off the PC yields unreadable ciphertext.
- Only the **same Windows user account on the same machine** can decrypt `data\secrets.dpapi`.
- **Hardening tip for a club PC:** If the arcade desktop runs as a standard Windows user (`arcade`), run `install.ps1` under a separate locked-down Windows account (and configure the Scheduled Task to run under that account with its password stored) so nobody sitting at the arcade keyboard can decrypt the DPAPI vault.

---

## Day-to-Day Commands

```powershell
# Re-run interactive setup (press Enter to keep existing secrets)
cd C:\piu-yt-uploader
.\piu-yt-uploader.exe setup

# Pull the latest GitHub Release immediately
.\piu-yt-uploader.exe self-update -restart-task PIU-YT-Uploader

# Check installed version
.\piu-yt-uploader.exe version
```

### Local Development / Building from Source

```bash
go test -race ./...
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -o piu-yt-uploader.exe ./cmd/piu-yt-uploader
```
