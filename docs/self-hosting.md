# Self-Hosting Stream Cab

This guide walks through deploying your own multi-tenant Stream Cab instance on **Google Cloud Run + Firestore + Cloudflare R2** (for example at `https://example.com`, or directly on the default `*.run.app` URL).

## 1. Prerequisites

**`mise` is the only local tool prerequisite.** All other tooling (`go`, `node`, `pnpm`, `fnox`, `age`, `jq`, `python`, and a hermetic `gcloud` isolated under `.gcloud/`) is pinned in [`mise.toml`](../mise.toml).

You will need:
- A Google Cloud project with billing enabled
- A Cloudflare account (free tier) for R2 storage (optional locally; recommended in production so sprite sheets and extracted clips persist across Cloud Run restarts with zero egress fees)
- Optional: a custom domain (e.g., `https://example.com`). If managed on Cloudflare DNS, `mise run deploy` can configure records automatically.

Install the pinned toolchain and web dependencies:

```bash
mise install
mise run web:install
```

---

## 2. `fnox` + `age` Secrets Setup

Project configuration and encrypted secrets live in [`fnox.toml`](../fnox.toml) using `age` encryption. Ciphertext committed to git is safe; only holders of the matching private key (`~/.config/fnox/stream-cab-age.txt`, or the `FNOX_AGE_KEY` secret in GitHub Actions) can decrypt it.

1. Generate a dedicated `age` identity (skip if you already have one in `fnox.toml`):
   ```bash
   mise run secrets:keygen
   ```
   - Save the contents of `~/.config/fnox/stream-cab-age.txt` in your password manager.
   - Copy the printed public recipient (`age1...` or `age1pq1...`) into `[providers.age].recipients` in `fnox.toml`.
   - If using GitHub Actions auto-deploy, add the private key contents as repository secret `FNOX_AGE_KEY`.

