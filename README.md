# PIU Replay Uploader (`piu-yt-uploader`)

A multi-cab Pump It Up OBS replay uploader for arcade clubs and communities. Players sign in on their phone with Google, preview recent replays as short 30× time-lapses, and send their own run directly to their personal YouTube account as an unlisted video—without storing any Google OAuth credentials on the arcade PC.

See [DESIGN.md](DESIGN.md) for the full architecture and design notes.

- [For End-Users (Players)](#for-end-users-players)
- [For Site Admins (Clubs & Arcades)](#for-site-admins-clubs--arcades)
- [For Installer-Site Admins (Self-Hosting the Installer)](#for-installer-site-admins-self-hosting-the-installer)
- [Local Development](#local-development)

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

- **Simple browser deployment:** Stand up a site in minutes using the hosted web installer ([`cmd/installer`](cmd/installer)), a hermetic `mise` + `gcloud` local deploy, or the optional Cloud Run Button—then finish Google OAuth in a single pass with your exact callback URL already printed.
- **Multi-cab with granular allowlists:** Manage `allowed_emails`, `trigger_emails`, and `admin_emails` per cabinet in the in-app **Admin** tab or directly in **Firestore Studio** (`cabs/<cab-id>`).
- **Admin live health dashboard:** Inspect daemon online status, agent version, OBS WebSocket connection, Replay Buffer state, and 48-hour replay count in real time—plus run a live **Test Trigger OBS Save** check right from each cab card.
- **Fast mobile previews:** Each saved replay generates an end-of-clip JPEG thumbnail (results screen / player) and a ~1 MB silent 480p 30× time-lapse of the last 5 minutes so players can find their run quickly on cellular data.
- **Direct OBS PC → YouTube uploads:** Cloud Run mints a short-lived 1-hour access token per job; the Windows agent trims any excess over 14:55 from the **beginning** (`ffmpeg -c copy`, keeping the end of the run intact and avoiding YouTube's 15-minute cap on unverified channels) and streams the video directly to YouTube as `unlisted` without modifying the original OBS file.
- **Minimal arcade PC footprint:** The Windows PC stores only a revocable `cab_token` and local OBS WebSocket password, sealed with Windows DPAPI (`CryptProtectData`). No Google OAuth client secrets or player tokens ever touch the machine.
- **Lockstep tag-pinned updates:** Cloud Run pulls tagged container releases from GHCR nightly at 4:00 AM (or on demand from the Admin tab), and every connected Windows Cab Agent automatically updates—or rolls back—to match Cloud Run's exact GitHub release tag.
- **Low-cost, scale-to-zero friendly:** Adaptive heartbeat polling (`15s` idle / `2s` active) and a 2-day GCS lifecycle delete rule keep usage comfortably within Google Cloud's free tiers for typical club traffic.

---

## For End-Users (Players)

No app install or arcade PC login is required—everything works from your phone's browser.

1. **Sign in:** Open your club or arcade's uploader URL and sign in with your personal Google account. When prompted, approve YouTube upload access so the app can send videos to your own channel.
2. **Get allowlisted (if needed):** Access is controlled per cabinet so only approved players can pull camera footage. If you see a not-allowlisted / access-denied message—or don't see the cabinet you played on—contact your **site admin** (your club officer or arcade organizer) with the **exact Google email address** you signed in with and ask them to add you to that cab's `allowed_emails` list. *(If you're staff or an officer who should be able to remotely save replays, ask about `trigger_emails` too.)*
3. **Pick your cabinet:** If your site serves multiple cabs, select the one you played on.
4. **Find your run:** Browse replays saved over the last 48 hours. Each entry shows an end-of-clip thumbnail (usually the results screen) and a short ~1 MB 30× time-lapse of the last 5 minutes so you can scrub quickly on cellular data.
5. **Upload to YouTube:** Tap **Upload to YouTube**. The arcade PC automatically trims anything over 14:55 from the **beginning** (keeping the end of your run intact and staying under YouTube's 15-minute cap for unverified channels) and uploads directly to your channel as an **unlisted** video.
6. **Edit & share:** Open **YouTube Studio** on your phone or computer to trim further, rename, or publish when you're ready.

**Privacy:** Your Google credentials never live on the arcade PC—Cloud Run mints a short-lived upload token per job—and preview thumbnails/time-lapses automatically delete after 48 hours.

---

## For Site Admins (Clubs & Arcades)

A single deployed site supports **multi-cab setups** out of the box: you can connect as many cabinets / OBS PCs as your club runs to one Cloud Run site, each with its own display name, `allowed_emails` / `trigger_emails` / `admin_emails` lists, revocable agent token, and live health dashboard.

Setting up a site has two parts:
1. **Whole-site setup** (once per club/community)
2. **Per-cab setup** (repeat for each cabinet's Windows OBS PC)

### 1. Whole-Site Setup (One-Time)

**Prerequisite:** A Google Cloud project with billing enabled. Typical club traffic stays comfortably within Google Cloud's free tiers.

#### Recommended — Hosted Web Installer

The easiest way to deploy your site—with zero local installs and zero Cloud Shell—is the hosted installer at:

**[`https://piu-yt-installer.kevinmost.com`](https://piu-yt-installer.kevinmost.com)**

1. Open [`https://piu-yt-installer.kevinmost.com`](https://piu-yt-installer.kevinmost.com) and sign in with Google.
2. Select your Google Cloud project (the installer flags if billing isn't enabled yet).
3. Enter your global `ADMIN_EMAILS` (comma-separated Google emails), choose a region and timezone, and optionally set a custom domain and nightly auto-update preference.
4. Click **Deploy to Google Cloud**. Cloud Run provisions first in setup-pending mode so the live progress screen immediately prints your exact **Authorized JavaScript origin** and **Authorized redirect URI** (`https://<your-site>/auth/google/callback`) alongside direct Google Auth Platform links.
5. Follow the printed links to create an **OAuth 2.0 Web Client** with scopes `openid`, `email`, `profile`, and `https://www.googleapis.com/auth/youtube.upload` (*Note:* YouTube allows `unlisted` uploads from unverified projects with 100 uploads/day default quota; publish to **Production** or complete free Sensitive Scope verification to lift the 100-user cap.)
6. Drag and drop the downloaded `client_secret_*.json` file (or paste Client ID & Secret) into the installer. It is written straight to **your project's Secret Manager** and never stored by the installer.
7. Click **Revoke & Sign Out** when done to immediately revoke the installer's temporary access token.

#### Alternative — Local CLI Deploy

If you prefer not to use a hosted installer, run the exact same deploy-first single-pass OAuth flow directly from your machine:

```bash
# Hermetic toolchain (installs pinned go, fnox, age, jq, python, and gcloud isolated in .gcloud/)
mise install
mise run gcloud:auth
mise run server:deploy
```

Or run the script directly with an existing `gcloud`:

```bash
bash deploy/gcp-deploy.sh
```

Or non-interactively:

```bash
export GCP_PROJECT_ID="your-gcp-project-id"
export ADMIN_EMAILS="you@gmail.com"
export GOOGLE_OAUTH_JSON="$HOME/Downloads/client_secret_xxx.json" # optional
# export CUSTOM_DOMAIN="piu-yt.example.com"                      # optional
# export AUTO_UPDATE="false"                                     # optional
# export RELEASE_TAG="v0.3.1"                                    # optional
# export DEPLOY_FROM_SOURCE="true"                               # optional

bash deploy/gcp-deploy.sh
```

#### Optional — Run on Google Cloud Button

[![Run on Google Cloud](https://deploy.cloud.run/button.svg)](https://deploy.cloud.run?git_repo=https://github.com/kevinmost/piu-yt-uploader.git&revision=main)

Uses [`app.json`](app.json) inside Google Cloud Shell with no local setup. *(Note: Google's shared Cloud Run Button launcher occasionally hits `429` rate limits or Cloud Shell session caps; use the hosted installer or local CLI above if that happens.)*

#### Custom Domain (Optional)

Cloud Run's built-in `*.run.app` HTTPS URL works out of the box. To serve your site from a custom domain like `https://piu-yt.example.com` with a Google-managed TLS certificate:

- Set the custom domain during the installer wizard or via `CUSTOM_DOMAIN="piu-yt.example.com"` in [`deploy/gcp-deploy.sh`](deploy/gcp-deploy.sh).
- Follow [`docs/custom-domain.md`](docs/custom-domain.md) for Google Cloud Console UI steps, CLI steps, and a **Cloudflare DNS Walkthrough** (Search Console `TXT` verification, `CNAME` to `ghs.googlehosted.com` with **DNS Only / Gray Cloud** during TLS provisioning, and the final checklist).

#### Automatic Updates (Tag-Locked)

Both the Cloud Run backend and every connected Windows Cab Agent stay pinned to exact GitHub release tags so they never drift out of sync:

- **Cloud Run Backend:** When `AUTO_UPDATE=true` (default), a Cloud Scheduler job (`piu-yt-uploader-auto-update`, free tier) runs nightly at 4:00 AM and updates Cloud Run to the latest tagged image from `ghcr.io` via Artifact Registry—with zero recompilation. Global admins can also check and trigger updates immediately from the **Server Version** card in the **Admin** tab, or pause the Cloud Scheduler job anytime to pin a version.
- **Windows Cab Agent:** The agent never updates itself to `latest` independently. Every heartbeat returns Cloud Run's exact running tag (`desired_version`). When a mismatch is detected, the agent waits until any active uploads finish, downloads that exact GitHub release tag, verifies `checksums.txt` (SHA-256), swaps the executable, and restarts silently via Task Scheduler—supporting both upgrades and rollbacks automatically.

---

### 2. Per-Cab Setup (Repeat for Each Cabinet)

Once your site is deployed, repeat these steps for every cabinet / OBS PC you want to connect:

1. Open your deployed site, sign in with Google as a global admin, go to the **Admin** tab, and click **Create Cab & Generate Token**.
2. Configure the cabinet's fields (stored in Firestore at `cabs/<cab-id>` and editable anytime in the **Admin** tab or **Google Cloud Console → Firestore Studio** with no restart or redeploy):
   - `name` (string): Display name shown in the cab picker
   - `allowed_emails` (array of strings): Players who can preview time-lapses and upload replays from this cab
   - `trigger_emails` (array of strings): Trusted staff/officers who can remotely trigger OBS `SaveReplayBuffer`
   - `admin_emails` (array of strings): Cab-level admins who can monitor this cab, edit allowlists, and rotate its token
3. Copy the one-time **Cab Agent Token** (you can rotate it anytime from the **Admin** tab).
4. On that cabinet's Windows OBS PC (with OBS WebSocket enabled and Replay Buffer configured), run this one-liner in PowerShell:

```powershell
irm https://raw.githubusercontent.com/kevinmost/piu-yt-uploader/main/scripts/install-agent.ps1 | iex
```

The installer downloads and SHA-256-verifies `piu-yt-agent.exe` from GitHub Releases (or pins to `$env:PIU_YT_VERSION` if set), installs `ffmpeg` via `winget` if missing, seals your `cab_token` and `obs_ws_password` with Windows DPAPI, and registers a silent `conhost.exe --headless` startup Scheduled Task.

5. Back in the **Admin** tab, confirm that cabinet shows green **Daemon Online**, **OBS Connected**, and **Replay Buffer Active** badges, and click **Test Trigger OBS Save** to verify end-to-end replay saving.
6. Repeat steps 1–5 for any additional cabinets connected to your site.

### Logs & Troubleshooting

- **Cloud Run Server (GCP):** Structured JSON logs (with Google Cloud Logging `severity` and `message` fields) live in **Google Cloud Console → Cloud Run → `piu-yt-uploader` → Logs** (or **Cloud Logging → Logs Explorer**). Set `LOG_LEVEL=debug` on the service for verbose traces.
- **Windows Cab Agent:** Rotating structured logs are written to `C:\piu-yt-agent\data-agent\agent.log` (with automatic backups `agent.log.1`–`agent.log.3`). Tail live logs in PowerShell:
  ```powershell
  Get-Content "C:\piu-yt-agent\data-agent\agent.log" -Tail 50 -Wait
  ```

---

## For Installer-Site Admins (Self-Hosting the Installer)

**You probably don't need to stand one of these up.** For most clubs and communities, using [`https://piu-yt-installer.kevinmost.com`](https://piu-yt-installer.kevinmost.com) (as described in [For Site Admins](#for-site-admins-clubs--arcades)) is all you need—the installer is only touched briefly during initial site setup.

The installer ([`cmd/installer`](cmd/installer)) is included in this repository so that anyone who forks `piu-yt-uploader` to customize or add capabilities can own the entire deployment stack independently.

Hosting your own instance uses the hermetic toolchain in [`mise.toml`](mise.toml) (`go`, `fnox`, `age`, `jq`, `python`, and `gcloud` with the `beta` component isolated in `.gcloud/`) and `age`-encrypted secrets in [`fnox.toml`](fnox.toml):

```bash
mise install
mise run secrets:keygen                 # save ~/.config/fnox/piu-yt-uploader-age.txt to 1Password & GitHub secret FNOX_AGE_KEY, paste public key into fnox.toml
fnox set INSTALLER_GCP_PROJECT_ID
fnox set INSTALLER_PUBLIC_BASE_URL      # e.g. https://piu-yt-installer.example.com
mise run gcloud:auth
mise run installer:bootstrap-sa         # creates deployer SA and encrypts its JSON key into fnox.toml
mise run installer:deploy               # deploys Cloud Run, maps domain & prints OAuth callback URI
fnox set INSTALLER_GOOGLE_CLIENT_ID
fnox set INSTALLER_GOOGLE_CLIENT_SECRET
mise run installer:deploy               # enables Google Sign-In
```

Once `FNOX_AGE_KEY` is configured as a GitHub Actions secret, pushes to `main` automatically run tests and redeploy the installer via [`.github/workflows/deploy-installer.yml`](.github/workflows/deploy-installer.yml). See [`docs/installer.md`](docs/installer.md) for the complete walkthrough, security boundary, and environment variable reference.

---

## Local Development

`cmd/server` automatically falls back to local SQLite and disk blob storage when `GCP_PROJECT_ID` is unset:

```bash
export GOOGLE_CLIENT_ID="..."
export GOOGLE_CLIENT_SECRET="..."
export ADMIN_EMAILS="you@gmail.com"
mise run server:dev # or: go run ./cmd/server
```

Verify formatting, static checks, and tests:

```bash
mise run lint
mise run test
```
