# Stream Cab — Design Doc

## Goal

Give any arcade or rhythm-game community clean, memorable player and admin URLs (`<BASE_URL>/<slug>` and `<BASE_URL>/admin/<slug>`) for previewing recent OBS replays (end-of-clip thumbnail + 10-second 30× time-lapse of the last 5 minutes) and uploading chosen runs directly to players' **personal YouTube accounts** as **unlisted** videos—while keeping **every arcade's backend, data, OAuth secrets, and YouTube quota completely isolated in its own Google Cloud project**, and keeping **zero Google OAuth secrets on arcade PCs**.

## Architecture: Federated Hub + Per-Arcade Cloud Run + Outbound Windows Cab Daemon

```text
Player's Phone ──HTTPS──▶ Stream Cab Hub (cmd/hub, e.g. example.com or *.run.app)
                            │  • Unlisted-only slug directory in host Firestore (arcades/{slug})
                            │  • NO public browse/list endpoint (single-slug lookup only)
                            │  • Serves embedded web UI (internal/webui) with <meta name="stream-cab-hub">
                            │  • Sets per-arcade CSP (connect-src, img-src, media-src) to api_url origin
                            │  • /admin/deploy wizard (ONLY route requesting cloud-platform scope;
                            │    HttpOnly cookie scoped to Path=/admin/deploy) provisions each
                            │    arcade's own Cloud Run service, Firestore DB, GCS bucket & secrets
                            ▼ (cross-origin HTTPS + Bearer token + HMAC-signed media URLs)
Arcade Cloud Run Backend (cmd/server, free *.run.app URL in arcade's own GCP project)
                            │  • Isolated per-arcade YouTube Data API quota & Secret Manager credentials
                            │  • Cross-origin OAuth (no 3rd-party cookies): #auth_code → POST /api/auth/exchange
                            │  • Multi-cab configs & separate allowlists in Firestore:
                            │      - allowed_emails (view & upload saved replays)
                            │      - trigger_emails (remotely trigger OBS SaveReplayBuffer)
                            │      - admin_emails   (manage allowlists, inspect health & rotate tokens)
                            │  • Holds ALL arcade OAuth secrets & encrypted player refresh tokens (AES-256-GCM)
                            │  • Scales to zero when idle
                            ▼
                        Firestore + Cloud Storage (2-day auto-expiry lifecycle on preview bucket)
                            ▲
                            │ Outbound HTTPS only (adaptive 15s idle / 2s active heartbeat)
                            │ Authenticated with one revocable per-cab Bearer token
                            │
Windows OBS PC (cmd/daemon -> stream-cab-daemon.exe)
   ├── Windows DPAPI Vault (data-daemon/daemon-secrets.dpapi: cab_token + obs_ws_password ONLY)
   ├── OBS WebSocket v5 client (ws://127.0.0.1:4455)
   │     ├── Auto-detects GetRecordDirectory & watches physical-button ReplayBufferSaved
   │     └── Executes serialized SaveReplayBuffer ONLY on authorized server commands
   ├── FFmpeg local processor
   │     ├── End-of-clip JPEG thumbnail (~15s from end, ~30 KB)
   │     ├── 5-minute -> 10-second 30x silent 480p time-lapse MP4 (~0.5–1.5 MB)
   │     └── Lossless start-trim to 14:55 (-ss before -i -c copy) so ending stays intact &
   │         unverified YouTube channels never hit the 15:00 videoTooLong limit
   └── Direct YouTube Resumable Uploader (16 MiB chunks, 308 resume, 5xx backoff)
         └── Streams multi-GB video DIRECTLY OBS PC -> YouTube using a 1-hour access token per job
```

## Key Design Decisions

1. **Federated Hub + Per-Arcade Cloud Run:**
   - Each arcade owns its own GCP project, `*.run.app` Cloud Run service, Firestore database, GCS bucket, OAuth Web Client, and YouTube Data API quota. A busy arcade can never exhaust another arcade's quota or access another arcade's data.
   - Arcade owners never have to configure custom domains for their backend; the Hub routes `<BASE_URL>/<slug>` (player mode) and `<BASE_URL>/admin/<slug>` (admin mode) to the arcade's `*.run.app` origin.
