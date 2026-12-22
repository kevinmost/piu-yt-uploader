# PIU Replay Uploader (`piu-yt-uploader`)

Cloudflare-free, multi-cab Pump It Up OBS replay uploader built on **Google Cloud Run + Firestore + Cloud Storage** plus a tiny outbound **Windows Cab Agent** (`piu-yt-agent.exe`).

See [DESIGN.md](DESIGN.md) for the full architecture.

## How It Works

```text
Player's Phone ──HTTPS──▶ GCP Cloud Run (free *.run.app HTTPS URL)
                            │  • Single Google OAuth login (no Cloudflare Access!)
                            │  • Multi-cab configs & allowlists in Firestore + Admin UI
                            │    - allowed_emails: preview & upload saved replays
                            │    - trigger_emails: separate allowlist to trigger OBS SaveReplayBuffer
                            │    - admin_emails: manage cab allowlists & rotate cab tokens
                            │  • All Google OAuth secrets & player refresh tokens stay strictly in GCP
                            ▼
                        Firestore + Cloud Storage (48h auto-expiry for thumbs & 5-min time-lapses)
                            ▲
                            │ outbound HTTPS only (adaptive 15s idle / 2s active poll; zero port forwarding)
                            │
Windows OBS PC (piu-yt-agent.exe)
   ├─ DPAPI-sealed cab_token + obs_ws_password (zero OAuth secrets on disk!)
   ├─ Syncs end-of-clip JPEG thumbnail + 10-sec 30x time-lapse of last 5 minutes
   ├─ Executes gated SaveReplayBuffer commands from trigger_emails users
   └─ Locally start-trims >14:55 via ffmpeg & streams 2 GB uploads DIRECTLY to YouTube
```

## Features

- **Zero Cloudflare, zero custom domain required:** Cloud Run provides an automatic `https://<service>.run.app` HTTPS URL valid for Google OAuth out of the box (custom domains still work optionally).
- **Single Google OAuth login + separate per-cab allowlists:** Manage `allowed_emails`, `trigger_emails`, and `admin_emails` right in the in-app **Admin** tab or directly in **GCP Firestore Console** (`cabs/{cabId}`).
- **Zero OAuth secrets or player refresh tokens on the club PC:** The Windows OBS PC only stores a single revocable `cab_token` (+ local OBS password), sealed with Windows DPAPI (`CryptProtectData`).
- **5-minute → 10-second 30× time-lapse previews:** The Cab Agent encodes a tiny (~1 MB) silent 480p time-lapse of the last 5 minutes plus an end-of-clip JPEG thumbnail (showing the PIU results screen / player) so players can identify their run instantly on cell data.
- **Direct OBS PC → YouTube uploads:** Cloud Run mints a short-lived 1-hour access token per upload job; the Cab Agent trims excess seconds from the **beginning** (`ffmpeg -c copy` to 14:55 so unverified channels never hit `videoTooLong`) and streams the full video directly to YouTube (`unlisted`, original OBS file untouched).
- **Scale-to-zero friendly (~$0/mo):** Adaptive heartbeat polling (`15s` idle / `2s` active) + GCS 2-day lifecycle auto-delete keep Cloud Run, Firestore, and GCS comfortably inside GCP's free tiers.

---

## Deploying to Google Cloud (Once)

### 1. Create Google OAuth Credentials

In the GCP project you'll deploy to:
1. Enable **YouTube Data API v3**.
2. Configure **Google Auth Platform** (External, scopes: `openid`, `email`, `profile`, `https://www.googleapis.com/auth/youtube.upload`).
   - *Note:* As of November 2026, YouTube no longer locks uploads from unverified API projects to private, and default quota includes **100 uploads/day**. Publish to Production (up to 100 lifetime users behind the unverified-app warning) or complete free Sensitive Scope verification (~3–5 business days) to lift both limits.
