# Stream Cab

A privacy-first, multi-tenant arcade DVR and clip uploader for rhythm-game and arcade communities. Arcade PCs record continuously to local `.mkv` chunks, players scrub a 6-hour timeline of 5-second sprite sheets from their phone, extract any range into a private 24-hour MP4 clip, and optionally send it straight to their personal YouTube channel as an unlisted video—with **zero Google PII** collected (`openid` only; no email, name, or profile photo requested) and zero OAuth secrets on the arcade PC.

See [DESIGN.md](DESIGN.md) for architecture details and [docs/self-hosting.md](docs/self-hosting.md) to run your own instance.

- [See It In Action](#see-it-in-action)
- [How It Works](#how-it-works)
- [For Players](#for-players)
- [For Arcade Operators](#for-arcade-operators)
- [Self-Hosting Your Own Instance](#self-hosting-your-own-instance)
- [Local Development](#local-development)

## See It In Action

### 1. Scrub the 6-Hour DVR Timeline & Extract a Clip
Zoom into the mirrored audio waveform and thumbnail filmstrip, scrub with crisp 720p previews, tighten your Start/End range, and extract a lossless private MP4 clip directly from the cabinet PC.

![DVR timeline scrubbing and clip extraction](docs/demos/dvr-scrub-extract.webp)

### 2. Preview, Upload to YouTube (Unlisted) & Archive
Play extracted clips in the built-in player, send them straight to your YouTube channel as unlisted videos with live upload progress, and archive finished uploads out of your active list.

![Clip playback, YouTube upload, and archiving](docs/demos/clip-upload-archive.webp)

### 3. Zero-PII Join Request & Admin Approval
Players sign in with Google (`openid` only — no email or profile info), choose a display name, and request cab access. Arcade admins approve them in one click from `/admin/<slug>`.

![Zero-PII player join request and admin approval](docs/demos/join-and-approve.webp)

<sub>Demos are generated automatically against the real server and UI via <code>python3 scripts/record-demos/record.py</code>.</sub>

## How It Works

```text
Player's Phone ──HTTPS──▶ Stream Cab Cloud Run (https://stream.cab/a/<slug>)
                            │  • openid + optional youtube.upload (zero Google PII)
                            │  • Firestore: opaque sub, invites, memberships,
                            │    timelines, clips & upload jobs
                            │  • Cloudflare R2 (24h auto-expire): packed 720p
                            │    preview frames, filmstrips & private MP4 clips
                            ▲
                            │ outbound HTTPS only (adaptive polling + persistent tunnel; no port forwarding)
                            │
Windows OBS PC (stream-cab-daemon.exe)
   ├─ Windows DPAPI vault: cab_token + obs_ws_password (no OAuth secrets on disk)
   ├─ Continuous .mkv recording + automatic file splitting + 6h SSD retention
   ├─ Single-pass 720p preview frames + 240×136 filmstrip pack uploaded to R2
   ├─ Lossless multi-chunk ffmpeg concat for requested Start/End clip ranges
   └─ Multipart R2 clip upload + optional direct resumable YouTube upload
```

## Features

- **Zero Google PII:** Sign-in requests `openid` only (not `email` or `profile`). Accounts are keyed by opaque Google `sub` identifiers, and players pick a display name per arcade.
- **Continuous 6-hour DVR timeline:** Scrub across auto-split `.mkv` chunks using a zoomable dual-lane editor with a mirrored **audio waveform** (spotting song intros and gaps at a glance), an inline **thumbnail filmstrip**, and on-demand **720p preview frames**. Tap **Flush Live Now** to split and index a set that just ended.
- **Private 24-hour MP4 clips:** Drag Start/End handles (or tap **Last 2m / 5m / 15m / 30m** presets) to extract a lossless MP4 clip stored privately in Cloudflare R2 with automatic 24-hour expiration.
- **No length cap:** Extract and download clips of any length inside your cab's retention window; the UI shows an amber warning above `14:55` because unverified YouTube accounts cap uploads at 15 minutes.
- **Optional direct YouTube upload:** Connect `youtube.upload` per arcade only when you want to send a clip directly to your channel as `unlisted`. Raw video streams directly from the arcade PC to YouTube using a short-lived upload token minted per job.
- **One-time invite codes & admin approvals:** Operators create arcades and invite co-admins with single-use invite codes, and approve players by self-chosen display name.
- **Minimal arcade PC footprint:** Only a revocable `cab_token` and local OBS WebSocket password live on the Windows PC, encrypted with Windows DPAPI (`CryptProtectData`).

---

## For Players

No app install or arcade PC login is required—everything runs in your phone's browser.

1. **Open your arcade's link:** Visit `https://stream.cab/a/<slug>` (or `https://stream.cab/arcade/<slug>`), shared by your arcade or club organizer, or enter the slug at `https://stream.cab`. Your browser remembers recently visited arcades locally for quick access next time.
2. **Sign in with Google:** Tap **Sign in with Google**. Stream Cab requests `openid` **only**—zero email address, display name, or profile photo is shared with Stream Cab or your arcade.
3. **Select a cabinet & request access:** Pick the cabinet you are playing on and enter a **display name** (what the arcade admin will recognize).
4. **Wait for arcade admin approval:** An arcade admin approves your display name once for that cabinet (Arcade Admins automatically have full access to every cab).
5. **Scrub the timeline:** Browse the **6-hour** timeline with **5-second** 720p previews and audio waveforms. If your set just finished and hasn't rolled over yet, tap **Flush Live Now** to split the live `.mkv` chunk and index it right away.
6. **Extract a private MP4 clip:** Drag the **Start** and **End** handles (or tap the **Last 2m**, **Last 5m**, **Last 15m**, or **Last 30m** presets) and extract your clip. There is **no length cap**—clips longer than **14:55** show an amber warning in case your YouTube account isn't verified for uploads over 15 minutes.
7. **Preview, download, or upload to YouTube:** Preview and download your private MP4 from R2 (automatically deleted after 24 hours). Optionally connect **`youtube.upload`** to send the clip straight from the arcade PC to your personal YouTube channel as an **unlisted** video.

**Privacy:** Your Google email, name, and profile picture are never requested or stored. YouTube upload tokens are encrypted at rest and never touch the arcade PC. Both preview packs and private extracted MP4 clips expire automatically after 24 hours. See `/privacy` and `/terms` on your instance for full details.

---

## For Arcade Operators

A single arcade supports **multiple cabinets**, each with its own display name, per-cab member approvals, revocable daemon token, and live health dashboard.

### 1. Create Your Arcade & Invite Co-Admins

1. Open **[`https://stream.cab/admin`](https://stream.cab/admin)** and sign in with Google (`openid` only).
2. Redeem a **one-time invite code** from the instance operator to create your arcade (name, slug, timezone, and clip title prefix).
   - Players visit `https://stream.cab/a/<slug>` (or `/arcade/<slug>`)
   - Operators manage cabs, members, and invites at `https://stream.cab/admin`
3. Optionally generate one-time **Co-Admin invite codes** inside your arcade settings to grant trusted staff admin access without collecting email addresses.

### 2. Create a Cabinet & Install the Windows Daemon (Auto-Configures OBS)

Repeat these steps for each cabinet:

1. In **`https://stream.cab/admin`**, create a cabinet.
2. Copy the one-time **Cab Daemon Token** (you can rotate it anytime).
3. On that cabinet's Windows OBS PC, run the installer one-liner in PowerShell:

```powershell
irm https://raw.githubusercontent.com/kevinmost/stream-cab/main/scripts/install-daemon.ps1 | iex
```

The installer downloads and SHA-256-verifies `stream-cab-daemon.exe` from GitHub Releases (or pins to `$env:STREAM_CAB_VERSION` if set), installs `ffmpeg` via `winget` if missing, runs the interactive DPAPI setup wizard (sealing `cab_token` and `obs_ws_password`), and registers a silent `conhost.exe --headless` startup Scheduled Task (`StreamCab-Daemon`).

During setup, the daemon automatically:
- **Detects or enables OBS WebSocket** by reading/updating OBS's `plugin_config/obs-websocket/config.json` (generating and sealing a password if needed — no copy-pasting required).
- **Inspects and configures your active OBS profile** over WebSocket v5: sets Output Mode to `Advanced`, Recording Format to `Matroska Video (.mkv)` (avoiding Hybrid MP4's time-splitting bug), Recording Type to `Standard`, and enables **Automatic File Splitting** by time (default `5` min). If migrating from Simple mode, it preserves your existing recording folder and selects `(Use stream encoder)` for zero extra encoding overhead.

> **Existing cabs / profile switches:** Run `C:\stream-cab-daemon\stream-cab-daemon.exe configure-obs` anytime to inspect or re-apply recommended OBS DVR settings. The daemon also monitors your active OBS profile for drift and surfaces an amber **OBS Config Warning** on `/admin/<slug>` if settings change.

<details>
<summary>Manual OBS setup reference</summary>

1. Open **Tools → WebSocket Server Settings** and enable the OBS WebSocket v5 server (default `ws://127.0.0.1:4455`).
2. Open **Settings → Output**:
   - **Output Mode:** `Advanced` → **Recording** tab
   - **Recording Format:** `Matroska Video (.mkv)` (do **not** use Hybrid MP4)
   - **Video Encoder:** `(Use stream encoder)` if already streaming
   - **Automatic File Splitting:** Enable splitting by time (e.g., every 5 minutes)

</details>

**Daemon defaults:**
- **Local SSD retention:** `6` hours (configurable; older chunks are pruned safely)
- **DVR chunk split interval:** `5` minutes (configurable)
- **Auto-start recording:** `ON` (starts OBS recording automatically if stopped when OBS connects)
- **Auto-updates:** Locked to match the Stream Cab server's exact GitHub release tag

4. Back in **`https://stream.cab/admin`**, confirm the cabinet reports healthy daemon connectivity, active OBS recording, and split support.

### 4. Approve Players by Display Name

When players submit a join request from `https://stream.cab/a/<slug>`, they appear in the cabinet's **Approved Cab Members** / **Pending Join Requests** list under their chosen **display name** (no email addresses are ever collected). Approve regulars, block bad actors, or promote trusted organizers to **Arcade Admin** in one click (giving them full access to every cab in the arcade automatically).

### Logs & Troubleshooting

- **Server (Cloud Run):** Structured JSON logs live in **Google Cloud Console → Cloud Run → Logs** (or **Cloud Logging → Logs Explorer**). Set `LOG_LEVEL=debug` for verbose output.
- **Windows Cab Daemon:** Rotating structured logs are written to `C:\stream-cab-daemon\data-daemon\daemon.log` (backups `daemon.log.1`–`daemon.log.3`). Tail live logs in PowerShell:
  ```powershell
  Get-Content "C:\stream-cab-daemon\data-daemon\daemon.log" -Tail 50 -Wait
  ```

---

## Self-Hosting Your Own Instance

To deploy your own multi-tenant Stream Cab instance on Cloud Run + Firestore + Cloudflare R2, **`mise` is the only local tool prerequisite**—it manages pinned `go`, `node`, `pnpm`, `fnox`, `age`, `jq`, `python`, and hermetic `gcloud` (under `.gcloud/`), while secrets stay `age`-encrypted in [`fnox.toml`](fnox.toml):

```bash
mise install
mise run secrets:keygen                   # save ~/.config/fnox/stream-cab-age.txt in your password manager & GitHub secret FNOX_AGE_KEY
fnox set HUB_GCP_PROJECT_ID
# Optional custom domain (omit to use *.run.app):
# fnox set HUB_BASE_URL                   # e.g. https://example.com
# fnox set HUB_CONTACT_EMAIL              # optional contact email for /privacy and /terms
mise run gcloud:auth
mise run hub:bootstrap-sa                 # enables APIs, ensures Firestore, creates deployer SA & keyless GitHub OIDC WIF
mise run fnox:store-cloudflare-token      # optional: auto-manage Cloudflare DNS records (DNS Only / Gray Cloud)
mise run fnox:store-r2-credentials        # Cloudflare R2 bucket + 1-day (24h) lifecycle rule + scoped API token
mise run fnox:store-gcloud-api-credentials # Google OAuth client (openid + youtube.upload ONLY)
mise run deploy                           # builds Dockerfile, syncs Secret Manager secrets, deploys Cloud Run

# First-time super-admin bootstrap (zero PII):
# Run `mise run hub:bootstrap-code` to print the one-time SA-XXXX-XXXX bootstrap invite code,
# visit <BASE_URL>/super-admin, sign in with Google, and claim Super-Admin access.
# From /super-admin you can create/manage arcades, mint AR-XXXX-XXXX arcade creation codes,
# and mint SA-XXXX-XXXX super-admin invite codes. Arcade owners mint CO-XXXX-XXXX co-admin codes
# inside their arcade's Admin Console (redeemed at <BASE_URL>/admin).
```

See **[docs/self-hosting.md](docs/self-hosting.md)** for the full walkthrough, custom domain DNS setup, GitHub Actions auto-deploy (`FNOX_AGE_KEY`), Google OAuth verification checklist, and environment variable reference.

---

## Local Development

The web UI lives in `web/` (React 19, TypeScript, Vite, Tailwind CSS v4, managed with `pnpm`) and compiles into `internal/webui/dist/` (embedded by `cmd/server` via `internal/webui`).

Install dependencies once after cloning:

```bash
mise install
mise run web:install
```

Run the server locally (SQLite + local disk blobs, reading optional OAuth and R2 settings from `fnox`):

```bash
mise run dev
```

Or run the bare server without `fnox`:

```bash
export GOOGLE_CLIENT_ID="..."
export GOOGLE_CLIENT_SECRET="..."
mise run server:dev
```

Run the Vite HMR dev server alongside the backend:

```bash
mise run web:dev
```

Verify checks, tests, and static builds:

```bash
mise run lint
mise run test
mise run build
```
