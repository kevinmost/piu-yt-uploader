#!/usr/bin/env bash
set -euo pipefail

# Postcreate hook for the "Run on Google Cloud" button (app.json).
# Runs the single-pass Google OAuth setup using the now-known Cloud Run URL,
# wires Firestore + GCS + Secret Manager + GHCR auto-update configuration,
# sets up nightly Cloud Scheduler updates (when AUTO_UPDATE=true), and
# optionally maps CUSTOM_DOMAIN.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=deploy/oauth-setup.sh
source "${SCRIPT_DIR}/oauth-setup.sh"

GCP_PROJECT_ID="${GOOGLE_CLOUD_PROJECT:?GOOGLE_CLOUD_PROJECT must be set}"
GCP_REGION="${GOOGLE_CLOUD_REGION:-us-central1}"
SERVICE_NAME="${K_SERVICE:-piu-yt-uploader}"
SERVICE_URL="${SERVICE_URL:-}"
GCS_BUCKET="${GCS_BUCKET:-${GCP_PROJECT_ID}-piu-previews}"
GHCR_AR_REPO="${GHCR_AR_REPO:-ghcr}"
GITHUB_REPO="${GITHUB_REPO:-kevinmost/piu-yt-uploader}"
TIMEZONE="${TIMEZONE:-America/New_York}"
CUSTOM_DOMAIN="${CUSTOM_DOMAIN:-}"
AUTO_UPDATE="$(echo "${AUTO_UPDATE:-true}" | tr '[:upper:]' '[:lower:]')"

: "${ADMIN_EMAILS:?ADMIN_EMAILS is required (comma-separated Google emails)}"

if [[ -z "${SERVICE_URL}" ]]; then
  SERVICE_URL="$(gcloud run services describe "${SERVICE_NAME}" \
    --region="${GCP_REGION}" \
    --project="${GCP_PROJECT_ID}" \
    --format='value(status.url)')"
fi

