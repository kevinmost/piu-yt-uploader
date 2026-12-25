# Stream Cab — Design Doc

## Goal

Give any arcade or rhythm-game community clean player and operator URLs (`/<slug>` and `/admin`) for scrubbing a continuous 6-hour OBS DVR timeline, extracting private 24-hour MP4 clips of any length, and optionally uploading chosen clips directly to players' **personal YouTube accounts** as **unlisted** videos—with **zero Google PII** collected (`openid` only), **zero OAuth secrets on arcade PCs**, and **zero inbound ports** on arcade networks.

## Architecture

```text
Player's Phone ──HTTPS──▶ Stream Cab Cloud Run (cmd/server)
                            │  • First-party session cookies (HttpOnly, SameSite=Lax)
                            │  • Google OAuth: openid (sign-in) + optional youtube.upload
                            │    (zero email/name/profile requested or stored)
                            │  • Serves embedded React web UI (internal/webui)
                            │  • Firestore (or SQLite locally):
                            │      - invite_codes (arcade_create, arcade_coadmin)
                            │      - arcades, users (opaque sub + encrypted YT refresh token)
                            │      - cabs, cabs/{id}/members (display_name, status, role)
                            │      - cab_timelines (chunk metadata + sprite grid params)
                            │      - clips, jobs, commands
                            │  • Cloudflare R2 (24h lifecycle expire-media-24h):
                            │      - 5-second JPEG timeline sprite sheets
                            │      - private extracted MP4 clips (multipart upload, presigned GET)
                            ▲
                            │ Outbound HTTPS only (adaptive 15s idle / 2s active heartbeat
                            │   + one persistent WebSocket tunnel for server file requests)
                            │ Authenticated with one revocable per-cab Bearer token
                            │
Windows OBS PC (cmd/daemon -> stream-cab-daemon.exe)
   ├── Windows DPAPI Vault (data-daemon/daemon-secrets.dpapi: cab_token + obs_ws_password ONLY)
   ├── OBS WebSocket v5 client (ws://127.0.0.1:4455)
   │     ├── Auto-detects GetRecordDirectory & GetRecordStatus (optional auto-start recording)
   │     ├── Watches RecordFileChanged / RecordStateChanged for closed .mkv chunks
   │     └── Serialized SplitRecordFile on authorized Flush Live Now commands
   ├── Media & DVR Manager (internal/media)
   │     ├── Tracks local .mkv chunks & safely prunes past retention (default 6h)
   │     ├── Fast -skip_frame nokey 5-second JPEG sprite sheets (240×135 tiles, 10 cols, ≤180 frames)
   │     └── Lossless multi-chunk ffmpeg concat (-c copy, AAC fallback) -> MP4 (+faststart)
   └── Uploaders
         ├── S3-compatible multipart R2 uploader (5s sprite sheets & private extracted MP4 clips)
         └── Direct YouTube Resumable Uploader (16 MiB chunks, 308 resume, 5xx backoff)
```

## Key Design Decisions

1. **Single Multi-Tenant Service:**
   - One Cloud Run service (`cmd/server`) serves every arcade on a single origin with first-party cookies (`HttpOnly; SameSite=Lax; Path=/`, `Secure` over HTTPS).
   - Arcades are unlisted by slug (`^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$`, reserving app route names) with no public browse or list-all endpoint.
   - All player, member, admin, and daemon routes strictly verify `arcade_slug` ownership to prevent cross-tenant access or key injection.

2. **Zero Google PII (`openid` Only):**
   - Sign-in requests only `openid`, keying accounts by Google's opaque `sub` identifier. `email` and `profile` are never requested or stored.
   - Super-admins are stored in the database (`platform_config/singleton` in Firestore, `super_admins` table in SQLite). On startup with zero super-admins, the server logs a one-time `super_admin` bootstrap invite code (`SC-XXXX-XXXX`) redeemed via the same `/admin` invite flow used for inviting additional super-admins.
   - Players choose a per-cab `display_name` when requesting access; cab admins approve/block/promote members by display name without seeing any Google account data.
   - `https://www.googleapis.com/auth/youtube.upload` is requested incrementally only when a user opts to send a clip directly to YouTube.