2. **Unlisted-Only Slug Directory:**
   - The Hub stores `{slug, name, api_url, owner_emails, project_id, region, service_name}` in Firestore (`arcades/{slug}`), enforcing strict slug syntax (`^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$`) and rejecting reserved route names.
   - There is **no public list-all or browse endpoint**. Public lookup `GET /api/directory/{slug}` returns only `{slug, name, api_url}`—never `owner_emails` or GCP metadata.
   - Ownership checks run inside Firestore transactions when updating or claiming slugs unless the caller is in `HUB_ADMIN_EMAILS`.
3. **Single-Host Hub & Scoped Deploy OAuth:**
   - The Hub runs on a single origin (`BASE_URL`, defaulting to the deployed `*.run.app` URL or `http://localhost:8080`) with identical paths in every environment: `/` and `/{slug}` for players, `/admin` and `/admin/{slug}` for arcade admins, and `/admin/deploy` for the zero-CLI installer wizard.
   - **Only `<BASE_URL>/admin/deploy`** ever requests the `https://www.googleapis.com/auth/cloud-platform` OAuth scope. All deploy auth and API endpoints live under `/admin/deploy/...`, and the `HttpOnly` session cookie is scoped strictly to `Path=/admin/deploy` (with a one-click revoke button upon completion) so it is never sent on player or normal admin requests.
   - Player views (`<BASE_URL>/<slug>`) and arcade management views (`<BASE_URL>/admin/<slug>`) serve the shared embedded web UI (`internal/webui`, built from `web/`) with `<meta name="stream-cab-hub" content="...">` and a per-response CSP permitting `connect-src`, `img-src`, and `media-src` solely for that arcade's `api_url` origin.
4. **Cross-Origin Auth Without Third-Party Cookies:**
   - Browsers restrict third-party cookies between `<BASE_URL>` and `https://<arcade>.run.app`.
   - When the Hub serves the federated UI, the frontend initiates OAuth against `<api_base>/auth/google/login?return_to=<origin+path>`.
   - `cmd/server` validates `return_to` strictly against `ALLOWED_FRONTEND_ORIGINS` (CORS also echoes only exact allowlisted origins—never `*`).
   - On callback, `cmd/server` redirects to `<return_to>#auth_code=<encrypted_token>`, where the code is AES-256-GCM encrypted using a key derived from `SigningSecret` and binds `{session, exp (+60s), origin}`.
   - The frontend immediately strips the fragment via `history.replaceState`, calls `POST <api_base>/api/auth/exchange` (which enforces `Origin == payload.origin`), stores the session token under `localStorage["stream_cab_token::<api_base>"]`, and authenticates subsequent API requests with `Authorization: Bearer <token>`.
   - Direct (non-federated) access to `https://<arcade>.run.app` continues working seamlessly with standard same-origin cookies.
5. **HMAC-Signed Short-Lived Media URLs:**
   - `<img>` and `<video>` tags cannot send `Authorization: Bearer` headers.
   - `GET /api/cabs/{cabId}/replays` mints 2-hour HMAC-SHA256 signed `thumb_url` and `timelapse_url` fields (`?exp=<unix>&sig=<hex>`) scoped to `(kind, cabID, replayID)`.
   - The media endpoints authorize either a standard authenticated session/cookie or a valid, unexpired signature.
6. **No OAuth Secrets on Arcade PCs & Zero Multi-GB Traffic Through GCP:**
   - `GOOGLE_CLIENT_ID`, `GOOGLE_CLIENT_SECRET`, and encrypted player `refresh_token`s stay exclusively in each arcade's GCP Secret Manager + Firestore.
   - The Windows Cab Daemon holds only a revocable `cab_token` and local OBS WebSocket password sealed with Windows DPAPI (`CryptProtectData`).
   - Only ~30 KB thumbnails and ~1 MB time-lapses pass through GCS (auto-deleted after 48 hours). Full video uploads stream directly from the arcade PC to YouTube's resumable upload endpoint.
7. **Zero Custom Firestore Composite Indexes & Free-Tier Friendly:**
   - Pending jobs/commands use a single indexed `cab_status_key` (`"<cabId>:<status>"`) field so queries work out of the box on a fresh Firestore DB.
   - Adaptive polling (`15s` idle / `2s` while viewed or uploading) keeps Cloud Run and Firestore well within free tiers.
