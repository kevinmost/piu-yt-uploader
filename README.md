# Stream Cab

A federated arcade replay uploader for rhythm-game and arcade communities. Players open their arcade's link on their phone, sign in with Google, preview recent OBS replays as short 30× time-lapses, and send their own run directly to their personal YouTube account as an unlisted video—without storing any Google OAuth credentials on the arcade PC.

See [DESIGN.md](DESIGN.md) for the full architecture and design notes.

- [For Players](#for-players)
- [For Arcade Owners](#for-arcade-owners)
- [For Hub Admins (Self-Hosting)](#for-hub-admins-self-hosting)
- [Local Development](#local-development)

## How It Works

```text
Player's Phone ──HTTPS──▶ Stream Cab Hub (https://stream.cab/<slug>)
                            │  • Unlisted-only slug directory (Firestore)
                            │  • Serves the web UI with per-arcade CSP & API origin
                            │  • Zero YouTube or Cloud Platform credentials in player views
                            ▼
Arcade's Cloud Run Backend (*.run.app, owned by the arcade's own GCP project)
                            │  • Cross-origin Google OAuth login (Bearer token) + per-cab allowlists:
                            │      - allowed_emails: preview & upload saved replays
                            │      - trigger_emails: remotely trigger OBS SaveReplayBuffer
                            │      - admin_emails: monitor cab health, edit allowlists & rotate tokens
                            │  • Isolated per-arcade YouTube Data API quota & secret storage
                            │  • HMAC-signed short-lived media URLs (auto-expiring previews in GCS)
                            ▲
                            │ outbound HTTPS only (adaptive 15s idle / 2s active poll; no port forwarding)
                            │
Windows OBS PC (stream-cab-daemon.exe)
   ├─ DPAPI-sealed cab_token + obs_ws_password (no OAuth secrets on disk)
   ├─ Syncs end-of-clip JPEG thumbnail + 10-sec 30× time-lapse of the last 5 minutes
   ├─ Executes authorized SaveReplayBuffer commands from trigger_emails users
   └─ Locally trims >14:55 from the start via ffmpeg & uploads directly to YouTube
```

## Features

- **Clean arcade links with isolated backends:** Every arcade gets clean player (`https://stream.cab/<slug>`) and admin (`https://stream.cab/admin/<slug>`) URLs backed by its own Google Cloud Run service, Firestore database, and YouTube upload quota.
- **Unlisted-only directory:** Arcades are looked up strictly by slug—there is no public browse or directory-listing endpoint.
- **Multi-cab with granular allowlists:** Manage `allowed_emails`, `trigger_emails`, and `admin_emails` per cabinet in the in-app **Admin** tab or directly in **Firestore Studio** (`cabs/<cab-id>`).
- **Live cab health dashboard:** Inspect daemon online status, daemon version, OBS WebSocket connection, Replay Buffer state, and 48-hour replay count in real time—plus run a live **Test Trigger OBS Save** check right from each cab card.
- **Fast mobile previews:** Each saved replay generates an end-of-clip JPEG thumbnail and a ~1 MB silent 480p 30× time-lapse of the last 5 minutes so players can find their run quickly on cellular data.
- **Direct OBS PC → YouTube uploads:** The arcade backend mints a short-lived 1-hour access token per job; the Windows daemon trims any excess over 14:55 from the **beginning** (`ffmpeg -c copy`, keeping the end of the run intact and avoiding YouTube's 15-minute cap on unverified channels) and streams the video directly to YouTube as `unlisted` without modifying the original OBS file.
- **Minimal arcade PC footprint:** The Windows PC stores only a revocable `cab_token` and local OBS WebSocket password, sealed with Windows DPAPI (`CryptProtectData`). No Google OAuth client secrets or player tokens ever touch the machine.
- **Lockstep tag-pinned updates:** Each arcade's Cloud Run backend tracks tagged releases from GHCR nightly at 4:00 AM (or on demand from the Admin tab), and every connected Windows Cab Daemon automatically updates—or rolls back—to match that exact release tag.
- **Low-cost, scale-to-zero friendly:** Adaptive heartbeat polling (`15s` idle / `2s` active) and a 2-day GCS lifecycle delete rule keep typical arcade traffic comfortably within Google Cloud's free tiers.

---

## For Players

No app install or arcade PC login is required—everything works from your phone's browser.

1. **Open your arcade's link:** Visit `https://stream.cab/<slug>` (provided by your arcade or club organizer), or enter the arcade slug at `https://stream.cab`. Your browser remembers recently visited arcades locally for quick access next time.
2. **Sign in:** Tap **Sign in with Google** and approve YouTube upload access so the app can send videos to your own channel.
3. **Get allowlisted (if needed):** Access is controlled per cabinet so only approved players can pull footage. If you see an access-denied message—or don't see the cabinet you played on—send your arcade organizer the **exact Google email address** you signed in with and ask them to add you to that cab's `allowed_emails` list. *(If you're staff who should remotely trigger replay saves, ask about `trigger_emails` too.)*
4. **Pick your cabinet:** If your arcade serves multiple cabs, select the one you played on.
5. **Find your run:** Browse replays saved over the last 48 hours. Each entry shows an end-of-clip thumbnail (usually the results screen) and a short ~1 MB 30× time-lapse of the last 5 minutes so you can scrub quickly on cellular data.
6. **Upload to YouTube:** Tap **Upload to YouTube**. The arcade PC automatically trims anything over 14:55 from the **beginning** (keeping the end of your run intact) and uploads directly to your channel as an **unlisted** video.
7. **Edit & share:** Open **YouTube Studio** to trim further, rename, or publish when you're ready.

**Privacy:** Your Google credentials never live on the arcade PC—the arcade backend mints a short-lived upload token per job—and preview thumbnails/time-lapses automatically delete after 48 hours.

---

## For Arcade Owners

A single deployed arcade backend supports **multi-cab setups** out of the box: connect as many cabinets / OBS PCs as your arcade runs, each with its own display name, `allowed_emails` / `trigger_emails` / `admin_emails` lists, revocable daemon token, and live health dashboard.

Setting up your arcade has two parts:
1. **Whole-site setup** (once per arcade)
2. **Per-cab setup** (repeat for each cabinet's Windows OBS PC)

### 1. Whole-Site Setup (One-Time)

**Prerequisite:** A Google Cloud project with billing enabled. Typical arcade traffic stays comfortably within Google Cloud's free tiers.

1. Open **[`https://stream.cab/admin/deploy`](https://stream.cab/admin/deploy)** and sign in with Google. *(Only the `/admin/deploy` wizard requests Cloud Platform access so it can provision resources inside your own GCP project; its session cookie is scoped to `Path=/admin/deploy` and normal player and admin pages never request it.)*
2. Choose your **Arcade Name** and **URL Slug** (which becomes `https://stream.cab/<slug>` for players and `https://stream.cab/admin/<slug>` for staff).
3. Select your Google Cloud project (the wizard flags if billing isn't enabled yet).
4. Enter your global **Admin Emails** (comma-separated Google emails), choose a region, timezone, optional replay title prefix, and nightly auto-update preference.
5. Click **Deploy to Google Cloud**. Your Cloud Run service provisions in your GCP project and immediately prints your exact **Authorized JavaScript origin** and **Authorized redirect URI** (`https://<your-backend>.run.app/auth/google/callback`) alongside direct Google Auth Platform links.
6. Follow the printed links to finish Google Auth Platform setup:
   - Initialize the consent screen (**External** — leave App Logo blank unless you plan to verify), then add scopes `openid`, `email`, `profile`, and `https://www.googleapis.com/auth/youtube.upload` under **Data Access**.
   - **Important — Publish App:** Open **Audience**, click **Publish App**, and **Confirm**. Ignore/close any prompt asking to "Submit for verification" — your app is already **In production**. Leaving it in **Testing** blocks everyone with `Error 403: access_denied` unless you manually add each player as a Test User in GCP. Unverified production apps support up to 100 lifetime unique users (players click **Advanced → Go to ... (unsafe)** once on first sign-in), and Stream Cab's per-cab allowlist becomes your single source of truth. *(Personal YouTube accounts work; YouTube Brand Accounts require full verification.)*
   - Create an **OAuth 2.0 Web Client** with the exact **Authorized JavaScript origin** and **Authorized redirect URI** printed by the wizard.
7. Drag and drop the downloaded `client_secret_*.json` file (or paste Client ID & Secret) into the wizard. It is written straight to **your project's Secret Manager** and never stored by the Hub.
8. Click **Revoke Installer Access & Sign Out** when finished to immediately revoke the wizard's temporary access token.

Your backend stays on its free `*.run.app` HTTPS URL with zero custom domain setup required—players use `https://stream.cab/<slug>` and admins use `https://stream.cab/admin/<slug>`.

#### Automatic Updates (Tag-Locked)

Both your arcade's Cloud Run backend and every connected Windows Cab Daemon stay pinned to exact GitHub release tags so they never drift out of sync:

- **Cloud Run Backend:** When auto-update is enabled, a Cloud Scheduler job runs nightly at 4:00 AM and updates Cloud Run to the latest tagged image from `ghcr.io` via Artifact Registry. Global admins can also check and trigger updates immediately from the **Server Version** card in the **Admin** tab, or pause the scheduler job anytime to pin a version.
- **Windows Cab Daemon:** Every heartbeat returns Cloud Run's exact running tag (`desired_version`). When a mismatch is detected, the daemon waits until active uploads finish, downloads that exact GitHub release tag, verifies `checksums.txt` (SHA-256), swaps the executable, and restarts silently via Task Scheduler—supporting both upgrades and rollbacks automatically.

---

### 2. Per-Cab Setup (Repeat for Each Cabinet)

1. Open **`https://stream.cab/admin/<slug>`**, sign in with Google as a global admin, and click **Create Cab & Generate Token**.
2. Configure the cabinet's fields (stored in Firestore at `cabs/<cab-id>` and editable anytime in the **Admin** tab or **Google Cloud Console → Firestore Studio** with no restart required):
   - `name` (string): Display name shown in the cab picker
   - `allowed_emails` (array of strings): Players who can preview time-lapses and upload replays from this cab
   - `trigger_emails` (array of strings): Trusted staff who can remotely trigger OBS `SaveReplayBuffer`
   - `admin_emails` (array of strings): Cab-level admins who can monitor this cab, edit allowlists, and rotate its token
3. Copy the one-time **Cab Daemon Token** (you can rotate it anytime from the **Admin** tab).
4. On that cabinet's Windows OBS PC (with OBS WebSocket enabled and Replay Buffer configured), run this one-liner in PowerShell:

```powershell
irm https://raw.githubusercontent.com/kevinmost/stream-cab/main/scripts/install-daemon.ps1 | iex
```

The installer downloads and SHA-256-verifies `stream-cab-daemon.exe` from GitHub Releases (or pins to `$env:STREAM_CAB_VERSION` if set), installs `ffmpeg` via `winget` if missing, seals your `cab_token` and `obs_ws_password` with Windows DPAPI, and registers a silent `conhost.exe --headless` startup Scheduled Task (`StreamCab-Daemon`).

5. Back at **`https://stream.cab/admin/<slug>`**, confirm that cabinet shows green **Daemon Online**, **OBS Connected**, and **Replay Buffer Active** badges, and click **Test Trigger OBS Save** to verify end-to-end replay saving.
6. Repeat steps 1–5 for any additional cabinets at your arcade.

### Logs & Troubleshooting

- **Cloud Run Server (GCP):** Structured JSON logs (with Google Cloud Logging `severity` and `message` fields) live in **Google Cloud Console → Cloud Run → `stream-cab-server` → Logs** (or **Cloud Logging → Logs Explorer**). Set `LOG_LEVEL=debug` on the service for verbose traces.
- **Windows Cab Daemon:** Rotating structured logs are written to `C:\stream-cab-daemon\data-daemon\daemon.log` (with automatic backups `daemon.log.1`–`daemon.log.3`). Tail live logs in PowerShell:
  ```powershell
  Get-Content "C:\stream-cab-daemon\data-daemon\daemon.log" -Tail 50 -Wait
  ```

---

## For Hub Admins (Self-Hosting)

**Most arcades do not need to self-host a Hub.** Using `https://stream.cab/admin/deploy` (above) connects you to the shared Hub while keeping all your data, OAuth credentials, and YouTube quota completely inside your own GCP project.

Self-hosting the Hub (`cmd/hub`) is designed for forks or communities that want their own domain (for example `https://example.com` — or omit it to use the Cloud Run `*.run.app` URL directly). The workflow is completely hermetic—**`mise` is the only tool prerequisite**—using pinned `go`, `node`, `pnpm`, `fnox`, `age`, `jq`, `python`, and `gcloud` (isolated under `.gcloud/`) plus `age`-encrypted secrets in [`fnox.toml`](fnox.toml):

```bash
mise install
mise run secrets:keygen                  # save ~/.config/fnox/stream-cab-age.txt to your password manager & GitHub secret FNOX_AGE_KEY; add public key to fnox.toml
fnox set HUB_GCP_PROJECT_ID
# Optional custom domain (omit to run on the Cloud Run *.run.app URL):
# fnox set HUB_BASE_URL                  # e.g. https://example.com
mise run gcloud:auth
mise run hub:bootstrap-sa                # enables APIs, ensures Firestore, creates deployer SA & sets up keyless WIF in fnox.toml
mise run fnox:store-gcloud-api-credentials # prints project-scoped OAuth steps & encrypts ID/secret into fnox.toml
mise run hub:deploy                      # builds Dockerfile.hub, deploys Cloud Run, syncs OAuth secrets & configures DNS
```

Once `FNOX_AGE_KEY` is configured as a GitHub Actions secret and `HUB_GCP_PROJECT_ID` is stored in `fnox.toml`, pushes to `main` touching Hub or web UI files automatically run tests and redeploy via [`.github/workflows/deploy-hub.yml`](.github/workflows/deploy-hub.yml).

See [`docs/hub.md`](docs/hub.md) for the complete self-hosting guide, security boundary, apex vs subdomain DNS instructions, Cloudflare Gray Cloud setup, service-account domain mapping notes, and full environment variable reference.

---

## Local Development

The web UI lives in `web/` (React 19, TypeScript, Vite, Tailwind CSS v4, managed with `pnpm`) and compiles into `internal/webui/dist/` (embedded by both `cmd/server` and `cmd/hub` via `internal/webui`).

Install dependencies once after cloning:

```bash
mise install
mise run web:install
```

Both binaries run locally with zero GCP setup required and automatically trigger `mise run web:build` before starting:

- **Per-arcade server** (falls back to SQLite + local disk blob storage when `GCP_PROJECT_ID` is unset):
  ```bash
  export GOOGLE_CLIENT_ID="..."
  export GOOGLE_CLIENT_SECRET="..."
  export ADMIN_EMAILS="you@gmail.com"
  mise run server:dev
  ```
- **Hub** (runs on `http://localhost:8080` with an in-memory slug directory):
  ```bash
  mise run hub:dev
  ```
  Routes: `/` serves the player landing page, `/{slug}` opens the player app, `/admin` serves the admin home, `/admin/{slug}` opens arcade management, and `/admin/deploy` opens the installer wizard.
- **Web UI HMR dev server** (proxies API requests to `http://localhost:8080`):
  ```bash
  mise run web:dev
  ```

Verify static checks, builds, and tests:

```bash
mise run lint
mise run test
mise run build
```
