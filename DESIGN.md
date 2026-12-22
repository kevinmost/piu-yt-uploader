# Pump It Up YouTube Uploader (`piu-yt-uploader`) — Design Doc

## Goal

Let allowlisted Pump It Up club regulars preview recent 15-minute OBS replays (via an end-of-clip thumbnail + 10-second 30× time-lapse of the last 5 minutes) and upload their chosen clip directly to their **personal YouTube account** as an **unlisted** video—with **zero Cloudflare dependency**, **zero custom domain requirement**, **single Google OAuth login**, **multi-cab allowlist management in GCP Firestore**, and **zero Google OAuth secrets on the arcade PC**.

## Architecture: GCP Control Plane + Outbound Windows Cab Agent

```text
Player's Phone ──HTTPS──▶ GCP Cloud Run (cmd/server, free *.run.app HTTPS URL)
                            │  • Single Google OAuth login (PKCE + minimal youtube.upload scope)
                            │  • Multi-cab configs & separate allowlists in Firestore:
                            │      - allowed_emails (view & upload saved replays)
                            │      - trigger_emails (remotely trigger OBS SaveReplayBuffer)
                            │      - admin_emails   (manage allowlists & rotate cab tokens)
                            │  • Holds ALL OAuth secrets & encrypted player refresh tokens (AES-256-GCM)
                            │  • Scales to zero when idle
                            ▼
                        Firestore + Cloud Storage (2-day auto-expiry lifecycle on preview bucket)
                            ▲
                            │ Outbound HTTPS only (adaptive 15s idle / 2s active heartbeat)
                            │ Authenticated with one revocable per-cab Bearer token
                            │
Windows OBS PC (cmd/agent -> piu-yt-agent.exe)
   ├── Windows DPAPI Vault (data-agent/agent-secrets.dpapi: cab_token + obs_ws_password ONLY)
   ├── OBS WebSocket v5 client (ws://127.0.0.1:4455)
   │     ├── Auto-detects GetRecordDirectory & watches physical-button ReplayBufferSaved
   │     └── Executes serialized SaveReplayBuffer ONLY on authorized server commands
   ├── FFmpeg local processor
   │     ├── End-of-clip JPEG thumbnail (~15s from end, ~30 KB)
   │     ├── 5-minute -> 10-second 30x silent 480p time-lapse MP4 (~0.5–1.5 MB)
   │     └── Lossless start-trim to 14:55 (-ss before -i -c copy) so ending stays intact &
   │         unverified YouTube channels never hit the 15:00 videoTooLong limit
   └── Direct YouTube Resumable Uploader (16 MiB chunks, 308 resume, 5xx backoff)
         └── Streams 2 GB video DIRECTLY OBS PC -> YouTube using a 1-hour access token per job
```

## Key Design Decisions

1. **Zero Cloudflare & Zero Custom Domain:** Cloud Run provides a free `https://<service>.run.app` HTTPS URL accepted by Google OAuth out of the box (custom domains remain optional).
2. **Single Authentication & Multi-Cab Allowlists:** Players sign in once with Google. Each cab document in Firestore (`cabs/{cabId}`) holds plain readable arrays (`allowed_emails`, `trigger_emails`, `admin_emails`) editable both in **GCP Firestore Console** and the in-app **Admin** tab.
3. **No OAuth Secrets on Club PCs:** `GOOGLE_CLIENT_ID`, `GOOGLE_CLIENT_SECRET`, and every player's encrypted `refresh_token` stay exclusively in GCP Secret Manager + Firestore. The Windows Cab Agent only holds a single revocable `cab_token` (+ local OBS password), sealed with Windows DPAPI (`CryptProtectData`). When a player uploads, Cloud Run mints a 1-hour `access_token` for that single job.
4. **Zero Multi-GB Traffic Through GCP:** Only ~30 KB thumbnails and ~1 MB 5-minute time-lapses go to GCS (auto-deleted after 2 days). Full 1–3 GB replay uploads stream directly from the Windows OBS PC to YouTube's resumable upload endpoint.
5. **Zero Custom Firestore Composite Indexes & Free-Tier Friendly:** Pending jobs/commands use a single indexed `cab_status_key` (`"<cabId>:<status>"`) field so queries work out of the box on a fresh Firestore DB. Adaptive polling (`15s` idle / `2s` while a user is viewing or uploading) keeps Cloud Run and Firestore well within free tiers.
6. **Hermetic Local Dev & Testing:** `internal/cloudstore` implements both `Firestore + GCS` (production) and `SQLite + Disk` (local dev & race-enabled integration tests).

## Repo Layout

```text
piu-yt-uploader/
├── cmd/
│   ├── server/           # GCP Cloud Run server (Firestore+GCS or SQLite+disk)
│   ├── installer/        # Stateless hosted web installer (cmd/installer)
│   └── agent/            # Outbound Windows Cab Agent (piu-yt-agent.exe)
├── internal/
│   ├── cloudstore/       # Firestore + GCS and SQLite + Disk multi-cab stores
│   ├── cloudserver/      # Multi-cab HTTP/OAuth/Admin/Agent API + embedded mobile UI
│   ├── cloudrunupdate/   # Cloud Run self-updater (GHCR tag-locked revisions)
│   ├── installer/        # Web installer OAuth, GCP REST API provisioning & SSE UI
│   ├── agent/            # Outbound agent sync, command runner, and direct YT upload worker
│   ├── auth/             # Google OAuth2 (PKCE, state, token refresh)
│   ├── crypto/           # AES-256-GCM encryption & token hashing
│   ├── logging/          # Structured JSON Cloud Logging & rolling file logs
│   ├── media/            # Replay scanner, end-of-clip thumb, 5-min time-lapse, 14:55 start-trimmer
│   ├── obs/              # OBS WebSocket v5 client (discovery + gated SaveReplayBuffer)
│   ├── secrets/          # Windows DPAPI vault (zero plaintext secrets on disk)
│   ├── updater/          # SHA-256 verified GitHub Releases tag-pinned updater
│   └── youtube/          # YouTube Data API v3 resumable chunked uploader
├── Dockerfile            # Minimal distroless Cloud Run container for cmd/server
├── Dockerfile.installer  # Minimal distroless Cloud Run container for cmd/installer
├── deploy/
│   ├── deploy-installer.sh # Deploy hosted web installer (mise + fnox + age)
│   └── gcp-deploy.sh       # One-command local GCP provisioning + Cloud Run deploy script
├── scripts/install-agent.ps1 # One-liner Windows Cab Agent installer (headless Task Scheduler)
└── .github/workflows/    # CI + multi-binary GitHub Releases + installer deploy
```