8. **Shared Embedded Web UI (`web/` + `internal/webui`):**
   - All browser views (`index.html`, `users.html`, `admin-home.html`, `deploy.html`, `privacy.html`) live in `web/` using React 19, TypeScript, Vite, and Tailwind CSS v4 (managed with `pnpm`).
   - `mise run web:build` compiles `web/` into `internal/webui/dist/`, which Go embeds once via `internal/webui` and both `cmd/server` and `cmd/hub` serve under `/static/` (with immutable caching on hashed `/static/assets/*` files). `mise run web:dev` starts the Vite HMR server proxying API routes to `http://localhost:8080`.
9. **Hermetic Hub Ops (`mise` + `fnox` + `age`):**
   - Self-hosting the Hub requires only `mise`. All tools (`go`, `node`, `pnpm`, `fnox`, `age`, `jq`, `python`, `gcloud` with `beta` component isolated in `.gcloud/`) and encrypted secrets live in `mise.toml` and `fnox.toml`.
   - `cmd/hub` uses Firestore when `HOST_GCP_PROJECT_ID` is set and falls back to an in-memory directory for local development and tests.
   - `cmd/server` supports both Firestore + GCS (production) and SQLite + Disk (local development and tests).

## Repo Layout

```text
stream-cab/
├── cmd/
│   ├── server/             # Per-arcade Cloud Run server (Firestore+GCS or SQLite+disk)
│   ├── hub/                # Single-host federated Hub (slug directory + /admin/deploy wizard)
│   └── daemon/             # Outbound Windows Cab Daemon (stream-cab-daemon.exe)
├── web/                    # React 19 + TypeScript + Vite + Tailwind CSS v4 web UI (pnpm)
├── internal/
│   ├── webui/              # go:embed wrapper for Vite output in internal/webui/dist/
│   ├── cloudstore/         # Firestore + GCS and SQLite + Disk multi-cab stores
│   ├── cloudserver/        # Multi-cab HTTP/OAuth/CORS/Bearer/HMAC/Admin/Daemon API
│   ├── cloudrunupdate/     # Cloud Run self-updater (GHCR tag-locked revisions)
│   ├── hub/                # Slug directory (Firestore/memory), CSP injection & GCP provisioner
│   ├── daemon/             # Outbound daemon sync, command runner, and direct YT upload worker
│   ├── auth/               # Google OAuth2 (PKCE, state, token refresh)
│   ├── crypto/             # AES-256-GCM encryption & token hashing
│   ├── logging/            # Structured JSON Cloud Logging & rolling file logs
│   ├── media/              # Replay scanner, end-of-clip thumb, 5-min time-lapse, 14:55 start-trimmer
│   ├── obs/                # OBS WebSocket v5 client (discovery + gated SaveReplayBuffer)
│   ├── secrets/            # Windows DPAPI vault (zero plaintext secrets on disk)
│   ├── updater/            # SHA-256 verified GitHub Releases tag-pinned updater
│   └── youtube/            # YouTube Data API v3 resumable chunked uploader
├── Dockerfile              # Multi-stage Vite + distroless Cloud Run container for cmd/server
├── Dockerfile.hub          # Multi-stage Vite + distroless Cloud Run container for cmd/hub
├── mise.toml               # Hermetic toolchain & task runner
├── fnox.toml               # age-encrypted Hub configuration & secret declarations
├── deploy/
│   ├── bootstrap-hub-sa.sh # Enable APIs, ensure Firestore, create deployer SA & encrypt key
│   ├── store-hub-oauth.sh  # Guided Hub OAuth setup encrypted into fnox.toml
│   └── deploy-hub.sh       # Build Dockerfile.hub, deploy Cloud Run, sync secrets & DNS hints
├── docs/
│   └── hub.md              # Full self-hosted Hub guide (DNS, security boundary, env vars)
├── scripts/
│   └── install-daemon.ps1  # One-liner Windows Cab Daemon installer (headless Task Scheduler)
└── .github/workflows/      # CI, multi-binary/GHCR Releases, and automated Hub deploy
```
