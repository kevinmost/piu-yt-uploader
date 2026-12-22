# Deploy PIU Replay Uploader to Google Cloud

This walkthrough deploys **PIU Replay Uploader** to your Google Cloud project directly from Cloud Shell — using your own project quota and the latest prebuilt release image from GitHub Container Registry.

## 1. Create Google OAuth Credentials

Before deploying, grab an OAuth 2.0 Web Client ID & Secret from your GCP project:

1. In Google Cloud Console, select (or create) your project and enable **YouTube Data API v3**.
2. Open **Google Auth Platform**, configure the consent screen (**External**), and add scopes:
   - `openid`, `email`, `profile`
   - `https://www.googleapis.com/auth/youtube.upload`
3. Create an **OAuth 2.0 Web application** client and copy its **Client ID** and **Client Secret**.

## 2. Run the Deploy Script

Run this command in the Cloud Shell terminal (if prompted, click **Authorize**):

```bash
bash deploy/gcp-deploy.sh
```

The script prompts you for:
- **GCP Project ID** (auto-detected from Cloud Shell if set)
- **Global Admin Google Email(s)** (comma-separated, auto-detected from your signed-in account)
- **Google OAuth 2.0 Web Client ID** and **Client Secret** (input is masked)
- **GCP Region** (default `us-central1`)
- **Timezone** (default `America/New_York`)
- **Custom Domain** *(optional, e.g. `piu-yt.example.com`; leave blank to use the free `*.run.app` URL)*
- **Nightly 4 AM auto-updates** (default `true`)

It automatically enables APIs, creates Firestore + the 2-day auto-expiring GCS bucket + Artifact Registry remote repo mirroring `ghcr.io`, saves your secrets in Secret Manager, deploys the latest tagged release image to Cloud Run, and schedules nightly updates.

## 3. Add the OAuth Redirect URI

Copy the printed callback URL (`https://<service>.run.app/auth/google/callback`, or `https://piu-yt.example.com/auth/google/callback` if using a custom domain) and add it to your Google OAuth 2.0 Web Client's **Authorized redirect URIs**.

## 4. Register Your Cab & Install the Windows Agent

1. Open your live URL, sign in with Google, open the **Admin** tab, and click **Create Cab & Generate Token**.
2. On the Windows OBS PC, run in PowerShell:

```powershell
irm https://raw.githubusercontent.com/kevinmost/piu-yt-uploader/main/scripts/install-agent.ps1 | iex
```

3. Back in the **Admin** tab, confirm green **Daemon Online**, **OBS Connected**, and **Replay Buffer Active** badges, then click **Test Trigger OBS Save**.

All set! See `docs/custom-domain.md` anytime if you decide to add a custom domain later.