3. Create an **OAuth 2.0 Web application** client and copy the **Client ID** and **Client Secret** (you'll add the Cloud Run callback URL right after step 2).

### 2. Deploy Cloud Run + Firestore + GCS

Run [`deploy/gcp-deploy.sh`](deploy/gcp-deploy.sh) from your machine with `gcloud` authenticated:

```bash
export GCP_PROJECT_ID="your-gcp-project-id"
export ADMIN_EMAILS="you@gmail.com"
export GOOGLE_CLIENT_ID="YOUR_CLIENT_ID.apps.googleusercontent.com"
export GOOGLE_CLIENT_SECRET="YOUR_CLIENT_SECRET"
export TIMEZONE="America/New_York" # optional
# export CUSTOM_DOMAIN="piu-yt.example.com" # optional: map a custom domain on Cloud Run

bash deploy/gcp-deploy.sh
```

The script enables the GCP APIs, creates the Firestore Native database, creates a GCS bucket with a 2-day auto-delete rule, stores your OAuth credentials + a generated AES-256 token encryption key in Secret Manager, and deploys [`cmd/server`](cmd/server) to Cloud Run.

Copy the printed callback URL (`https://<service>.run.app/auth/google/callback`, or `https://piu-yt.example.com/auth/google/callback` if `CUSTOM_DOMAIN` is set) into your Google OAuth Web Client's **Authorized redirect URIs**.

### 3. Register Your Cab & Install the Windows Agent

1. Open your Cloud Run URL, sign in with Google, open the **Admin** tab, and click **Create Cab & Generate Token**. Copy the one-time **Cab Agent Token** (and add regulars to `allowed_emails` and officers to `trigger_emails`).
2. Tag a release (e.g. `git tag v0.2.0 && git push origin v0.2.0`) so GitHub Actions builds `piu-yt-agent-windows-amd64.exe`.
3. On the Windows OBS PC, run this one-liner in PowerShell:

```powershell
irm https://raw.githubusercontent.com/kevinmost/piu-yt-uploader/main/scripts/install-agent.ps1 | iex
```

That downloads & verifies `piu-yt-agent.exe`, installs `ffmpeg` via `winget`, seals your `cab_token` + `obs_ws_password` with Windows DPAPI, and registers silent `conhost.exe --headless` startup + nightly 4 AM `self-update` Scheduled Tasks.

---

## Custom Domain (Optional — Cloudflare DNS or Any Registrar)

Cloud Run's built-in `*.run.app` URL works out of the box, so a custom domain is completely optional. If you want a custom URL like `https://piu-yt.example.com` with a Google-managed TLS certificate:

- **Via CLI:** set `export CUSTOM_DOMAIN="piu-yt.example.com"` before running [`deploy/gcp-deploy.sh`](deploy/gcp-deploy.sh). The script sets `PUBLIC_BASE_URL=https://piu-yt.example.com`, ensures the Cloud Run domain mapping exists, and prints the exact `CNAME` (`ghs.googlehosted.com`), OAuth callback URL, and Windows Cab Agent `server_url`.
- **Via Google Cloud Console UI or Cloudflare DNS:** see the full step-by-step guide in [`docs/custom-domain.md`](docs/custom-domain.md), including the **Cloudflare DNS Walkthrough** (Google Search Console `TXT` verification, `CNAME` to `ghs.googlehosted.com` with **DNS Only / Gray Cloud** during Google TLS provisioning, and the final 3-item setup checklist).

---

## Managing Cabs Directly in GCP Firestore Console

Every cab is a plain document in Firestore at `cabs/<cab-id>`:

- `name` (string): Display name shown in the cab picker
- `allowed_emails` (array of strings): Emails allowed to view 5-min time-lapses and upload replays
- `trigger_emails` (array of strings): Separate allowlist of emails allowed to trigger remote OBS `SaveReplayBuffer`
- `admin_emails` (array of strings): Emails allowed to manage this cab in the in-app Admin tab

You can edit these arrays either in the in-app **Admin** tab or directly in **Google Cloud Console → Firestore Studio** with zero restarts or redeploys.

---

## Logs & Troubleshooting

- **Cloud Run Server (GCP):** Structured JSON logs (with Google Cloud Logging `severity` / `message` fields) are available in **Google Cloud Console → Cloud Run → `piu-yt-uploader` → Logs** (or **Cloud Logging → Logs Explorer**). Set `LOG_LEVEL=debug` on the Cloud Run service if you need verbose request/handler traces.
- **Windows Cab Agent:** Rotating structured logs are written to `C:\piu-yt-agent\data-agent\agent.log` (with automatic backups `agent.log.1`–`agent.log.3`). Tail live logs in PowerShell with:
  ```powershell
  Get-Content "C:\piu-yt-agent\data-agent\agent.log" -Tail 50 -Wait
  ```

---

## Local Development (Zero GCP Needed)

`cmd/server` automatically falls back to local SQLite + disk blob storage when `GCP_PROJECT_ID` is unset:

```bash
export GOOGLE_CLIENT_ID="..."
export GOOGLE_CLIENT_SECRET="..."
export ADMIN_EMAILS="you@gmail.com"
go run ./cmd/server
```

Run tests & verify all builds:

```bash
go vet ./...
GOOS=windows GOARCH=amd64 go vet ./...
go test -race ./...
```