CUSTOM_DOMAIN="${CUSTOM_DOMAIN#"${CUSTOM_DOMAIN%%[![:space:]]*}"}"
CUSTOM_DOMAIN="${CUSTOM_DOMAIN%"${CUSTOM_DOMAIN##*[![:space:]]}"}"
CUSTOM_DOMAIN="${CUSTOM_DOMAIN#https://}"
CUSTOM_DOMAIN="${CUSTOM_DOMAIN#http://}"
CUSTOM_DOMAIN="${CUSTOM_DOMAIN%/}"

if [[ -n "${CUSTOM_DOMAIN}" ]]; then
  PUBLIC_URL="https://${CUSTOM_DOMAIN}"
else
  PUBLIC_URL="${SERVICE_URL}"
fi

PROJECT_NUM="$(gcloud projects describe "${GCP_PROJECT_ID}" --format='value(projectNumber)')"
RUN_SA="${PROJECT_NUM}-compute@developer.gserviceaccount.com"

oauth_ensure_credentials "${GCP_PROJECT_ID}" "${PUBLIC_URL}" "${RUN_SA}"

SECRETS_ARG="ENCRYPTION_KEY_HEX=piu-token-encryption-key:latest,AUTO_UPDATE_SECRET=piu-auto-update-secret:latest"
if [[ "${OAUTH_SECRETS_READY}" == "true" ]]; then
  SECRETS_ARG="${SECRETS_ARG},GOOGLE_CLIENT_ID=piu-google-client-id:latest,GOOGLE_CLIENT_SECRET=piu-google-client-secret:latest"
fi

echo "=== Configuring ${SERVICE_NAME} with Firestore, GCS, Secret Manager, and PUBLIC_BASE_URL=${PUBLIC_URL} ==="
gcloud run services update "${SERVICE_NAME}" \
  --region="${GCP_REGION}" \
  --project="${GCP_PROJECT_ID}" \
  --min-instances=0 \
  --set-env-vars="^@^STORE_BACKEND=firestore@GCP_PROJECT_ID=${GCP_PROJECT_ID}@GCP_REGION=${GCP_REGION}@GCS_BUCKET=${GCS_BUCKET}@GHCR_AR_REPO=${GHCR_AR_REPO}@GITHUB_REPO=${GITHUB_REPO}@PUBLIC_BASE_URL=${PUBLIC_URL}@ADMIN_EMAILS=${ADMIN_EMAILS}@TIMEZONE=${TIMEZONE}" \
  --set-secrets="${SECRETS_ARG}"

SCHED_JOB="${SERVICE_NAME}-auto-update"
if [[ "${AUTO_UPDATE}" == "true" ]]; then
  echo "=== Configuring nightly 4:00 AM Cloud Scheduler auto-update (${SCHED_JOB}) ==="
  AUTO_UPDATE_SECRET_VAL="$(gcloud secrets versions access latest \
    --secret="piu-auto-update-secret" \
    --project="${GCP_PROJECT_ID}")"
  if gcloud scheduler jobs describe "${SCHED_JOB}" \
    --location="${GCP_REGION}" \
    --project="${GCP_PROJECT_ID}" >/dev/null 2>&1; then
    gcloud scheduler jobs update http "${SCHED_JOB}" \
      --location="${GCP_REGION}" \
      --schedule="0 4 * * *" \
      --time-zone="${TIMEZONE}" \
      --uri="${SERVICE_URL}/internal/auto-update" \
      --http-method=POST \
      --update-headers="Authorization=Bearer ${AUTO_UPDATE_SECRET_VAL}" \
      --project="${GCP_PROJECT_ID}" >/dev/null
    gcloud scheduler jobs resume "${SCHED_JOB}" \
      --location="${GCP_REGION}" \
      --project="${GCP_PROJECT_ID}" >/dev/null || true
  else
    gcloud scheduler jobs create http "${SCHED_JOB}" \
      --location="${GCP_REGION}" \
      --schedule="0 4 * * *" \
      --time-zone="${TIMEZONE}" \
      --uri="${SERVICE_URL}/internal/auto-update" \
      --http-method=POST \
      --headers="Authorization=Bearer ${AUTO_UPDATE_SECRET_VAL}" \
      --project="${GCP_PROJECT_ID}" >/dev/null
  fi
else
  echo "=== AUTO_UPDATE=${AUTO_UPDATE}; ensuring ${SCHED_JOB} is paused if present ==="
  if gcloud scheduler jobs describe "${SCHED_JOB}" \
    --location="${GCP_REGION}" \
    --project="${GCP_PROJECT_ID}" >/dev/null 2>&1; then
    gcloud scheduler jobs pause "${SCHED_JOB}" \
      --location="${GCP_REGION}" \
      --project="${GCP_PROJECT_ID}" >/dev/null || true
  fi
fi

ROOT_DOMAIN=""
if [[ -n "${CUSTOM_DOMAIN}" ]]; then
  ROOT_DOMAIN="$(awk -F. '{if (NF>=2) print $(NF-1)"."$NF; else print $0}' <<< "${CUSTOM_DOMAIN}")"
  echo "=== Ensuring Cloud Run domain mapping for ${CUSTOM_DOMAIN} ==="
  if gcloud beta run domain-mappings describe \
    --domain="${CUSTOM_DOMAIN}" \
    --region="${GCP_REGION}" \
    --project="${GCP_PROJECT_ID}" >/dev/null 2>&1; then
    echo "Domain mapping for ${CUSTOM_DOMAIN} already exists."
  else
    if ! gcloud beta run domain-mappings create \
      --service="${SERVICE_NAME}" \
      --domain="${CUSTOM_DOMAIN}" \
      --region="${GCP_REGION}" \
      --project="${GCP_PROJECT_ID}"; then
      echo ""
      echo "WARNING: Could not create Cloud Run domain mapping for ${CUSTOM_DOMAIN}."
      echo "         Your Cloud Run service is deployed and PUBLIC_BASE_URL is set to ${PUBLIC_URL}."
      echo "         If ${ROOT_DOMAIN} is not verified with Google yet, verify ownership once with:"
      echo "           gcloud domains verify ${ROOT_DOMAIN}"
      echo "         (or in Google Cloud Console -> Cloud Run -> Manage Custom Domains -> Add Mapping)"
      echo "         Then create the mapping:"
      echo "           gcloud beta run domain-mappings create --service=${SERVICE_NAME} --domain=${CUSTOM_DOMAIN} --region=${GCP_REGION} --project=${GCP_PROJECT_ID}"
      echo "         See docs/custom-domain.md for full steps (including Cloudflare DNS & regional load balancer fallback)."
    fi
  fi
fi

echo ""
echo "Deployment complete!"
if [[ -n "${CUSTOM_DOMAIN}" ]]; then
  if [[ "${CUSTOM_DOMAIN}" == "${ROOT_DOMAIN}" ]]; then
    DNS_NAME="@"
  else
    DNS_NAME="${CUSTOM_DOMAIN%.${ROOT_DOMAIN}}"
  fi
  echo "  Live URL (custom): ${PUBLIC_URL}"
  echo "  Cloud Run URL:     ${SERVICE_URL}"
  echo ""
  echo "  DNS Record to configure at your DNS provider:"
  echo "    Type:   CNAME"
  echo "    Name:   ${DNS_NAME}  (for ${CUSTOM_DOMAIN})"
  echo "    Target: ghs.googlehosted.com"
  echo ""
  echo "  IMPORTANT for Cloudflare DNS users:"
  echo "    - Set Proxy Status to DNS Only (Gray Cloud) so Google Cloud Run can provision"
  echo "      its managed TLS certificate (usually 5-15 min; keeping Gray Cloud afterward"
  echo "      is recommended; if you enable Orange Cloud later, use SSL/TLS Full (strict))."
  echo "    - See docs/custom-domain.md for the full Cloudflare DNS walkthrough."
else
  echo "  Live URL:     ${SERVICE_URL}"
fi
echo "  Windows Cab Agent server_url: ${PUBLIC_URL}"
if [[ "${AUTO_UPDATE}" == "true" ]]; then
  echo "  Auto-update:  Enabled (Cloud Scheduler '${SCHED_JOB}' runs daily at 4:00 AM ${TIMEZONE})"
else
  echo "  Auto-update:  Disabled (trigger manually from Admin tab or resume '${SCHED_JOB}')"
fi
echo ""
if [[ "${OAUTH_SECRETS_READY}" == "true" ]]; then
  echo "Next steps:"
  echo "  1. Open ${PUBLIC_URL}, sign in with Google, open the Admin tab, and create your first cab to get its cab_token."
  echo "  2. On your Windows OBS PC, run scripts/install-agent.ps1 (see README.md)."
else
  echo "Next steps:"
  echo "  1. Finish Google OAuth setup (create Web Client with redirect URI ${PUBLIC_URL}/auth/google/callback)."
  echo "  2. Re-run bash deploy/gcp-deploy.sh (or set GOOGLE_CLIENT_ID / GOOGLE_CLIENT_SECRET in Cloud Run)."
  echo "  3. Open ${PUBLIC_URL}, sign in with Google, create your first cab in Admin, and run scripts/install-agent.ps1."
fi
