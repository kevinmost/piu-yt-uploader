# Hosted Web Installer (`cmd/installer`)

`cmd/installer` is a tiny, stateless Go web app that lets arcade clubs deploy `piu-yt-uploader` into **their own** Google Cloud project directly from a browser—without installing `gcloud`, cloning the repository, or using Cloud Shell.

## How It Works

1. A club admin signs in with Google (OAuth 2.0 + PKCE with `openid email profile https://www.googleapis.com/auth/cloud-platform`).
2. The installer keeps their short-lived access token **only in memory** (never written to disk, a database, or logs) with a 30-minute TTL and a one-click **Revoke & Sign Out** button that calls Google's revocation endpoint.
3. The browser loads their active GCP projects via Resource Manager, checks billing status, and streams live Server-Sent Events progress as Go calls Google's REST APIs directly:
   - Enables the 8 required APIs (`run`, `artifactregistry`, `cloudscheduler`, `firestore`, `storage`, `secretmanager`, `youtube`, `iam`) — no Cloud Build needed because it deploys the prebuilt GHCR release tag.
   - Creates the Firestore Native database, Artifact Registry remote repo mirroring `ghcr.io`, and 2-day auto-expiring GCS bucket.
   - Generates internal Secret Manager secrets and grants least-privilege IAM bindings to the default compute service account.
   - Deploys Cloud Run in setup-pending mode, sets `PUBLIC_BASE_URL`, configures the nightly 4:00 AM Cloud Scheduler update job, and optionally creates a custom domain mapping.
4. Immediately displays the exact `Authorized JavaScript origin` and `Authorized redirect URI`, direct Google Auth Platform links, and a drag-and-drop box for `client_secret_*.json` that writes straight to **their** project's Secret Manager and attaches the secrets to Cloud Run.

---

## Hosting Your Own Instance (Hermetic `mise` + `fnox` + `age`)

Everything needed to build, encrypt secrets, and deploy the installer is pinned in [`mise.toml`](../mise.toml) and [`fnox.toml`](../fnox.toml). `gcloud` state is kept hermetic inside the gitignored `.gcloud/` folder so it never touches `~/.config/gcloud`.

### Security Boundary

- **Deploy-time only:** `FNOX_AGE_KEY` and `GOOGLE_APPLICATION_CREDENTIALS` stay strictly on your machine and in GitHub Actions. They are **never** baked into `Dockerfile.installer` or passed to the public Cloud Run service.
- **Runtime only:** `deploy/deploy-installer.sh` syncs only the installer's own OAuth client credentials (`piu-installer-google-client-id` and `piu-installer-google-client-secret`) into Google Secret Manager and sets `PUBLIC_BASE_URL`.
- **Safe in a public repo:** Because `fnox.toml` uses the `age` provider, your host project ID, custom domain, OAuth client credentials, and deployer service account JSON are all stored as ciphertext.

### Step 1: Install the hermetic toolchain

```bash
mise install
```

This installs pinned `go`, `fnox`, `age`, `jq`, `python` (so macOS `gcloud` works without Homebrew Python), and `gcloud` (including the `beta` component for custom domain mappings), with `CLOUDSDK_CONFIG` isolated to `.gcloud/`. Nothing else is needed beyond `mise` and a standard shell (`bash`/`curl`, built-in on macOS and Linux; Git Bash or WSL on Windows).

### Step 2: Generate your `age` key

```bash
mise run secrets:keygen
```

1. Save the contents of `~/.config/fnox/piu-yt-uploader-age.txt` in **1Password** (or your password manager).
2. Add that same private key to GitHub Actions as repository secret **`FNOX_AGE_KEY`**.
3. Paste the printed public recipient (`age1...` or `age1pq1...`) into `[providers.age].recipients` in [`fnox.toml`](../fnox.toml).

### Step 3: Encrypt your host config & GCP credentials

