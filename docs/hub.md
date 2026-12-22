# Self-Hosting the Stream Cab Hub

This guide covers standing up your own **Stream Cab Hub** (`cmd/hub`) on Google Cloud Run using a completely hermetic toolchain—**`mise` is the only local prerequisite**—and `age`-encrypted secrets committed safely via `fnox`.

The Hub serves two roles:
1. **Unlisted-only slug directory** backed by Firestore (`arcades/{slug}`), routing clean player URLs (`<HUB_USERS_BASE_URL>/<slug>`) and admin URLs (`<HUB_ADMIN_BASE_URL>/<slug>`) to each arcade's independent Cloud Run backend.
2. **Self-service `/deploy` wizard**, allowing arcade owners to provision their own isolated Cloud Run backend, Firestore DB, GCS bucket, and Secret Manager entries inside their own Google Cloud project.

---

## Security Boundary

| Surface | Host / Route | Google OAuth Scope | Notes |
| --- | --- | --- | --- |
| Player landing & app | `<HUB_USERS_BASE_URL>/`, `/<slug>` | None on Hub (arcade backend requests `youtube.upload` directly) | Never touches Hub OAuth or GCP APIs; CSP restricts `connect-src`/`img-src`/`media-src` to the arcade's exact `api_url` origin. |
| Admin home & management | `<HUB_ADMIN_BASE_URL>/`, `/<slug>` | None on Hub (arcade backend authenticates admins) | Never requests `cloud-platform` scope. |
| Deploy wizard | `<HUB_ADMIN_BASE_URL>/deploy` | `openid email profile https://www.googleapis.com/auth/cloud-platform` | The **only** route requesting `cloud-platform`; wizard exposes a one-click **Revoke Installer Access & Sign Out** button on completion. |
| Public directory lookup | `GET /api/directory/{slug}` | None | Unlisted-only single-slug lookup returning `{slug, name, api_url}`. Never exposes `owner_emails`, `project_id`, or any list-all endpoint. |
| Arcade backend secrets | Arcade's own GCP Secret Manager | — | The Hub never persists arcade owners' OAuth client secrets or player refresh tokens. |

Additional protections:
- Cross-origin auth uses short-lived AES-256-GCM `#auth_code` exchange with strict `Origin` matching against `ALLOWED_FRONTEND_ORIGINS` (never wildcard `*` CORS).
- Replay thumbnails and time-lapses are served via 2-hour HMAC-SHA256 signed URLs bound to `(kind, cabID, replayID)`.
- Hub secrets (`HUB_WIF_PROVIDER`, `HUB_DEPLOYER_SA`, `HUB_GOOGLE_CLIENT_ID`, `HUB_GOOGLE_CLIENT_SECRET`, project ID, domains) are encrypted with `age` in [`fnox.toml`](../fnox.toml); `redact_exec = true` prevents accidental leakage in logs. No static service account private keys are created or stored.

---

## Prerequisites

