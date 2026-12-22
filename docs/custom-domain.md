# Custom Domain Setup (Cloud Run + Cloudflare DNS or Any Registrar)

By default, Google Cloud Run gives your server a free, HTTPS-enabled `https://<service>.run.app` URL that works out of the box for Google OAuth and the Windows Cab Agent.

If you prefer a friendly URL like `https://piu-yt.example.com`, you can map a custom subdomain directly to Cloud Run with a Google-managed TLS certificate.

---

## Option A: Google Cloud Console UI (No CLI Needed)

1. Open **Google Cloud Console → Cloud Run**.
2. Click **Manage Custom Domains** (or **Domain Mappings**) in the top toolbar, then click **Add Mapping**.
3. Select your Cloud Run service (`piu-yt-uploader`).
4. Under **Select a verified domain**:
   - If you have not verified `example.com` with Google before, choose **Verify a new domain**, enter `example.com`, and follow the **Google Search Console** prompt to add a one-time `TXT` record to your DNS provider (see the [Cloudflare DNS Walkthrough](#cloudflare-dns-walkthrough) below).
   - Once verified, return to Cloud Run and refresh the verified domains list.
5. Enter your subdomain prefix (for example, `piu-yt` for `piu-yt.example.com`) and click **Continue**.
6. Cloud Run displays the DNS record to create:
   - **Type:** `CNAME`
   - **Name:** `piu-yt` (for `piu-yt.example.com`)
   - **Target:** `ghs.googlehosted.com`
7. Create that DNS record at your DNS provider (with **DNS Only / Gray Cloud** if using Cloudflare) and wait **5–15 minutes** for Cloud Run to provision the managed TLS certificate.
8. Update `PUBLIC_BASE_URL` on the Cloud Run service:
   - Open the `piu-yt-uploader` service in Cloud Run → **Edit & Deploy New Revision**.
   - Open the **Variables & Secrets** tab and set `PUBLIC_BASE_URL` to `https://piu-yt.example.com`.
   - Click **Deploy**.

---

## Option B: CLI / `deploy/gcp-deploy.sh`

Set `CUSTOM_DOMAIN` before running [`deploy/gcp-deploy.sh`](../deploy/gcp-deploy.sh):

```bash
export GCP_PROJECT_ID="your-gcp-project-id"
export ADMIN_EMAILS="you@gmail.com"
export GOOGLE_CLIENT_ID="YOUR_CLIENT_ID.apps.googleusercontent.com"
export GOOGLE_CLIENT_SECRET="YOUR_CLIENT_SECRET"
export TIMEZONE="America/New_York"         # optional
export CUSTOM_DOMAIN="piu-yt.example.com"  # optional

bash deploy/gcp-deploy.sh
```

When `CUSTOM_DOMAIN` is set, the deploy script will:

1. Deploy `piu-yt-uploader` and set `PUBLIC_BASE_URL=https://piu-yt.example.com` (instead of overwriting it with the `*.run.app` URL).
2. Ensure the Cloud Run domain mapping exists via `gcloud beta run domain-mappings describe` / `create`.
   - If your root domain (`example.com`) is not verified yet, the script will **not** fail your deployment — it will print the exact verification command (`gcloud domains verify example.com`) so you can verify ownership and re-run.
3. Print the exact `CNAME` record, OAuth callback URL, and Windows Cab Agent `server_url`.

### Useful Standalone `gcloud` Commands

Verify ownership of your root domain once (opens Google Search Console verification):

```bash
gcloud domains verify example.com
```

Create the mapping manually after verifying:

```bash
gcloud beta run domain-mappings create \
  --service=piu-yt-uploader \
  --domain=piu-yt.example.com \
  --region=us-central1 \
  --project=your-gcp-project-id
```

Check DNS record requirements and TLS certificate provisioning status (look for `CertificateProvisioned: True`):

```bash
gcloud beta run domain-mappings describe \
  --domain=piu-yt.example.com \
  --region=us-central1 \
  --project=your-gcp-project-id
```

---

## Cloudflare DNS Walkthrough

If your domain's DNS is hosted on Cloudflare, follow these three steps:

### 1. Add the Google Search Console `TXT` Verification Record (One-Time per Root Domain)

In **Cloudflare Dashboard → `example.com` → DNS → Records → Add record**:

| Field | Value |
| --- | --- |
| **Type** | `TXT` |
| **Name** | `@` (represents the root domain `example.com`) |
| **Content** | `google-site-verification=<token-from-google>` |
| **TTL** | Auto |

Save the record, then click **Verify** in Google Search Console (or Cloud Console). You only need to do this once per root domain (`example.com`).

### 2. Add the `CNAME` Record with Proxy Status = DNS Only (Gray Cloud)

In **Cloudflare Dashboard → `example.com` → DNS → Records → Add record**:

| Field | Value |
| --- | --- |
| **Type** | `CNAME` |
| **Name** | `piu-yt` (for `piu-yt.example.com`) |
| **Target** | `ghs.googlehosted.com` |
| **Proxy status** | **DNS Only (Gray Cloud)** — toggle the orange cloud **OFF** |
| **TTL** | Auto |

> **Important:** Proxy Status **must** be **DNS Only (Gray Cloud)** while Google Cloud Run provisions the managed TLS certificate. If Cloudflare's Orange Cloud proxy is enabled, Google sees Cloudflare's edge instead of `ghs.googlehosted.com` and certificate provisioning will stay stuck pending.

Provisioning normally takes **5–15 minutes**. You can watch progress under **Cloud Run → Manage Custom Domains** or via `gcloud beta run domain-mappings describe`.

### 3. After Provisioning: Keep DNS Only (Gray Cloud) — Recommended

Once the certificate turns green, **keeping Proxy Status set to DNS Only (Gray Cloud) is recommended**:

- Requests go straight to Google's global edge with zero extra proxy hop or latency.
- Managed TLS certificate renewals on Cloud Run happen automatically without interference.
- You avoid Cloudflare proxy timeouts or body-size limits.

If you choose to enable **Proxied (Orange Cloud)** later anyway:

- You **must** set **Cloudflare Dashboard → SSL/TLS → Overview → Encryption mode** to **Full (strict)**.
- Never use **Flexible** mode — Cloud Run redirects plain HTTP to HTTPS, which causes an infinite `ERR_TOO_MANY_REDIRECTS` loop when Cloudflare talks to the origin over HTTP.
- Keep in mind that future automated certificate renewals on Cloud Run may require temporarily switching back to **DNS Only (Gray Cloud)** if domain validation is challenged.

---

## Final 3-Item Checklist (Once the Certificate Turns Green)

Verify `https://piu-yt.example.com/healthz` loads over HTTPS with a valid certificate, then complete these three items:

1. **Confirm `PUBLIC_BASE_URL` on Cloud Run**
   - Ensure `PUBLIC_BASE_URL` is set to `https://piu-yt.example.com` on your Cloud Run service (no trailing slash).
   - If you deployed with `CUSTOM_DOMAIN="piu-yt.example.com"` via `deploy/gcp-deploy.sh`, this is already set. Otherwise update it in **Cloud Run → `piu-yt-uploader` → Edit & Deploy New Revision → Variables & Secrets**, or run:
     ```bash
     gcloud run services update piu-yt-uploader \
       --region=us-central1 \
       --project=your-gcp-project-id \
       --update-env-vars="PUBLIC_BASE_URL=https://piu-yt.example.com"
     ```

2. **Add the Authorized Redirect URI in Google Cloud Console**
   - Open **Google Cloud Console → Google Auth Platform → Clients** and select your OAuth 2.0 Web Client.
   - Under **Authorized redirect URIs**, add:
     ```text
     https://piu-yt.example.com/auth/google/callback
     ```
   - Click **Save**.

3. **Update `server_url` on Each Windows Cab PC**
   - Re-run the setup wizard from PowerShell on each Windows OBS PC:
     ```powershell
     cd C:\piu-yt-agent
     .\piu-yt-agent.exe setup
     ```
     and enter `https://piu-yt.example.com` as the server URL, **or** edit `C:\piu-yt-agent\agent.json` to set:
     ```json
     "server_url": "https://piu-yt.example.com"
     ```
     and restart the agent task:
     ```powershell
     Stop-ScheduledTask -TaskName PIU-YT-Agent
     Start-ScheduledTask -TaskName PIU-YT-Agent
     ```

---

## Note on Regional Availability & Load Balancer Fallback

Cloud Run's built-in **Domain Mappings** (`gcloud beta run domain-mappings`) are free and supported in most major regions (including the default `us-central1`, as well as `us-east1`, `us-west1`, `europe-west1`, `asia-northeast1`, and others), but not every Google Cloud region.

If your chosen `GCP_REGION` does not support Cloud Run Domain Mappings (or if you need Cloud Armor WAF rules or custom CDN routing):

- Use a **Google Cloud Global External Application Load Balancer** with a **Serverless Network Endpoint Group (NEG)** targeting your Cloud Run service and a Google-managed SSL certificate.
- You can configure this via **Cloud Run → `piu-yt-uploader` → Networking** (or **Cloud Load Balancing** in Google Cloud Console), then point your `A`/`AAAA` DNS record (instead of `CNAME -> ghs.googlehosted.com`) at the load balancer's external IP address.
- Note that unlike free Cloud Run Domain Mappings, a Global External Application Load Balancer incurs standard GCP load-balancer forwarding-rule billing.