2. Set your core deployment values:
   ```bash
   fnox set HUB_GCP_PROJECT_ID     # your GCP project ID
   # Optional custom domain (omit to run on the Cloud Run *.run.app URL):
   fnox set HUB_BASE_URL           # e.g. https://example.com
   # Optional public contact email shown on /privacy and /terms:
   # fnox set HUB_CONTACT_EMAIL     # e.g. admin@example.com
   ```
   *(No super-admin env var is needed—on first startup with zero super-admins, the server logs a one-time `SC-XXXX-XXXX` bootstrap invite code. See [Bootstrapping Your First Super-Admin](#bootstrapping-your-first-super-admin).)*

3. Check that your `fnox` configuration parses cleanly:
   ```bash
   mise run secrets:list
   ```

---

## 3. Optional: Automatic Cloudflare DNS Setup

If your custom domain (e.g., `example.com`) uses Cloudflare nameservers, store a scoped API token so `mise run deploy` automatically creates and maintains the Cloud Run DNS records in **DNS Only (Gray Cloud)** mode:

```bash
mise run fnox:store-cloudflare-token
```

The guided script prompts for a **Zone → DNS → Edit** token scoped to your specific zone, verifies it against the Cloudflare API, and encrypts it into `fnox.toml` as `HUB_CLOUDFLARE_API_TOKEN`.

---

## 4. Cloudflare R2 Media Storage (1-Day / 24-Hour Auto-Expiring)

Cloudflare R2 stores 5-second timeline sprite sheets and private extracted MP4 clips with zero egress fees. Run:

```bash
mise run fnox:store-r2-credentials
```

The script guides you through:
1. Creating an R2 bucket (default: `stream-cab-previews`).
2. Adding an **Object Lifecycle Rule** (`expire-media-24h`) that **deletes uploaded objects after 1 day (24 hours)**.
3. Creating a scoped **R2 API Token** with **Object Read & Write** permissions restricted to that bucket.
4. Encrypting `R2_ACCOUNT_ID`, `R2_BUCKET`, `R2_ACCESS_KEY_ID`, and `R2_SECRET_ACCESS_KEY` into `fnox.toml`.

If you skip this step, Cloud Run still deploys, but sprite sheets and clips fall back to ephemeral `/tmp/data-server/blobs` storage (cleared whenever a container scales down or restarts).

---

## 5. Google OAuth 2.0 Web Client (`openid` + `youtube.upload` Only)

Stream Cab requests **zero Google PII**—only `openid` for sign-in and `https://www.googleapis.com/auth/youtube.upload` when a player opts to upload directly to YouTube. **`email` and `profile` are NOT requested.**

If you are using a custom domain, set `HUB_BASE_URL` first. If you are using `*.run.app`, run `mise run deploy` once first so the Cloud Run URL exists, then come back to this step.

Run:

```bash
mise run fnox:store-gcloud-api-credentials
```

Configure the Google Auth Platform consent screen and Web Client using the exact values printed by the script:
- **Branding links:**
  - Home page: `https://example.com`
  - Privacy policy: `https://example.com/privacy`
  - Terms of service: `https://example.com/terms`
- **Data Access scopes (add ONLY these two — do NOT add `email` or `profile`):**
  - `openid`
  - `https://www.googleapis.com/auth/youtube.upload`
- **Audience:** Click **Publish App** and confirm so the app is **In production**. Leaving it in **Testing** blocks everyone with `Error 403: access_denied` unless manually listed as a Test User.
- **OAuth 2.0 Web application client:**
  - Authorized JavaScript origin: `https://example.com`
  - Authorized redirect URI: `https://example.com/auth/google/callback`

Provide the downloaded `client_secret_*.json` file (or paste the ID and secret). Both values are encrypted into `fnox.toml` as `HUB_GOOGLE_CLIENT_ID` and `HUB_GOOGLE_CLIENT_SECRET`.

---

## 6. Bootstrap Service Account, Firestore & Deploy

Sign in to Google Cloud inside the project's hermetic `.gcloud/` directory:

```bash
mise run gcloud:auth
```

Run the one-time bootstrap script:

```bash
mise run hub:bootstrap-sa
```

This script:
- Enables required GCP APIs
- Idempotently creates the `(default)` Firestore Native database in `HUB_GCP_REGION` (default `us-central1`)
- Creates a deployer service account and grants deployer + runtime IAM roles (`roles/datastore.user`, Cloud Build, Artifact Registry, Secret Manager, Cloud Run)
- Sets up keyless GitHub Actions **Workload Identity Federation** (no static service account JSON keys) and encrypts `HUB_WIF_PROVIDER` and `HUB_DEPLOYER_SA` into `fnox.toml`

Deploy Stream Cab to Cloud Run:

```bash
mise run deploy
```

(`mise run hub:deploy` is an alias for `mise run deploy`.)

On every deploy, `deploy/deploy-hub.sh`:
1. Enables required APIs, including `youtube.googleapis.com` and `firestore.googleapis.com`.
2. Checks that the `(default)` Firestore database exists and ensures the Artifact Registry repository exists.
3. Builds [`Dockerfile`](../Dockerfile) (compiling `web/` and `./cmd/server`) via Cloud Build.
4. Auto-ensures a persistent 32-byte hex AES-GCM encryption key secret (`stream-cab-encryption-key`) in Secret Manager—created **once** if missing and **never overwritten**—and binds `ENCRYPTION_KEY_HEX` to Cloud Run.
5. Syncs `HUB_GOOGLE_CLIENT_ID` / `HUB_GOOGLE_CLIENT_SECRET` to Secret Manager (`GOOGLE_CLIENT_ID` / `GOOGLE_CLIENT_SECRET`).
6. If R2 secrets are configured, syncs `R2_ACCESS_KEY_ID` / `R2_SECRET_ACCESS_KEY` to Secret Manager and sets `R2_ACCOUNT_ID` and `R2_BUCKET`.
7. Deploys Cloud Run with `STORE_BACKEND=firestore`, `GCP_PROJECT_ID`, `PUBLIC_BASE_URL`, and `GITHUB_REPO`. It allows one instance, because cab tunnels are held in memory, and a 60-minute request timeout, the Cloud Run maximum. A connected tunnel keeps that instance active and billed.
8. Verifies public invoker access (`allUsers` → `roles/run.invoker`), alerting if a Google Workspace org policy blocks it.
9. Checks/creates the Cloud Run domain mapping (when `HUB_BASE_URL` is a custom domain) and auto-syncs Cloudflare DNS records in **DNS Only** mode if `HUB_CLOUDFLARE_API_TOKEN` is set.
10. Prints the exact OAuth Authorized redirect URI (`<PUBLIC_BASE_URL>/auth/google/callback`) and first-time bootstrap instructions.

### Bootstrapping Your First Super-Admin

Super-admins are stored directly in the database (Firestore `platform_config/singleton` or SQLite `super_admins`). When the server starts with zero super-admins configured, it logs a one-time `SC-XXXX-XXXX` bootstrap invite code:

1. After your first deploy, run:
   ```bash
   mise run hub:bootstrap-code
   ```
   (When running locally, check stdout from `mise run dev`.)
2. Copy the printed `SC-XXXX-XXXX` bootstrap invite code.
3. Visit `https://example.com/admin` (or your `*.run.app/admin` URL) and sign in with Google (`openid` only).
4. Redeem the code in the **Redeem Admin Invite** tab.

Once redeemed, the bootstrap code (and any other unredeemed system bootstrap code from concurrent cold starts) is immediately invalidated. From the **Super-Admin** panel on `/admin`, you can mint one-time `super_admin` invite codes to add co-super-admins (redeemed via the exact same **Redeem Admin Invite** tab), remove other super-admins (at least one must remain), and issue `arcade_create` invite codes.

### Automatic Deploys via GitHub Actions

Commit and push `fnox.toml` after running `mise run hub:bootstrap-sa`, and add your `age` private key (`~/.config/fnox/stream-cab-age.txt`) as GitHub Actions secret `FNOX_AGE_KEY`.

Pushes to `main` touching `cmd/server/**`, `internal/**`, `web/**`, `Dockerfile`, `.gcloudignore`, `deploy/*.sh`, `mise.toml`, `fnox.toml`, `go.mod`, `go.sum`, or `.github/workflows/deploy-hub.yml` automatically run tests and redeploy via [`.github/workflows/deploy-hub.yml`](../.github/workflows/deploy-hub.yml) using keyless OIDC Workload Identity Federation.

### Custom Domain & TLS Notes

- **Apex vs subdomain:** Apex domains (e.g., `example.com`) map to Cloud Run `A`/`AAAA` records (`@`); subdomains (e.g., `dvr.example.com`) map to a `CNAME` record (`ghs.googlehosted.com`).
- **Cloudflare Proxy Status:** Keep records set to **DNS Only (Gray Cloud)** during Google-managed TLS certificate provisioning (typically 5–15 minutes). If you enable Orange Cloud later, set Cloudflare SSL/TLS mode to **Full (strict)**.
- **Domain verification with a service account:** Creating a brand-new Cloud Run domain mapping requires Google Search Console ownership verification, which a CI service account cannot perform. Run the one-time `gcloud beta run domain-mappings create` command printed by `mise run deploy` using your personal Google account.

---

## 7. Google OAuth Verification Checklist

Publishing your app on the **Audience** screen immediately enables production sign-in for up to **100 lifetime unique users** (with a one-time "Google hasn't verified this app" screen; personal YouTube accounts work, while Brand Accounts require verification).

To remove the 100-user cap, hide the warning screen, and support YouTube Brand Accounts, complete Google's free **Sensitive Scope verification** for `https://www.googleapis.com/auth/youtube.upload`:

- [ ] **Homepage live** at `https://example.com` clearly describing what Stream Cab does and linking to the Privacy Policy and Terms of Service.
- [ ] **Privacy Policy live** at `https://example.com/privacy` explaining `openid` + optional `youtube.upload` (no `email` or `profile` collected), encrypted token storage, 24-hour R2 deletion of sprite sheets and clips, and user data deletion/revocation steps.
- [ ] **Terms of Service live** at `https://example.com/terms`.
- [ ] **Domain verified** in Google Search Console under the same Google account that owns the GCP project.
- [ ] **Branding matches** the exact app name, logo (optional), support email, and links (`https://example.com`, `/privacy`, `/terms`).
- [ ] **Scopes minimized** to ONLY `openid` and `https://www.googleapis.com/auth/youtube.upload` (do **not** request `email`, `profile`, or unused sensitive/restricted scopes).
- [ ] **Demo video recorded** (unlisted YouTube video) showing:
  1. Navigating to your homepage and clicking **Sign in with Google** (`openid`).
  2. Scrubbing a cabinet's 5-second sprite-sheet timeline and extracting a private MP4 clip.
  3. Connecting `youtube.upload` on the Google OAuth consent screen (clearly showing the URL bar, app name, and `youtube.upload` scope in English).
  4. Uploading the clip as an unlisted video and confirming it appears on the user's YouTube channel.
- [ ] **Scope justification written** concisely explaining why `youtube.upload` is needed (uploading the player's own extracted arcade clip as an unlisted video directly to their personal YouTube channel).

---

## 8. Environment Variable Reference

| Variable | Required | Default | Description |
| --- | --- | --- | --- |
| `STORE_BACKEND` | No | `firestore` if `GCP_PROJECT_ID` is set, else `sqlite` | Persistence backend (`firestore` or `sqlite`). |
| `GCP_PROJECT_ID` | Firestore only | — | GCP project hosting Firestore. |
| `FIRESTORE_DATABASE_ID` | No | `(default)` | Optional Firestore database ID. |
| `PUBLIC_BASE_URL` | Production | `http://localhost:<PORT>` | Public origin used for OAuth callbacks and links (e.g., `https://example.com`). |
| `CONTACT_EMAIL` | No | — | Optional public support/privacy email shown on `/privacy` and `/terms` (forwarded from `HUB_CONTACT_EMAIL` during deploy). |
| `GOOGLE_CLIENT_ID` | Yes (for OAuth) | — | Google OAuth 2.0 Web Client ID (Secret Manager in prod). |
| `GOOGLE_CLIENT_SECRET` | Yes (for OAuth) | — | Google OAuth 2.0 Web Client Secret (Secret Manager in prod). |
| `ENCRYPTION_KEY_HEX` | Production | auto-generated file in `DATA_DIR` | 32-byte (64 hex chars) AES-256-GCM key for encrypting YouTube refresh tokens (`stream-cab-encryption-key` in Secret Manager). |
| `R2_ACCOUNT_ID` | Recommended in prod | — | Cloudflare Account ID for R2 S3-compatible media storage. |
| `R2_BUCKET` | No | `stream-cab-previews` | Cloudflare R2 bucket name for 24-hour sprite sheets and private MP4 clips. |
| `R2_ACCESS_KEY_ID` | Recommended in prod | — | Cloudflare R2 Access Key ID (Secret Manager in prod). |
| `R2_SECRET_ACCESS_KEY` | Recommended in prod | — | Cloudflare R2 Secret Access Key (Secret Manager in prod). |
| `R2_ENDPOINT` | No | derived from `R2_ACCOUNT_ID` | Optional custom S3-compatible endpoint URL for R2 testing/overrides. |
| `GITHUB_REPO` | No | `kevinmost/stream-cab` | GitHub repository (`owner/repo`) used for daemon installer links and release tag lookup. |
| `DATA_DIR` | Local / fallback | `./data-server` (`/tmp/data-server` in container) | Directory for SQLite DB and ephemeral fallback blob storage. |
| `PORT` | No | `8080` | HTTP listen port. |
| `COOKIE_SECURE` | No | `true` when `PUBLIC_BASE_URL` is `https://` | Override `Secure` attribute on session/OAuth cookies. |
| `DAEMON_IDLE_POLL_SEC` | No | `15` | Daemon heartbeat interval when no viewer or active work is queued. |
| `DAEMON_ACTIVE_POLL_SEC` | No | `2` | Daemon heartbeat interval when a timeline, clip, or command is active. |
| `LOG_LEVEL` | No | `info` | Structured JSON log verbosity (`debug`, `info`, `warn`, `error`). |

### Useful Operations

```bash
mise run hub:logs          # read the last 100 Cloud Run log lines
mise run secrets:check     # verify fnox secrets resolve cleanly
mise run dev               # run cmd/server locally with SQLite + fnox secrets
```
