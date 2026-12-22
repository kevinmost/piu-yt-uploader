# Pump It Up YouTube Uploader (`piu-yt-uploader`) — Design Doc

## Goal

Let Pump It Up players at a semi-public club/community cab export the current 15-minute OBS Replay Buffer directly to their **personal YouTube account** as an **unlisted** video from their phone—without interfering with the existing physical button or shared-channel auto-uploader.

## High-Level Architecture

```
Player's Phone (Wi-Fi or Cell)
        │ HTTPS (piu-yt.kevinmost.com)
        ▼
Cloudflare Access (club gating)
        │
        ▼
piu-yt-uploader.exe (single Go binary, embedded web UI + SQLite + Windows DPAPI vault)
   ├── Managed cloudflared child process (auto-downloaded, TUNNEL_TOKEN via env, Windows Job Object)
   │     └── Proxies piu-yt.kevinmost.com -> http://127.0.0.1:8080
   ├── Windows DPAPI Secrets Vault (data/secrets.dpapi — zero plaintext secrets on disk)
   ├── OBS WebSocket v5 client (ws://127.0.0.1:4455)
   │     └── Serialized SaveReplayBuffer -> ReplayBufferSaved (leaves original OBS file untouched)
   ├── Optional ffmpeg/ffprobe start-trimmer
   │     └── If duration > 14:55 (895s), lossless stream-copy trimming from the BEGINNING
   │         into a temp file so the end of the player's set is preserved & unverified
   │         YouTube channels never hit the 15:00 videoTooLong limit
   └── Background YouTube Resumable Uploader (worker pool)
         └── Streams directly from OBS PC -> YouTube Data API v3 (videos.insert, unlisted)
```

## Key Design Decisions

### 1. Access Control & Google OAuth
- **Hosting:** Exposed at `https://piu-yt.kevinmost.com` via **Cloudflare Tunnel**, gated by **Cloudflare Access**.
  - Because the video stays on the OBS PC and uploads straight to YouTube, Cloudflare's 100 MB request limit is never hit.
  - Note for future Google OAuth verification: if you later submit for Sensitive Scope verification (to remove the 100-lifetime-user cap and unverified-app warning), add a Cloudflare Access Bypass rule for `/` and `/privacy` (or host the privacy policy on `kevinmost.com`).
- **OAuth Scopes:** Minimal scope set: `openid email profile` (non-sensitive) + `https://www.googleapis.com/auth/youtube.upload` (the single sensitive scope needed). Uses Authorization Code Flow with PKCE (`S256`) and CSRF `state`.
- **Persistent Sessions:** Returning regulars stay signed in via an `HttpOnly`, `SameSite=Lax` (and `Secure` over HTTPS) session cookie backed by SQLite. Refresh tokens are encrypted at rest with **AES-256-GCM** using a server-side key stored in the app's data directory (or provided via config/env).

### 2. OBS Integration & Coexistence with Existing Shared Uploader
- Connects persistently to OBS's built-in **OBS WebSocket v5** server (`ws://127.0.0.1:4455`) with auto-reconnect and live Replay Buffer state tracking (`GetReplayBufferStatus` + `ReplayBufferStateChanged`).
- On-demand export only (no browsing older replays):
  - `SaveReplayBuffer` calls are serialized behind a mutex so concurrent taps don't race.
  - Waits for OBS's `ReplayBufferSaved` event (`savedReplayPath`) with a timeout, ignoring `ReplayBufferSaved` events fired when no web export is in flight (e.g., physical button presses).
  - **Original OBS file is never moved or deleted** — the app reads from OBS's saved path directly (or reads from OBS's path to produce a temp trimmed file).

### 3. Lossless Start-Trimming (`ffmpeg` / `ffprobe`)
- OBS's 15-minute replay buffer frequently lands at `15:01`–`15:05` on keyframes, which YouTube rejects (`videoTooLong`) for channels without phone verification.
- Before uploading, the worker probes the file duration with `ffprobe`:
  - If `duration <= 895s` (14:55, configurable), the original OBS file is uploaded directly.
  - If `duration > 895s`, `ffmpeg` trims **from the beginning** (preserving the ending where the player just finished their song) using fast lossless stream copy (`-ss <offset> -i <src> -c copy -avoid_negative_ts make_zero <temp>`).
  - Because keyframe-aligned `-ss` can seek slightly earlier than requested, the output is re-probed; if it is still `>= 899s`, the start offset is nudged forward once so the uploaded clip is guaranteed under 15:00.
  - Temp trimmed files live in the app's own temp folder and are cleaned up automatically after a successful upload (or via periodic cleanup).
  - If `ffmpeg`/`ffprobe` is not installed on the OBS PC, the app logs a warning and gracefully uploads the raw OBS file untouched.

