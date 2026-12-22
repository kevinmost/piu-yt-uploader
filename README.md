# Stream Cab

A multi-tenant arcade replay uploader for rhythm-game and arcade communities. Players open their arcade's link on their phone, sign in with Google, preview recent OBS replays as short 30× time-lapses, and send their own run directly to their personal YouTube account as an unlisted video—with zero Google Cloud setup for arcade owners and zero OAuth credentials on the arcade PC.

See [DESIGN.md](DESIGN.md) for architecture notes and [docs/self-hosting.md](docs/self-hosting.md) to run your own instance.

- [For Players](#for-players)
- [For Arcade Owners](#for-arcade-owners)
- [Self-Hosting Your Own Multi-Tenant Instance](#self-hosting-your-own-multi-tenant-instance)
- [Local Development](#local-development)

## How It Works

```text
Player's Phone ──HTTPS──▶ Stream Cab (https://stream.cab/<slug>)
                            │  • Single multi-tenant Cloud Run service
                            │  • Unlisted-only arcades, cabs, users & jobs in Firestore
                            │  • Shared Google OAuth client (optional BYO OAuth per arcade)
                            │  • 48-hour preview thumbnails & time-lapses in Cloudflare R2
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

- **Zero GCP setup for arcades:** Arcade owners get clean player (`https://stream.cab/<slug>`) and staff (`https://stream.cab/admin`) links without creating a Google Cloud project, provisioning servers, or configuring DNS.
- **Unlisted-only arcades:** Players open their arcade directly by slug—there is no public browse or arcade directory listing.
- **Multi-cab with granular allowlists:** Manage `allowed_emails`, `trigger_emails`, and `admin_emails` per cabinet right in the browser.
- **Live cab health dashboard:** View daemon online status, version, OBS WebSocket state, Replay Buffer state, and 48-hour replay counts in real time—plus trigger a live **Test Trigger OBS Save** check from each cab card.
- **Fast mobile previews on Cloudflare R2:** Each saved replay uploads an end-of-clip JPEG thumbnail and a ~1 MB silent 480p 30× time-lapse of the last 5 minutes to Cloudflare R2 with zero egress fees and an automatic 48-hour lifecycle delete rule.
- **Direct OBS PC → YouTube uploads:** The backend mints a short-lived upload access token per job; the Windows daemon trims any excess over 14:55 from the **beginning** (`ffmpeg -c copy`, keeping the end of the run intact and avoiding YouTube's 15-minute limit on unverified channels) and streams the clip straight to YouTube as `unlisted` without touching the original OBS file.
- **Optional BYO YouTube OAuth client:** High-volume arcades can plug in their own Google OAuth Web Client ID & Secret (encrypted at rest in Firestore) to isolate their YouTube Data API upload quota.
- **Minimal arcade PC footprint:** The Windows PC stores only a revocable `cab_token` and local OBS WebSocket password, sealed with Windows DPAPI (`CryptProtectData`). No Google OAuth client secrets or player tokens ever touch the machine.

---

## For Players

No app install or arcade PC login is required—everything runs in your phone's browser.

1. **Open your arcade's link:** Visit `https://stream.cab/<slug>` (shared by your arcade or club organizer), or enter the arcade slug at `https://stream.cab`. Your browser remembers recently visited arcades locally for quick access next time.
2. **Sign in with Google:** Tap **Sign in with Google** and approve YouTube upload access (`openid`, `email`, `profile`, and `youtube.upload`) so Stream Cab can upload videos to your own channel.
3. **Get allowlisted (if needed):** Access is controlled per cabinet so only approved players can pull footage. If you don't see your cabinet—or see an access-denied message—send your arcade organizer the **exact Google email address** you signed in with and ask them to add you to that cab's `allowed_emails` list. *(Staff who should remotely trigger replay saves can also be added to `trigger_emails`.)*
4. **Pick your cabinet & find your run:** Choose your cabinet and browse replays saved in the last 48 hours. Each clip includes an end-of-clip JPEG thumbnail (usually the results screen) and a short ~1 MB 30× time-lapse of the last 5 minutes.
5. **Upload to YouTube:** Tap **Upload to YouTube**. The arcade PC trims any excess over 14:55 from the **beginning** and uploads directly to your channel as an **unlisted** video.
6. **Edit & share:** Open **YouTube Studio** to trim further, rename, or publish when ready.

**Privacy:** Your Google credentials never live on the arcade PC—the server mints a short-lived upload token per job—and preview thumbnails/time-lapses automatically delete after 48 hours. See `/privacy` and `/terms` on your instance for full details.

---

## For Arcade Owners

A single arcade supports **multiple cabinets** out of the box, each with its own display name, `allowed_emails` / `trigger_emails` / `admin_emails` lists, revocable daemon token, and live health dashboard.

### 1. Create Your Arcade (Zero GCP Setup)

1. Open **[`https://stream.cab/admin`](https://stream.cab/admin)** and sign in with Google.
2. **Request creator approval** (first time only): send your exact Google email to the instance operator so they can approve your account as an arcade creator.
3. Click **Create Arcade**, enter your **Arcade Name** and **URL Slug**, and save.
   - Players use `https://stream.cab/<slug>`
   - Staff manage cabs and allowlists at `https://stream.cab/admin`

### 2. Add a Cabinet & Install the Windows Daemon

Repeat these steps for each cabinet's Windows OBS PC:

1. In **`https://stream.cab/admin`**, select your arcade and click **Create Cab & Generate Token**.
2. Configure the cabinet's fields (editable anytime with no restart required):
   - **Display Name:** Shown in the player cab picker
   - **`allowed_emails`:** Players who can preview time-lapses and upload replays from this cab
   - **`trigger_emails`:** Trusted staff who can remotely trigger OBS `SaveReplayBuffer`
   - **`admin_emails`:** Cab-level admins who can monitor health, edit allowlists, and rotate its token
3. Copy the one-time **Cab Daemon Token** (you can rotate it anytime).
4. On that cabinet's Windows OBS PC (with OBS WebSocket enabled and Replay Buffer configured), run this one-liner in PowerShell:

```powershell
irm https://raw.githubusercontent.com/kevinmost/stream-cab/main/scripts/install-daemon.ps1 | iex
```

The installer downloads and SHA-256-verifies `stream-cab-daemon.exe` from GitHub Releases (or pins to `$env:STREAM_CAB_VERSION` if set), installs `ffmpeg` via `winget` if missing, seals your `cab_token` and `obs_ws_password` with Windows DPAPI, and registers a silent `conhost.exe --headless` startup Scheduled Task (`StreamCab-Daemon`).

5. Back in **`https://stream.cab/admin`**, verify the cab shows green **Daemon Online**, **OBS Connected**, and **Replay Buffer Active** badges, and click **Test Trigger OBS Save** to confirm end-to-end replay saving.

### 3. Optional: BYO YouTube OAuth Client (High-Volume Arcades)

By default, every arcade shares the instance's Google OAuth client and YouTube Data API quota. If your arcade runs heavy daily traffic and wants its own isolated YouTube upload quota:

1. Create a Google Cloud project with `youtube.googleapis.com` enabled and configure an **External** OAuth consent screen with scopes `openid`, `email`, `profile`, and `https://www.googleapis.com/auth/youtube.upload`.
2. Publish the app on the **Audience** screen and create an **OAuth 2.0 Web application** client with Authorized redirect URI `https://stream.cab/auth/google/callback`.
3. Paste your Client ID and Client Secret into your arcade's optional OAuth settings in **`https://stream.cab/admin`**. They are encrypted at rest with AES-256-GCM before being stored in Firestore.

### Logs & Troubleshooting

- **Server (Cloud Run):** Structured JSON logs live in **Google Cloud Console → Cloud Run → Logs** (or **Cloud Logging → Logs Explorer**). Set `LOG_LEVEL=debug` for verbose output.
- **Windows Cab Daemon:** Rotating structured logs are written to `C:\stream-cab-daemon\data-daemon\daemon.log` (backups `daemon.log.1`–`daemon.log.3`). Tail live logs in PowerShell:
  ```powershell
  Get-Content "C:\stream-cab-daemon\data-daemon\daemon.log" -Tail 50 -Wait
  ```

---

## Self-Hosting Your Own Multi-Tenant Instance

**Most arcades do not need to self-host.** Using `https://stream.cab/admin` handles hosting, previews, and TLS for you.

To run your own multi-tenant Stream Cab instance on Cloud Run + Firestore + Cloudflare R2 (for example at `https://example.com`, or directly on `*.run.app`), **`mise` is the only tool prerequisite**—it manages pinned `go`, `node`, `pnpm`, `fnox`, `age`, `jq`, `python`, and hermetic `gcloud` (under `.gcloud/`), while secrets stay `age`-encrypted in [`fnox.toml`](fnox.toml):

```bash
mise install
mise run secrets:keygen                  # save ~/.config/fnox/stream-cab-age.txt in your password manager & GitHub secret FNOX_AGE_KEY
fnox set HUB_GCP_PROJECT_ID
fnox set HUB_ADMIN_EMAILS                # comma-separated super-admin Google emails
# Optional custom domain (omit to use *.run.app):
# fnox set HUB_BASE_URL                  # e.g. https://example.com
mise run gcloud:auth
mise run hub:bootstrap-sa                # enables APIs, ensures Firestore, creates deployer SA & keyless GitHub OIDC WIF
mise run fnox:store-cloudflare-token     # optional: auto-manage Cloudflare DNS records (DNS Only / Gray Cloud)
mise run fnox:store-r2-credentials       # Cloudflare R2 bucket + 2-day lifecycle rule + scoped API token
mise run fnox:store-gcloud-api-credentials # shared YouTube OAuth client (openid, email, profile, youtube.upload)
mise run deploy                          # builds Dockerfile, syncs Secret Manager secrets, deploys Cloud Run & checks DNS/IAM
```

See **[docs/self-hosting.md](docs/self-hosting.md)** for the full walkthrough, custom domain DNS notes, GitHub Actions auto-deploy setup (`FNOX_AGE_KEY`), Google OAuth verification checklist, and environment variable reference.

---

## Local Development

The web UI lives in `web/` (React 19, TypeScript, Vite, Tailwind CSS v4, managed with `pnpm`) and compiles into `internal/webui/dist/` (embedded by `cmd/server` via `internal/webui`).

Install dependencies once after cloning:

```bash
mise install
mise run web:install
```

Run the server locally (uses SQLite + local disk preview blobs with zero GCP setup, reading optional OAuth, super-admin, and R2 settings from `fnox`):

```bash
mise run dev
```

Or run the bare server without `fnox`:

```bash
export GOOGLE_CLIENT_ID="..."
export GOOGLE_CLIENT_SECRET="..."
export SUPER_ADMIN_EMAILS="you@gmail.com"
mise run server:dev
```

Run the Vite HMR dev server alongside the backend (proxies API calls to `http://localhost:8080`):

```bash
mise run web:dev
```

Verify static checks, tests, and static builds:

```bash
mise run lint
mise run test
mise run build
```