```bash
# Encrypt your host GCP project and custom URL (no plaintext domain/project in git)
fnox set INSTALLER_GCP_PROJECT_ID
fnox set INSTALLER_PUBLIC_BASE_URL   # e.g. https://piu-yt-installer.example.com

# Sign into hermetic gcloud once and mint a dedicated deployer service account
# whose JSON key is encrypted directly into fnox.toml (temp file is deleted immediately):
mise run gcloud:auth
mise run installer:bootstrap-sa
```

*(Alternatively, if you already have a deployer SA key JSON, run `fnox set GOOGLE_APPLICATION_CREDENTIALS --from-file /path/to/key.json`.)*

### Step 4: Store the installer's OAuth client (guided)

```bash
mise run fnox:store-gcloud-api-credentials
```

This prints direct Google Auth Platform links with your project ID, exact **Authorized JavaScript origin**, and **Authorized redirect URI** already interpolated, then prompts for the Client ID & Secret (or a downloaded `client_secret_*.json` path) and encrypts both directly into `fnox.toml`.

### Step 5: Deploy Cloud Run & map your domain

```bash
mise run installer:deploy
```

This enables host APIs, builds `Dockerfile.installer` via Cloud Build, deploys Cloud Run (`min-instances=0`, `max-instances=2`, `128Mi`), syncs the installer's OAuth secrets from `fnox.toml` into Secret Manager, maps your custom domain derived from `INSTALLER_PUBLIC_BASE_URL`, and prints the DNS `CNAME` record (`Target: ghs.googlehosted.com`; on Cloudflare set Proxy Status to **DNS Only / Gray Cloud** until TLS finishes provisioning).

*(If you don't have a custom domain yet, you can run `mise run installer:deploy` first to get a `*.run.app` URL, then run `mise run fnox:store-gcloud-api-credentials` and re-run `mise run installer:deploy`.)*

### Step 6: Automatic CI/CD deploys

Commit the updated `fnox.toml` (ciphertext only) and push to `main`. Once `FNOX_AGE_KEY` is saved as a GitHub Actions repository secret, [`.github/workflows/deploy-installer.yml`](../.github/workflows/deploy-installer.yml) automatically runs tests and redeploys Cloud Run on any installer-related change. (When `FNOX_AGE_KEY` is unset, the workflow skips cleanly so forks and unconfigured repos stay green.)

### Day-to-Day Commands

```bash
mise run installer:dev     # Run locally at http://localhost:8080 using fnox secrets
mise run installer:logs    # Read recent Cloud Run logs
mise run gcloud:info       # Check active hermetic gcloud auth & config
mise run secrets:check     # Verify fnox secrets resolve cleanly
```

---

### Alternative Direct Invocation (without `mise`/`fnox`)

```bash
export GCP_PROJECT_ID="your-host-project"
export PUBLIC_BASE_URL="https://piu-yt-installer.example.com" # optional
bash deploy/deploy-installer.sh
```

### Environment Variables

| Variable | Required | Description |
| --- | --- | --- |
| `PUBLIC_BASE_URL` | Yes (prod) | Public origin of the installer (e.g. `https://piu-yt-installer.example.com`). Controls `Secure` cookies and the OAuth callback URL. |
| `GOOGLE_CLIENT_ID` | Yes | OAuth 2.0 Web Client ID for the installer itself. |
| `GOOGLE_CLIENT_SECRET` | Yes | OAuth 2.0 Web Client Secret for the installer itself. |
| `GITHUB_REPO` | No | Target GitHub repo for resolving release tags and GHCR images (default: `kevinmost/piu-yt-uploader`). |
| `DEFAULT_REGION` | No | Default GCP region pre-selected in the wizard (default: `us-central1`). |
| `LOG_LEVEL` | No | `debug`, `info` (default), `warn`, or `error`. |
| `PORT` | No | Listen port (default: `8080`). |

### Google OAuth Note

Because the installer provisions resources in a user's GCP project, its OAuth client requests `https://www.googleapis.com/auth/cloud-platform`. In **Testing** mode (up to 100 manually added Google accounts) or unverified **Production** mode, users may see Google's unverified app warning before granting access. Users who prefer not to grant `cloud-platform` to a hosted site can always run `mise run server:deploy` (or `bash deploy/gcp-deploy.sh`) locally instead.