3. **Invite Codes & Admin Approvals:**
   - One-time `invite_codes` support `super_admin` (bootstrap or minted by existing super-admins), `arcade_create` (minted by super-admins), and `arcade_coadmin` (minted by arcade owners/admins).
   - Redemption runs inside a transaction (`RunTransaction` in Firestore, SQL transaction in SQLite) to prevent double-redemption races; removing the last remaining super-admin is rejected.

4. **Continuous OBS `.mkv` DVR & Safe Pruning:**
   - OBS records continuously to Matroska Video (`.mkv`) with Automatic File Splitting enabled (avoiding known time-split issues in Hybrid MP4) and `(Use stream encoder)` when streaming for zero extra encoding overhead.
   - `DVRManager` indexes closed chunks (skipping the active recording file), computes deterministic IDs, and caches probed durations.
   - Retention pruning defaults to **6 hours** (configurable per daemon), never deletes the currently recording chunk or files modified within the last 2 minutes, and only deletes tracked files when sharing a non-dedicated directory.
   - Authorized **Flush Live Now** commands trigger OBS `SplitRecordFile` so a just-finished set closes and appears on the timeline immediately.

5. **5-Second Sprite Sheets & Lossless Multi-Chunk Extraction:**
   - Each closed chunk produces one JPEG sprite sheet (`240×135` tiles, `10` columns, `5s` interval, capped at `180` frames per chunk) via `ffmpeg -skip_frame nokey` (falling back once without `-skip_frame nokey` if needed).
   - Players scrub the continuous timeline, drag Start/End handles (or tap **Last 2m / 5m / 15m / 30m** presets), and queue an extraction job with no server-enforced length cap (an amber warning appears above `14:55` because unverified YouTube accounts cap uploads at 15 minutes).
   - The daemon selects overlapping chunks, writes a concat list, remuxes losslessly (`-c copy -avoid_negative_ts make_zero -movflags +faststart`, falling back once to AAC audio re-encode), and uploads the private MP4 via S3 multipart presigned URLs to Cloudflare R2.

6. **Cloudflare R2 (24h Auto-Expiry) & Direct YouTube Uploads:**
   - Cloudflare R2 stores both sprite sheets and private extracted MP4 clips with zero egress fees and a **1-day (24-hour)** object lifecycle rule (`expire-media-24h`).
   - All R2 operations use pure-stdlib AWS SigV4 signing (`internal/cloudstore/r2.go`), including `PresignGetWithDisposition`, `CreateMultipartUpload`, `PresignUploadPart`, `CompleteMultipartUpload`, and `AbortMultipartUpload`.
   - Clip delivery and uploads do not send raw video through Cloud Run: extraction uploads go directly daemon → R2, and optional YouTube uploads stream directly daemon → YouTube resumable API using a short-lived access token minted per job.
   - Locally (or when R2 is unconfigured), `cmd/server` falls back to `DiskBlobStore` under `DATA_DIR/blobs`.

7. **Zero Custom Firestore Composite Indexes:**
   - Pending `clips`, `jobs`, and `commands` use a single indexed `cab_status_key` field (`"<cabId>:<status>"`) so queries work out of the box on a fresh Firestore database.
   - Cab memberships live in `cabs/{cabId}/members/{userSub}`; per-user lookups iterate the arcade's cabs instead of requiring a collection-group index.
   - Adaptive daemon polling (`15s` idle / `2s` active) minimizes Cloud Run and Firestore usage.

8. **Security Boundaries & Key Management:**
   - `GOOGLE_CLIENT_ID`, `GOOGLE_CLIENT_SECRET`, `ENCRYPTION_KEY_HEX` (AES-256-GCM), and R2 credentials live exclusively in Secret Manager / server environment.
   - Refresh tokens are encrypted with AES-256-GCM before storage in Firestore/SQLite.
   - The Windows daemon vault (`daemon-secrets.dpapi`) holds only `cab_token` and `obs_ws_password`, sealed with Windows DPAPI (`CryptProtectData`).
   - Automated daemon updates verify SHA-256 checksums against GitHub Releases and pin to the server's exact release tag.

9. **Embedded Web UI & Hermetic Ops:**
   - All browser views (`index`, `users`, `adminHome`, `privacy`, `terms`) live in `web/` (React 19, TypeScript, Vite, Tailwind CSS v4, `pnpm`) and compile into `internal/webui/dist/`, embedded directly into `cmd/server`.
   - Deployment uses only `mise` (pinned toolchain + hermetic `.gcloud/`) and `fnox` (`age`-encrypted config in `fnox.toml`). CI/CD deploys to Cloud Run via GitHub Actions OIDC Workload Identity Federation (`FNOX_AGE_KEY`).