1. **`mise`** installed locally ([https://mise.jdx.dev](https://mise.jdx.dev)). Nothing else is required—`mise install` installs pinned `go`, `node`, `pnpm`, `fnox`, `age`, `jq`, `python`, and `gcloud` (including the `beta` component) isolated in `.gcloud/`.
2. A **Google Cloud project** with billing enabled to host the Hub (`cmd/hub` scales to zero with `min-instances=0`, `max-instances=2`, `memory=128Mi`).
3. *(Optional)* A **domain name** you control DNS for (recommended for production: separate player and admin hosts such as `users.example.com` + `admin.example.com`, or apex + subdomain `example.com` + `admin.example.com`). If you omit both URL secrets, the Hub automatically deploys in single-host mode directly on its Cloud Run `*.run.app` URL.

---

## Step-by-Step Deployment

### 1. Install the hermetic toolchain

```bash
mise install
```

### 2. Generate an `age` identity for `fnox`

```bash
mise run secrets:keygen
```

This creates `~/.config/fnox/stream-cab-age.txt` (`chmod 600`, failing fast if it already exists) and prints your public recipient (`age1...`).

1. Store the **private key file contents** in your password manager.
2. Add the same private key as a GitHub Actions secret named **`FNOX_AGE_KEY`** (for automatic CI deploys).
3. Paste the **public recipient** (`age1...`) into `[providers.age].recipients` in [`fnox.toml`](../fnox.toml):
   ```toml
   [providers.age]
   type = "age"
   key_file = "~/.config/fnox/stream-cab-age.txt"
   recipients = ["age1..."]
   ```

### 3. Configure Hub target settings

```bash
fnox set HUB_GCP_PROJECT_ID        # your host GCP project ID
# Optional custom domains (omit both to run single-host mode on *.run.app):
# fnox set HUB_USERS_BASE_URL      # e.g. https://users.example.com (or https://example.com)
# fnox set HUB_ADMIN_BASE_URL      # e.g. https://admin.example.com
# Optional overrides:
# fnox set HUB_GCP_REGION          # defaults to us-central1
# fnox set HUB_SERVICE_NAME        # defaults to stream-cab-hub
# fnox set HUB_ADMIN_EMAILS        # comma-separated emails allowed to edit/delete any slug
```

When both `HUB_USERS_BASE_URL` and `HUB_ADMIN_BASE_URL` are omitted, `mise run hub:deploy` binds both to the service's Cloud Run `*.run.app` URL (`/`, `/<slug>`, `/admin`, `/admin/<slug>`, `/deploy`), and `mise run fnox:store-gcloud-api-credentials` auto-detects that URL once deployed.

Check configured keys anytime with `mise run secrets:list` and `mise run secrets:check`.

### 4. Authenticate & bootstrap the deployer service account

```bash
mise run gcloud:auth               # interactive login into repo-local .gcloud/
mise run hub:bootstrap-sa          # runs deploy/bootstrap-hub-sa.sh
```

`deploy/bootstrap-hub-sa.sh`:
- Enables `iam`, `cloudresourcemanager`, `serviceusage`, `compute`, `cloudbuild`, and `firestore` APIs.
- Idempotently creates the `(default)` Firestore Native database in `HUB_GCP_REGION`.
- Creates the `stream-cab-hub-deployer` service account and waits for propagation.
- Grants deployer IAM roles (`run.admin`, `cloudbuild.builds.editor`, `artifactregistry.admin`, `secretmanager.admin`, `serviceusage.serviceUsageAdmin`, `storage.admin`, `iam.serviceAccountUser`, `viewer`) and Compute Engine default SA runtime/build roles (`cloudbuild.builds.builder`, `storage.objectViewer`, `artifactregistry.writer`, `logging.logWriter`, `datastore.user`).
- Configures a **keyless Workload Identity Federation** pool (`github-actions`) and OIDC provider (`github`) scoped strictly to your GitHub repository, grants `roles/iam.workloadIdentityUser` on the deployer SA, and encrypts `HUB_WIF_PROVIDER` + `HUB_DEPLOYER_SA` into `fnox.toml`. No static service account JSON keys are created, so it works cleanly even when `constraints/iam.managed.disableServiceAccountKeyCreation` is enforced.

### 5. Create & store the Hub Google OAuth Web Client

```bash
mise run fnox:store-gcloud-api-credentials
```

`deploy/store-hub-oauth.sh` prints project-scoped Google Auth Platform links, the exact **Authorized JavaScript origin** (`<HUB_ADMIN_BASE_URL>`), and the exact **Authorized redirect URI** (`<HUB_ADMIN_BASE_URL>/auth/google/callback`), explaining why `openid`, `email`, `profile`, and `https://www.googleapis.com/auth/cloud-platform` are requested. Paste the Client ID and secret—or pass the downloaded `client_secret_*.json` path—to encrypt them directly into `fnox.toml`.

### 6. Deploy the Hub

```bash
mise run hub:deploy
```

`deploy/deploy-hub.sh`:
- Enables required host APIs (`run`, `cloudbuild`, `artifactregistry`, `secretmanager`, `cloudresourcemanager`, `cloudbilling`, `firestore`).
- Ensures the `cloud-run-source-deploy` Artifact Registry repo exists and builds [`Dockerfile.hub`](../Dockerfile.hub) via Cloud Build.
- Deploys `stream-cab-hub` (`min-instances=0`, `max-instances=2`, `memory=128Mi`, `--allow-unauthenticated`).
- Upserts Secret Manager secrets `stream-cab-hub-google-client-id` and `stream-cab-hub-google-client-secret`, grants `roles/secretmanager.secretAccessor` to the runtime SA, and attaches them.
- Checks/attempts Cloud Run domain mappings for both `USERS_DOMAIN` and `ADMIN_DOMAIN` (when custom non-`*.run.app` domains are configured) and prints tailored DNS records.

---

## Custom Domain & DNS Setup

The Hub supports both layouts seamlessly:
- **Two subdomains:** `users.example.com` + `admin.example.com`
- **Apex + subdomain:** `example.com` + `admin.example.com`

### Service Account Domain Mapping Note

When `deploy/deploy-hub.sh` runs under the `stream-cab-hub-deployer` service account (including in GitHub Actions), Google Search Console domain verification requires your **personal Google account**, so creating a brand-new mapping may fail harmlessly with instructions printed. Run the one-time commands below using your personal account (after `mise run gcloud:auth` with that account):

```bash
# 1. Verify root domain ownership (one-time per domain)
mise x -- gcloud domains verify example.com

# 2. Map your player host (either users.example.com OR apex example.com)
mise x -- gcloud beta run domain-mappings create \
  --service="stream-cab-hub" \
  --domain="users.example.com" \
  --region="us-central1" \
  --project="<HUB_GCP_PROJECT_ID>"

# 3. Map your admin host
mise x -- gcloud beta run domain-mappings create \
  --service="stream-cab-hub" \
  --domain="admin.example.com" \
  --region="us-central1" \
  --project="<HUB_GCP_PROJECT_ID>"
```

Once created, subsequent CI deploys under the service account detect the existing mappings automatically.

### DNS Records: Subdomain vs Apex

#### Subdomain (`users.example.com`, `admin.example.com`)

| Type | Name | Value | Cloudflare Proxy Status |
| --- | --- | --- | --- |
| `CNAME` | `users` | `ghs.googlehosted.com` | **DNS Only (Gray Cloud)** |
| `CNAME` | `admin` | `ghs.googlehosted.com` | **DNS Only (Gray Cloud)** |

#### Apex Domain (`example.com`)

Apex domains cannot use a standard `CNAME`. Fetch the exact **4 `A` + 4 `AAAA` records** assigned by Cloud Run:

```bash
mise x -- gcloud beta run domain-mappings describe \
  --domain="example.com" \
  --region="us-central1" \
  --project="<HUB_GCP_PROJECT_ID>" \
  --format="yaml(status.resourceRecords)"
```

Add all returned `A` and `AAAA` records at your DNS provider.

### Cloudflare DNS Notes

- **Use DNS Only (Gray Cloud)** while Google provisions the managed TLS certificate (typically 5–15 minutes). Leaving Orange Cloud enabled during provisioning can block certificate issuance.
- Keeping **DNS Only (Gray Cloud)** after provisioning is recommended (traffic goes straight to Google's edge with zero extra proxy hop).
- If you later switch a record to **Proxied (Orange Cloud)**, set Cloudflare **SSL/TLS encryption mode** to **Full (strict)** to avoid redirect loops.

#### Automatic Cloudflare DNS Setup (Optional)

`deploy/deploy-hub.sh` automatically checks whether your custom domain's authoritative nameservers belong to Cloudflare (`*.ns.cloudflare.com`). If you store a scoped Cloudflare API token (**Zone → DNS → Edit** on that zone):

```bash
mise run fnox:store-cloudflare-token
mise run hub:deploy
```

The deploy script idempotently creates or updates all required `A`, `AAAA`, and `CNAME` records in Cloudflare with **DNS Only** (`proxied: false`), warns on conflicting record types without deleting unrelated records, and skips DNS output completely on future deploys once Cloud Run reports the TLS certificate as `Ready`.

---

## Automated CI/CD Deploys

[`.github/workflows/deploy-hub.yml`](../.github/workflows/deploy-hub.yml) runs on pushes to `main` touching Hub or web UI files (`cmd/hub/**`, `internal/hub/**`, `web/**`, `internal/webui/**`, `internal/logging/**`, `Dockerfile.hub`, `deploy/*.sh`, `mise.toml`, `fnox.toml`, `go.mod`, `go.sum`, `.github/workflows/deploy-hub.yml`) and on `workflow_dispatch`.

If either the `FNOX_AGE_KEY` repository secret or `HUB_GCP_PROJECT_ID` in `fnox.toml` is not configured yet, the workflow skips cleanly with exit code `0`—so forks never fail CI before bootstrapping.

Once both are set, every push runs `mise run web:install`, `mise run test` (which builds `web/` into `internal/webui/dist/` via `mise run web:build`), and `mise run hub:deploy`.

---

## Checking Logs & Local Dev

Read Cloud Run logs directly via `mise`:

```bash
mise run hub:logs
```

Run the Hub locally in single-host mode (in-memory slug directory; automatically runs `mise run web:build` after a one-time `mise run web:install`):

```bash
mise run web:install
mise run hub:dev
```

For frontend HMR while iterating on `web/` (React 19, TypeScript, Vite, Tailwind CSS v4, managed with `pnpm`), run `mise run web:dev` alongside `mise run hub:dev`—Vite proxies API requests to `http://localhost:8080`.

In single-host mode (`USERS_BASE_URL == ADMIN_BASE_URL`), all routes live on `http://localhost:8080`:
- `/` — Player landing page
- `/<slug>` — Player view for `<slug>`
- `/admin` — Admin home
- `/admin/<slug>` — Arcade management view for `<slug>`
- `/deploy` — Installer wizard

---

## Environment Variable Reference

### Runtime env vars (`cmd/hub`)

| Variable | Required | Default | Description |
| --- | --- | --- | --- |
| `PORT` | No | `8080` | HTTP listen port. |
| `USERS_BASE_URL` | No | `ADMIN_BASE_URL` | Public base URL for the player-facing host (e.g. `https://users.example.com`). |
| `ADMIN_BASE_URL` | No | `PUBLIC_BASE_URL` / `http://localhost:8080` | Public base URL for the admin & `/deploy` host (e.g. `https://admin.example.com`). OAuth callback is `<ADMIN_BASE_URL>/auth/google/callback`. |
| `HOST_GCP_PROJECT_ID` | No | `""` | When set, uses Firestore for the slug directory; otherwise falls back to an in-memory store. |
| `FIRESTORE_DATABASE_ID` | No | `"(default)"` | Optional Firestore database ID override. |
| `HUB_ADMIN_EMAILS` | No | `""` | Comma-separated Google emails allowed to update or delete any directory slug. |
| `GOOGLE_CLIENT_ID` | Yes (for `/deploy`) | `""` | OAuth 2.0 Web Client ID (synced from Secret Manager `stream-cab-hub-google-client-id`). |
| `GOOGLE_CLIENT_SECRET` | Yes (for `/deploy`) | `""` | OAuth 2.0 Web Client Secret (synced from Secret Manager `stream-cab-hub-google-client-secret`). |
| `GITHUB_REPO` | No | `kevinmost/stream-cab` | Default repository used for provisioned arcades and release links. |
| `DEFAULT_REGION` | No | `us-central1` | Default GCP region pre-selected in the `/deploy` wizard. |
| `LOG_LEVEL` | No | `info` | Structured Cloud Logging level (`debug`, `info`, `warn`, `error`). |

### `fnox.toml` secrets (deploy-time)

| Secret | Required | Default | Description |
| --- | --- | --- | --- |
| `HUB_GCP_PROJECT_ID` | Yes | — | Host GCP project ID for deploying `cmd/hub` and storing the Firestore directory. |
| `HUB_GCP_REGION` | No | `us-central1` | Host GCP region for Cloud Run and Firestore. |
| `HUB_SERVICE_NAME` | No | `stream-cab-hub` | Cloud Run service name. |
| `HUB_USERS_BASE_URL` | No | deployed `*.run.app` URL | Optional player-facing Hub base URL (e.g. `https://users.example.com`). Omit both URLs for single-host `*.run.app` mode. |
| `HUB_ADMIN_BASE_URL` | No | deployed `*.run.app` URL | Optional admin & `/deploy` Hub base URL (e.g. `https://admin.example.com`). Omit both URLs for single-host `*.run.app` mode. |
| `HUB_GOOGLE_CLIENT_ID` | Yes | — | Encrypted OAuth Client ID synced into Secret Manager. |
| `HUB_GOOGLE_CLIENT_SECRET` | Yes | — | Encrypted OAuth Client Secret synced into Secret Manager. |
| `HUB_ADMIN_EMAILS` | No | — | Optional comma-separated global Hub admin override. |
| `HUB_WIF_PROVIDER` | No | — | Encrypted GCP Workload Identity Provider resource name for keyless GitHub Actions OIDC deploys. |
| `HUB_DEPLOYER_SA` | No | — | Encrypted deployer service account email impersonated via Workload Identity Federation. |
| `HUB_CLOUDFLARE_API_TOKEN` | No | — | Optional scoped Cloudflare API token (`Zone:DNS:Edit`) to automatically sync custom domain DNS records during `hub:deploy`. |