### 4. YouTube Upload Pipeline
- **Defaults (zero-input UX):**
  - Title: timestamped automatically in the OBS PC's local timezone (e.g., `PIU Replay — 2026-12-21 3:15 PM`).
  - Privacy: always `unlisted`.
  - Category: `20` (Gaming).
  - Explicit API compliance fields (per Nov 2026 YouTube Data API v3 changes): `status.privacyStatus = "unlisted"`, `status.selfDeclaredMadeForKids = false`, and `paidProductPlacementDetails.hasPaidProductPlacement = false`.
- **Resumable Chunked Upload:**
  - Streams from disk in 16 MiB chunks via YouTube's resumable upload protocol (`uploadType=resumable`), keeping memory usage low even for multi-GB 1080p60 files.
  - Supports 308 resume queries and exponential backoff on transient 5xx/network failures.
  - Runs in a bounded background worker pool (default 2 concurrent uploads) so players can lock their phone immediately and back-to-back players don't block each other.
  - Parses YouTube API errors (`videoTooLong`, `quotaExceeded`, `uploadLimitExceeded`, `youtubeSignupRequired`, `invalid_grant`) into actionable UI messages.

### 5. Mobile-First Web UI
- Embedded directly into the single Go binary (`//go:embed`).
- **Signed-out view (`/`):** Clean intro + "Sign in with Google" button + `/privacy` link.
- **Signed-in view (`/`):**
  - Top bar: user avatar/name + "Sign out / Switch account".
  - Live OBS status pill (`OBS Ready · Replay Buffer Active` or clear warning if OBS is disconnected / Replay Buffer is off).
  - **One big "Export Replay" button** (zero form inputs).
  - **Your Recent Uploads:** Scoped strictly to the signed-in Google account, live-updated via Server-Sent Events (SSE):
    - Stage & live progress bar (`Saving from OBS…` → `Trimming start…` → `Uploading 48%…` → `Done`).
    - Direct **Open in YouTube Studio** (`https://studio.youtube.com/video/<id>/edit`) and **Watch** (`https://youtu.be/<id>`) links.
    - **Retry** button on failed jobs (reuses the saved OBS file on disk if still present, without re-triggering OBS).

## Data Model (SQLite, pure-Go `modernc.org/sqlite`)

- `users`: `google_sub` (PK), `email`, `name`, `picture`, `refresh_token_enc`, `access_token_enc`, `token_expiry`, `created_at`, `updated_at`
- `sessions`: `token_hash` (PK), `user_sub` (FK), `expires_at`, `created_at`
- `jobs`: `id` (PK), `user_sub` (FK), `title`, `source_path`, `status`, `status_detail`, `bytes_uploaded`, `bytes_total`, `trimmed`, `duration_sec`, `youtube_video_id`, `error_code`, `error_message`, `created_at`, `updated_at`

## Repo Layout

```
piu-yt-uploader/
├── cmd/piu-yt-uploader/main.go   # Entrypoint, wiring, graceful shutdown
├── internal/
│   ├── config/                   # Env + JSON config loading & validation
│   ├── crypto/                   # AES-256-GCM token encryption & key management
│   ├── store/                    # Pure-Go SQLite persistence (users, sessions, jobs)
│   ├── auth/                     # Google OAuth2 (PKCE, state, refresh, userinfo)
│   ├── obs/                      # OBS WebSocket v5 client (status + serialized save)
│   ├── media/                    # ffprobe duration check & lossless start-trimmer
│   ├── youtube/                  # YouTube Data API v3 resumable chunked uploader
│   ├── jobs/                     # Background upload worker pool + SSE event broker
│   └── web/                      # HTTP handlers + //go:embed mobile-first UI
├── config.example.json
├── DESIGN.md
└── README.md                     # Windows setup, OBS, Google OAuth, Cloudflare Tunnel/Access
```