10. **Cab Tunnel (`internal/tunnel`):**
    - The daemon dials `GET /daemon/v1/tunnel` as a WebSocket with its `cab_token` and reconnects with jittered backoff (1s to 60s). HTTP/2 runs over it with roles reversed: the daemon serves, the server requests. This provides multiplexing, flow control, cancellation, and keepalive pings in pure Go.
    - The server can only read files, by flat name, from the DVR (video files only), clips, and sprites directories. Byte ranges are supported and files are streamed, never buffered whole.
    - `Server.OpenCabFile` is the internal entry point; no player or admin route exposes it yet.
    - Rotating a token or deleting a cab drops its tunnel. Tokens are also re-checked every 60s to catch revocations made on another instance.
    - Each cab has a `tunnel_enabled` switch, off by default, that only super-admins can change because open tunnels add hosting cost. The heartbeat response carries it and the daemon starts or stops dialing to match; the server also refuses and drops tunnels for cabs that are switched off. Admin saves write only the submitted fields, so a slow or stale save cannot undo a switch change or restore a rotated token.
    - Apart from that switch, the tunnel is independent of the heartbeat, which still carries status and pending work.
    - A tunnel is registered only on the instance that accepted it, and Cloud Run ends it at the service's request timeout, after which the daemon reconnects.

## Repo Layout

```text
stream-cab/
├── cmd/
│   ├── server/             # Multi-tenant Cloud Run server (Firestore+R2 or SQLite+disk)
│   └── daemon/             # Outbound Windows Cab Daemon (stream-cab-daemon.exe)
├── web/                    # React 19 + TypeScript + Vite + Tailwind CSS v4 web UI (pnpm)
├── internal/
│   ├── webui/              # go:embed wrapper for Vite output in internal/webui/dist/
│   ├── cloudstore/         # Firestore + SQLite stores, DiskBlobStore, SigV4 R2 multipart store
│   ├── cloudserver/        # HTTP, openid/youtube OAuth, invites, members, timeline, clips, daemon API
│   ├── daemon/             # Outbound daemon sync, DVR indexing, clip extraction, R2 & YT workers
│   ├── auth/               # Google OAuth2 (PKCE, state, openid + youtube.upload, token refresh)
│   ├── crypto/             # AES-256-GCM encryption & token hashing
│   ├── logging/            # Structured Cloud Logging JSON & rolling file logger
│   ├── media/              # DVR chunk manager, retention pruning, 5s sprite sheets, concat extractor
│   ├── obs/                # OBS WebSocket v5 client (GetRecordStatus, StartRecord, SplitRecordFile)
│   ├── secrets/            # Windows DPAPI vault
│   ├── tunnel/             # Persistent outbound cab connection: server-initiated file & byte-range reads
│   ├── updater/            # SHA-256 verified GitHub Releases tag-pinned updater
│   └── youtube/            # YouTube Data API v3 resumable chunked uploader
├── Dockerfile              # Multi-stage Vite + distroless Cloud Run container for cmd/server
├── mise.toml               # Hermetic toolchain & task runner
├── fnox.toml               # age-encrypted deployment configuration & secrets
├── deploy/
│   ├── bootstrap-hub-sa.sh # Enable APIs, ensure Firestore, create deployer SA & GitHub OIDC WIF
│   ├── store-cloudflare-token.sh # Guided Cloudflare Zone:DNS:Edit token setup
│   ├── store-r2-credentials.sh   # Guided Cloudflare R2 bucket (1-day lifecycle) & token setup
│   ├── store-hub-oauth.sh  # Guided Google OAuth setup (openid + youtube.upload only)
│   └── deploy-hub.sh       # Build Dockerfile, sync secrets, deploy Cloud Run & DNS/IAM checks
├── docs/
│   └── self-hosting.md     # Self-hosting guide (fnox, R2 24h lifecycle, OAuth, WIF, env vars)
├── scripts/
│   └── install-daemon.ps1  # One-liner Windows Cab Daemon installer (headless Task Scheduler)
└── .github/workflows/      # CI, multi-binary releases, and automated Cloud Run deploy
```
