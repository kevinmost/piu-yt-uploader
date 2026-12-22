#!/usr/bin/env bash
set -euo pipefail

# Deploy piu-yt-uploader's multi-cab web server to Google Cloud Run + Firestore + GCS.
#
# Required environment variables:
#   GCP_PROJECT_ID       - Your Google Cloud project ID (same project with YouTube Data API v3)
#   ADMIN_EMAILS         - Comma-separated global admin Google emails (e.g. "you@gmail.com")
#   GOOGLE_CLIENT_ID     - OAuth 2.0 Web Client ID
#   GOOGLE_CLIENT_SECRET - OAuth 2.0 Web Client Secret
#
# Optional environment variables:
#   GCP_REGION           - Cloud Run / Firestore / GCS region (default: us-central1)
#   SERVICE_NAME         - Cloud Run service name (default: piu-yt-uploader)
#   GCS_BUCKET           - GCS bucket for thumbs & 5-min time-lapses (default: "${GCP_PROJECT_ID}-piu-previews")
#   TIMEZONE             - IANA timezone for YouTube video titles (default: America/New_York)
#   CUSTOM_DOMAIN        - Optional custom domain (e.g. "piu-yt.example.com") to map to Cloud Run

: "${GCP_PROJECT_ID:?Set GCP_PROJECT_ID}"
: "${ADMIN_EMAILS:?Set ADMIN_EMAILS (comma-separated Google emails)}"
: "${GOOGLE_CLIENT_ID:?Set GOOGLE_CLIENT_ID}"
: "${GOOGLE_CLIENT_SECRET:?Set GOOGLE_CLIENT_SECRET}"

