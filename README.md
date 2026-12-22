# PIU Replay Uploader (`piu-yt-uploader`)

A multi-cab Pump It Up OBS replay uploader for arcade clubs and communities. Players sign in on their phone with Google, preview recent replays as short 30× time-lapses, and send their own run directly to their personal YouTube account as an unlisted video—without storing any Google OAuth credentials on the arcade PC.

[![Open in Cloud Shell](https://gstatic.com/cloudssh/images/open-btn.svg)](https://shell.cloud.google.com/cloudshell/editor?cloudshell_git_repo=https://github.com/kevinmost/piu-yt-uploader.git&cloudshell_git_branch=main&cloudshell_tutorial=docs/cloudshell-tutorial.md)

See [DESIGN.md](DESIGN.md) for the full architecture and design notes.

## How It Works

```text
Player's Phone ──HTTPS──▶ Google Cloud Run Web App (*.run.app or custom domain)
                            │  • Single Google OAuth login
                            │  • Multi-cab configs & per-cab allowlists in Firestore + Admin UI
                            │    - allowed_emails: preview & upload saved replays
                            │    - trigger_emails: remotely trigger OBS SaveReplayBuffer
                            │    - admin_emails: monitor cab health, edit allowlists & rotate tokens
                            │  • OAuth secrets & encrypted player refresh tokens stay in GCP
                            ▼
                        Firestore + Cloud Storage (auto-expiring thumbs & 5-min time-lapses)
                            ▲
                            │ outbound HTTPS only (adaptive 15s idle / 2s active poll; no port forwarding)
                            │
Windows OBS PC (piu-yt-agent.exe)
   ├─ DPAPI-sealed cab_token + obs_ws_password (no OAuth secrets on disk)
   ├─ Syncs end-of-clip JPEG thumbnail + 10-sec 30× time-lapse of the last 5 minutes
   ├─ Executes authorized SaveReplayBuffer commands from trigger_emails users
   └─ Locally trims >14:55 from the start via ffmpeg & uploads directly to YouTube
```

## Features

- **Browser-based Cloud Shell deployment:** Launch Google Cloud Shell directly from the button above and run one interactive script to provision Firestore, the auto-expiring Cloud Storage bucket, Secret Manager, nightly updates, and Cloud Run with an automatic `https://<service>.run.app` URL.
- **Multi-cab with granular allowlists:** Manage `allowed_emails`, `trigger_emails`, and `admin_emails` per cabinet in the in-app **Admin** tab or directly in **Firestore Studio** (`cabs/<cab-id>`).
- **Admin live health dashboard:** Inspect daemon online status, agent version, OBS WebSocket connection, Replay Buffer state, and 48-hour replay count in real time—plus run a live **Test Trigger OBS Save** check right from each cab card.
- **Fast mobile previews:** Each saved replay generates an end-of-clip JPEG thumbnail (results screen / player) and a ~1 MB silent 480p 30× time-lapse of the last 5 minutes so players can find their run quickly on cellular data.
- **Direct OBS PC → YouTube uploads:** Cloud Run mints a short-lived 1-hour access token per job; the Windows agent trims any excess over 14:55 from the **beginning** (`ffmpeg -c copy`, keeping the end of the run intact and avoiding YouTube's 15-minute cap on unverified channels) and streams the video directly to YouTube as `unlisted` without modifying the original OBS file.
- **Minimal arcade PC footprint:** The Windows PC stores only a revocable `cab_token` and local OBS WebSocket password, sealed with Windows DPAPI (`CryptProtectData`). No Google OAuth client secrets or player tokens ever touch the machine.
- **Lockstep tag-pinned updates:** Cloud Run pulls tagged container releases from GHCR nightly at 4:00 AM (or on demand from the Admin tab), and every connected Windows Cab Agent automatically updates—or rolls back—to match Cloud Run's exact GitHub release tag.
- **Low-cost, scale-to-zero friendly:** Adaptive heartbeat polling (`15s` idle / `2s` active) and a 2-day GCS lifecycle delete rule keep usage comfortably within Google Cloud's free tiers for typical club traffic.

---

## Quickstart Setup

### 1. Create Google OAuth Credentials

In the Google Cloud project where you want to host the app:

1. Enable **YouTube Data API v3**.
2. Open **Google Auth Platform** and configure the consent screen (**External**), adding scopes:
   - `openid`
   - `email`
   - `profile`
   - `https://www.googleapis.com/auth/youtube.upload`
   - *Note:* As of November 2026, YouTube allows `unlisted` uploads from unverified API projects, with a default quota of **100 uploads/day**. Publish to **Production** (supports up to 100 lifetime users behind Google's unverified-app warning) or submit free Sensitive Scope verification (~3–5 business days) to lift both limits.
3. Create an **OAuth 2.0 Web application** client and copy the **Client ID** and **Client Secret** (you'll add the authorized redirect URI right after step 2).

### 2. Deploy to Google Cloud Run

#### Option A: Deploy in Browser with Cloud Shell (Recommended)

Click the button below to clone this repo into Google Cloud Shell with a guided walkthrough alongside the terminal—no local `gcloud` or Docker installation required:

[![Open in Cloud Shell](https://gstatic.com/cloudssh/images/open-btn.svg)](https://shell.cloud.google.com/cloudshell/editor?cloudshell_git_repo=https://github.com/kevinmost/piu-yt-uploader.git&cloudshell_git_branch=main&cloudshell_tutorial=docs/cloudshell-tutorial.md)

When prompted, tick **Trust repo** and click **Confirm**, then run:

```bash
bash deploy/gcp-deploy.sh
```

The interactive script prompts for your GCP Project ID, admin email(s), OAuth Client ID & Secret (masked), region, timezone, optional custom domain, and nightly auto-update toggle. It automatically enables required GCP APIs, creates the Firestore database, 2-day auto-expiring GCS bucket, Artifact Registry remote repo mirroring `ghcr.io`, and Secret Manager wiring, deploys the latest tagged release image from GHCR to Cloud Run, schedules nightly updates, and configures `PUBLIC_BASE_URL`.

#### Option B: Deploy from Your Machine

With `gcloud` installed and authenticated locally, run `bash deploy/gcp-deploy.sh` interactively—or pass environment variables directly for non-interactive runs:

```bash
export GCP_PROJECT_ID="your-gcp-project-id"
export ADMIN_EMAILS="you@gmail.com"
export GOOGLE_CLIENT_ID="YOUR_CLIENT_ID.apps.googleusercontent.com"
export GOOGLE_CLIENT_SECRET="YOUR_CLIENT_SECRET"
export TIMEZONE="America/New_York"          # optional
# export CUSTOM_DOMAIN="piu-yt.example.com" # optional
# export AUTO_UPDATE="false"                # optional: disable nightly updates
# export RELEASE_TAG="v0.3.0"               # optional: pin a specific GHCR tag (default: latest)
# export DEPLOY_FROM_SOURCE="true"          # optional: build from local source instead of GHCR

bash deploy/gcp-deploy.sh
```

After either option finishes, copy the printed callback URL (`https://<service>.run.app/auth/google/callback`, or `https://piu-yt.example.com/auth/google/callback` if using a custom domain) and add it to your Google OAuth Web Client's **Authorized redirect URIs**.

### 3. Register Your Cab & Install the Windows Agent

1. Open your deployed URL, sign in with Google, go to the **Admin** tab, and click **Create Cab & Generate Token**.
2. Copy the one-time **Cab Agent Token** and add players to `allowed_emails` (and trusted staff/officers to `trigger_emails`).
3. On the Windows OBS PC, run this one-liner in PowerShell:

```powershell
irm https://raw.githubusercontent.com/kevinmost/piu-yt-uploader/main/scripts/install-agent.ps1 | iex
```

The installer downloads and SHA-256-verifies `piu-yt-agent.exe` from GitHub Releases (or pins to `$env:PIU_YT_VERSION` if set), installs `ffmpeg` via `winget` if missing, seals your `cab_token` and `obs_ws_password` with Windows DPAPI, and registers a silent `conhost.exe --headless` startup Scheduled Task.

4. Back in the **Admin** tab, confirm your cab shows green **Daemon Online**, **OBS Connected**, and **Replay Buffer Active** badges, and click **Test Trigger OBS Save** to verify end-to-end replay saving.

---

## Automatic Updates (Tag-Locked)

Both the Cloud Run backend and every Windows Cab Agent stay pinned to exact GitHub release tags so they never drift out of sync:

- **Cloud Run Backend:** When `AUTO_UPDATE=true` (default), a Cloud Scheduler job (`piu-yt-uploader-auto-update`, free tier) runs nightly at 4:00 AM and updates Cloud Run to the latest tagged image from `ghcr.io` via Artifact Registry—with zero recompilation. Global admins can also check and trigger updates immediately from the **Server Version** card in the **Admin** tab, or pause the Cloud Scheduler job anytime to pin a version.
- **Windows Cab Agent:** The agent never updates itself to `latest` independently. Every heartbeat returns Cloud Run's exact running tag (`desired_version`). When a mismatch is detected, the agent waits until any active uploads finish, downloads that exact GitHub release tag, verifies `checksums.txt` (SHA-256), swaps the executable, and restarts silently via Task Scheduler—supporting both upgrades and rollbacks automatically.

---

## Custom Domain (Optional)

Cloud Run's built-in `*.run.app` HTTPS URL works out of the box. If you'd like to serve the app from a custom domain like `https://piu-yt.example.com` with a Google-managed TLS certificate:

- Pass `CUSTOM_DOMAIN="piu-yt.example.com"` during the Cloud Run Button prompt or before running [`deploy/gcp-deploy.sh`](deploy/gcp-deploy.sh).
- Follow [`docs/custom-domain.md`](docs/custom-domain.md) for Google Cloud Console UI steps, CLI steps, and a **Cloudflare DNS Walkthrough** (Search Console `TXT` verification, `CNAME` to `ghs.googlehosted.com` with **DNS Only / Gray Cloud** during TLS provisioning, and the final 3-item checklist).

---

## Managing Cabs & Allowlists

Each cabinet is stored in Firestore at `cabs/<cab-id>`:

- `name` (string): Display name shown in the cab picker
- `allowed_emails` (array of strings): Users who can preview time-lapses and upload replays
- `trigger_emails` (array of strings): Users who can remotely trigger OBS `SaveReplayBuffer`
- `admin_emails` (array of strings): Users who can manage this cabinet in the **Admin** tab

Edit these anytime in the in-app **Admin** tab or directly in **Google Cloud Console → Firestore Studio** with no restart or redeploy required.

---

## Logs & Troubleshooting

- **Cloud Run Server (GCP):** Structured JSON logs (with Google Cloud Logging `severity` and `message` fields) live in **Google Cloud Console → Cloud Run → `piu-yt-uploader` → Logs** (or **Cloud Logging → Logs Explorer**). Set `LOG_LEVEL=debug` on the service for verbose traces.
- **Windows Cab Agent:** Rotating structured logs are written to `C:\piu-yt-agent\data-agent\agent.log` (with automatic backups `agent.log.1`–`agent.log.3`). Tail live logs in PowerShell:
  ```powershell
  Get-Content "C:\piu-yt-agent\data-agent\agent.log" -Tail 50 -Wait
  ```

---

## Local Development

`cmd/server` automatically falls back to local SQLite and disk blob storage when `GCP_PROJECT_ID` is unset:

```bash
export GOOGLE_CLIENT_ID="..."
export GOOGLE_CLIENT_SECRET="..."
export ADMIN_EMAILS="you@gmail.com"
go run ./cmd/server
```

Verify formatting, static checks, and tests:

```bash
go vet ./...
GOOS=windows GOARCH=amd64 go vet ./...
go test -race ./...
```