GCP_REGION="${GCP_REGION:-us-central1}"
SERVICE_NAME="${SERVICE_NAME:-piu-yt-uploader}"
GCS_BUCKET="${GCS_BUCKET:-${GCP_PROJECT_ID}-piu-previews}"
TIMEZONE="${TIMEZONE:-America/New_York}"
CUSTOM_DOMAIN="${CUSTOM_DOMAIN:-}"
CUSTOM_DOMAIN="${CUSTOM_DOMAIN#"${CUSTOM_DOMAIN%%[![:space:]]*}"}"
CUSTOM_DOMAIN="${CUSTOM_DOMAIN%"${CUSTOM_DOMAIN##*[![:space:]]}"}"
CUSTOM_DOMAIN="${CUSTOM_DOMAIN#https://}"
CUSTOM_DOMAIN="${CUSTOM_DOMAIN#http://}"
CUSTOM_DOMAIN="${CUSTOM_DOMAIN%/}"

echo "=== Enabling required GCP APIs on ${GCP_PROJECT_ID} ==="
gcloud services enable \
  run.googleapis.com \
  cloudbuild.googleapis.com \
  artifactregistry.googleapis.com \
  firestore.googleapis.com \
  storage.googleapis.com \
  secretmanager.googleapis.com \
  youtube.googleapis.com \
  --project="${GCP_PROJECT_ID}"

echo "=== Ensuring Firestore Native database exists ==="
if ! gcloud firestore databases describe --database="(default)" --project="${GCP_PROJECT_ID}" >/dev/null 2>&1; then
  gcloud firestore databases create \
    --database="(default)" \
    --location="${GCP_REGION}" \
    --type=firestore-native \
    --project="${GCP_PROJECT_ID}"
fi

echo "=== Ensuring GCS bucket gs://${GCS_BUCKET} exists with 2-day auto-expiry ==="
if ! gcloud storage buckets describe "gs://${GCS_BUCKET}" --project="${GCP_PROJECT_ID}" >/dev/null 2>&1; then
  gcloud storage buckets create "gs://${GCS_BUCKET}" \
    --location="${GCP_REGION}" \
    --uniform-bucket-level-access \
    --project="${GCP_PROJECT_ID}"
fi

LIFECYCLE_JSON="$(mktemp)"
cat > "${LIFECYCLE_JSON}" <<'EOF'
{
  "rule": [
    {
      "action": {"type": "Delete"},
      "condition": {"age": 2}
    }
  ]
}
EOF
gcloud storage buckets update "gs://${GCS_BUCKET}" --lifecycle-file="${LIFECYCLE_JSON}" --project="${GCP_PROJECT_ID}"
rm -f "${LIFECYCLE_JSON}"

upsert_secret() {
  local name="$1"
  local value="$2"
  if ! gcloud secrets describe "${name}" --project="${GCP_PROJECT_ID}" >/dev/null 2>&1; then
    gcloud secrets create "${name}" --replication-policy="automatic" --project="${GCP_PROJECT_ID}"
  fi
  printf '%s' "${value}" | gcloud secrets versions add "${name}" --data-file=- --project="${GCP_PROJECT_ID}" >/dev/null
}

echo "=== Storing OAuth & AES token encryption secrets in Secret Manager ==="
upsert_secret "piu-google-client-id" "${GOOGLE_CLIENT_ID}"
upsert_secret "piu-google-client-secret" "${GOOGLE_CLIENT_SECRET}"

if ! gcloud secrets describe "piu-token-encryption-key" --project="${GCP_PROJECT_ID}" >/dev/null 2>&1; then
  ENC_KEY="$(openssl rand -hex 32)"
  upsert_secret "piu-token-encryption-key" "${ENC_KEY}"
fi

# Grant default Cloud Run compute service account access to secrets, Firestore, and GCS.
PROJECT_NUM="$(gcloud projects describe "${GCP_PROJECT_ID}" --format='value(projectNumber)')"
RUN_SA="${PROJECT_NUM}-compute@developer.gserviceaccount.com"
for sec in piu-google-client-id piu-google-client-secret piu-token-encryption-key; do
  gcloud secrets add-iam-policy-binding "${sec}" \
    --member="serviceAccount:${RUN_SA}" \
    --role="roles/secretmanager.secretAccessor" \
    --project="${GCP_PROJECT_ID}" >/dev/null
done
gcloud projects add-iam-policy-binding "${GCP_PROJECT_ID}" \
  --member="serviceAccount:${RUN_SA}" \
  --role="roles/datastore.user" >/dev/null
gcloud storage buckets add-iam-policy-binding "gs://${GCS_BUCKET}" \
  --member="serviceAccount:${RUN_SA}" \
  --role="roles/storage.objectAdmin" >/dev/null

echo "=== Deploying ${SERVICE_NAME} to Cloud Run (${GCP_REGION}) ==="
gcloud run deploy "${SERVICE_NAME}" \
  --source . \
  --region="${GCP_REGION}" \
  --project="${GCP_PROJECT_ID}" \
  --allow-unauthenticated \
  --min-instances=0 \
  --max-instances=3 \
  --memory=256Mi \
  --set-env-vars="STORE_BACKEND=firestore,GCP_PROJECT_ID=${GCP_PROJECT_ID},GCS_BUCKET=${GCS_BUCKET},ADMIN_EMAILS=${ADMIN_EMAILS},TIMEZONE=${TIMEZONE}" \
  --set-secrets="GOOGLE_CLIENT_ID=piu-google-client-id:latest,GOOGLE_CLIENT_SECRET=piu-google-client-secret:latest,ENCRYPTION_KEY_HEX=piu-token-encryption-key:latest"

SERVICE_URL="$(gcloud run services describe "${SERVICE_NAME}" --region="${GCP_REGION}" --project="${GCP_PROJECT_ID}" --format='value(status.url)')"

if [[ -n "${CUSTOM_DOMAIN}" ]]; then
  PUBLIC_URL="https://${CUSTOM_DOMAIN}"
else
  PUBLIC_URL="${SERVICE_URL}"
fi

echo "=== Setting PUBLIC_BASE_URL=${PUBLIC_URL} ==="
gcloud run services update "${SERVICE_NAME}" \
  --region="${GCP_REGION}" \
  --project="${GCP_PROJECT_ID}" \
  --update-env-vars="PUBLIC_BASE_URL=${PUBLIC_URL}"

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
      echo "         Then re-run this script or create the mapping manually:"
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
  echo ""
  echo "  OAuth Callback (add this in Google Cloud Console -> Google Auth Platform -> Clients -> Authorized redirect URIs):"
  echo "    ${PUBLIC_URL}/auth/google/callback"
  echo ""
  echo "  Windows Cab Agent server_url (use this in 'piu-yt-agent.exe setup' or agent.json):"
  echo "    ${PUBLIC_URL}"
else
  echo "  Live URL:     ${SERVICE_URL}"
  echo "  OAuth Callback (add this in Google Cloud Console -> OAuth Web Client):"
  echo "    ${SERVICE_URL}/auth/google/callback"
fi
echo ""
echo "Next steps:"
echo "  1. Open ${PUBLIC_URL}, sign in with Google, open the Admin tab, and create your first cab to get its cab_token."
echo "  2. Edit cab allowlists anytime in the Admin tab OR directly in Firestore Console (collection: cabs)."
echo "  3. Run scripts/install-agent.ps1 on your Windows OBS PC (or update server_url in piu-yt-agent.exe setup)."
