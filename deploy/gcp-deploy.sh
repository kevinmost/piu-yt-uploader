#!/usr/bin/env bash
set -euo pipefail

# Deploy piu-yt-uploader's multi-cab web server to Google Cloud Run + Firestore + GCS.
#
# Run interactively (prompts automatically when run in a terminal with missing vars):
#   bash deploy/gcp-deploy.sh
#
# Or run non-interactively by exporting the required environment variables:
#   GCP_PROJECT_ID       - Your Google Cloud project ID (same project with YouTube Data API v3)
#   ADMIN_EMAILS         - Comma-separated global admin Google emails (e.g. "you@gmail.com")
#   GOOGLE_CLIENT_ID     - OAuth 2.0 Web Client ID
#   GOOGLE_CLIENT_SECRET - OAuth 2.0 Web Client Secret
#
# Optional environment variables:
#   GCP_REGION           - Cloud Run / Firestore / GCS region (default: us-central1)
#   SERVICE_NAME         - Cloud Run service name (default: piu-yt-uploader)
#   GCS_BUCKET           - GCS bucket for thumbs & 5-min time-lapses (default: "${GCP_PROJECT_ID}-piu-previews")
#   GHCR_AR_REPO         - Artifact Registry remote repo mirroring ghcr.io (default: ghcr)
#   GITHUB_REPO          - GitHub owner/repo for release tags & GHCR images (default: kevinmost/piu-yt-uploader)
#   RELEASE_TAG          - Specific GitHub tag (e.g. "v0.3.0") to deploy from GHCR (default: auto-detect latest)
#   DEPLOY_FROM_SOURCE   - Set to "true" to build from local source (--source .) instead of GHCR
#   AUTO_UPDATE          - Enable nightly 4 AM Cloud Scheduler update to latest GitHub tag (default: true)
#   TIMEZONE             - IANA timezone for YouTube video titles & cron (default: America/New_York)
#   CUSTOM_DOMAIN        - Optional custom domain (e.g. "piu-yt.example.com") to map to Cloud Run
#   INTERACTIVE          - Set to "true" to force interactive prompts even when stdin isn't a TTY

prompt_val() {
  local var_name="$1"
  local label="$2"
  local default_val="${3:-}"
  local required="${4:-false}"
  local secret="${5:-false}"
  local input=""

  while true; do
    if [[ "${secret}" == "true" ]]; then
      if [[ -n "${default_val}" ]]; then
        read -rsp "${label} [Enter to keep existing]: " input
      else
        read -rsp "${label}: " input
      fi
      echo ""
    else
      if [[ -n "${default_val}" ]]; then
        read -rp "${label} [${default_val}]: " input
      else
        read -rp "${label}: " input
      fi
    fi

    # Trim leading/trailing whitespace.
    input="${input#"${input%%[![:space:]]*}"}"
    input="${input%"${input##*[![:space:]]}"}"

    if [[ -z "${input}" ]]; then
      input="${default_val}"
    fi
    if [[ -n "${input}" || "${required}" != "true" ]]; then
      printf -v "${var_name}" '%s' "${input}"
      return 0
    fi
    echo "  This value is required."
  done
}

detect_gcloud_default() {
  local val=""
  if command -v gcloud >/dev/null 2>&1; then
    val="$(gcloud config get-value "$1" 2>/dev/null || true)"
    val="${val#"${val%%[![:space:]]*}"}"
    val="${val%"${val##*[![:space:]]}"}"
    if [[ "${val}" == "(unset)" ]]; then
      val=""
    fi
  fi
  printf '%s' "${val}"
}

GCP_PROJECT_ID="${GCP_PROJECT_ID:-}"
ADMIN_EMAILS="${ADMIN_EMAILS:-}"
GOOGLE_CLIENT_ID="${GOOGLE_CLIENT_ID:-}"
GOOGLE_CLIENT_SECRET="${GOOGLE_CLIENT_SECRET:-}"
GCP_REGION="${GCP_REGION:-us-central1}"
SERVICE_NAME="${SERVICE_NAME:-piu-yt-uploader}"
GHCR_AR_REPO="${GHCR_AR_REPO:-ghcr}"
GITHUB_REPO="${GITHUB_REPO:-kevinmost/piu-yt-uploader}"
RELEASE_TAG="${RELEASE_TAG:-}"
DEPLOY_FROM_SOURCE="$(echo "${DEPLOY_FROM_SOURCE:-false}" | tr '[:upper:]' '[:lower:]')"
AUTO_UPDATE="$(echo "${AUTO_UPDATE:-true}" | tr '[:upper:]' '[:lower:]')"
TIMEZONE="${TIMEZONE:-America/New_York}"
CUSTOM_DOMAIN="${CUSTOM_DOMAIN:-}"
INTERACTIVE="$(echo "${INTERACTIVE:-false}" | tr '[:upper:]' '[:lower:]')"

NEEDS_PROMPT=false
if [[ -z "${GCP_PROJECT_ID}" || -z "${ADMIN_EMAILS}" || -z "${GOOGLE_CLIENT_ID}" || -z "${GOOGLE_CLIENT_SECRET}" ]]; then
  NEEDS_PROMPT=true
fi

secret_exists() {
  local name="$1"
  command -v gcloud >/dev/null 2>&1 && \
    gcloud secrets describe "${name}" --project="${GCP_PROJECT_ID}" >/dev/null 2>&1
}

prompt_secret_keep() {
  local var_name="$1"
  local label="$2"
  local current_val="$3"
  local has_existing="$4"
  local secret="$5"
  local input=""

  while true; do
    if [[ "${secret}" == "true" ]]; then
      if [[ -n "${current_val}" ]]; then
        read -rsp "${label} [Enter to keep existing]: " input
      elif [[ "${has_existing}" == "true" ]]; then
        read -rsp "${label} [Enter to keep existing in Secret Manager]: " input
      else
        read -rsp "${label}: " input
      fi
      echo ""
    else
      if [[ -n "${current_val}" ]]; then
        read -rp "${label} [${current_val}]: " input
      elif [[ "${has_existing}" == "true" ]]; then
        read -rp "${label} [Enter to keep existing in Secret Manager]: " input
      else
        read -rp "${label}: " input
      fi
    fi

    input="${input#"${input%%[![:space:]]*}"}"
    input="${input%"${input##*[![:space:]]}"}"

    if [[ -z "${input}" ]]; then
      if [[ -n "${current_val}" ]]; then
        printf -v "${var_name}" '%s' "${current_val}"
        return 0
      fi
      if [[ "${has_existing}" == "true" ]]; then
        printf -v "${var_name}" '%s' ""
        return 0
      fi
      echo "  This value is required (not found in Secret Manager yet)."
      continue
    fi
    printf -v "${var_name}" '%s' "${input}"
    return 0
  done
}

HAS_CID_SECRET=false
HAS_CSEC_SECRET=false
check_existing_oauth_secrets() {
  if [[ -n "${GCP_PROJECT_ID}" ]]; then
    if secret_exists "piu-google-client-id"; then HAS_CID_SECRET=true; fi
    if secret_exists "piu-google-client-secret"; then HAS_CSEC_SECRET=true; fi
  fi
}

if [[ "${INTERACTIVE}" == "true" || ( -t 0 && "${NEEDS_PROMPT}" == "true" ) ]]; then
  echo "=== PIU Replay Uploader — Google Cloud Deployment Setup ==="
  echo ""

  if [[ -z "${GCP_PROJECT_ID}" ]]; then
    DEFAULT_PROJECT="$(detect_gcloud_default project)"
  else
    DEFAULT_PROJECT="${GCP_PROJECT_ID}"
  fi
  if [[ -z "${ADMIN_EMAILS}" ]]; then
    DEFAULT_ADMIN="$(detect_gcloud_default account)"
  else
    DEFAULT_ADMIN="${ADMIN_EMAILS}"
  fi

  prompt_val GCP_PROJECT_ID "GCP Project ID" "${DEFAULT_PROJECT}" true false
  check_existing_oauth_secrets
  prompt_val ADMIN_EMAILS "Global Admin Google Email(s), comma-separated" "${DEFAULT_ADMIN}" true false
  prompt_secret_keep GOOGLE_CLIENT_ID "Google OAuth 2.0 Web Client ID" "${GOOGLE_CLIENT_ID}" "${HAS_CID_SECRET}" false
  prompt_secret_keep GOOGLE_CLIENT_SECRET "Google OAuth 2.0 Web Client Secret" "${GOOGLE_CLIENT_SECRET}" "${HAS_CSEC_SECRET}" true
  prompt_val GCP_REGION "GCP Region" "${GCP_REGION}" true false
  prompt_val TIMEZONE "Timezone (IANA, for titles & nightly updates)" "${TIMEZONE}" true false
  prompt_val CUSTOM_DOMAIN "Custom Domain (optional, blank for default *.run.app)" "${CUSTOM_DOMAIN}" false false
  prompt_val AUTO_UPDATE "Enable nightly 4 AM auto-updates (true/false)" "${AUTO_UPDATE}" true false
  AUTO_UPDATE="$(echo "${AUTO_UPDATE}" | tr '[:upper:]' '[:lower:]')"
  echo ""
else
  check_existing_oauth_secrets
fi

: "${GCP_PROJECT_ID:?Set GCP_PROJECT_ID}"
: "${ADMIN_EMAILS:?Set ADMIN_EMAILS (comma-separated Google emails)}"
if [[ -z "${GOOGLE_CLIENT_ID}" && "${HAS_CID_SECRET}" != "true" ]]; then
  echo "ERROR: Set GOOGLE_CLIENT_ID (piu-google-client-id does not exist in Secret Manager yet)." >&2
  exit 1
fi
if [[ -z "${GOOGLE_CLIENT_SECRET}" && "${HAS_CSEC_SECRET}" != "true" ]]; then
  echo "ERROR: Set GOOGLE_CLIENT_SECRET (piu-google-client-secret does not exist in Secret Manager yet)." >&2
  exit 1
fi

GCS_BUCKET="${GCS_BUCKET:-${GCP_PROJECT_ID}-piu-previews}"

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
  cloudscheduler.googleapis.com \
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

echo "=== Ensuring Artifact Registry remote repo '${GHCR_AR_REPO}' -> https://ghcr.io ==="
if ! gcloud artifacts repositories describe "${GHCR_AR_REPO}" \
  --location="${GCP_REGION}" \
  --project="${GCP_PROJECT_ID}" >/dev/null 2>&1; then
  gcloud artifacts repositories create "${GHCR_AR_REPO}" \
    --repository-format=docker \
    --mode=remote-repository \
    --remote-docker-repo=https://ghcr.io \
    --location="${GCP_REGION}" \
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

echo "=== Storing OAuth, encryption & auto-update secrets in Secret Manager ==="
if [[ -n "${GOOGLE_CLIENT_ID}" ]]; then
  upsert_secret "piu-google-client-id" "${GOOGLE_CLIENT_ID}"
else
  echo "Keeping existing piu-google-client-id in Secret Manager."
fi
if [[ -n "${GOOGLE_CLIENT_SECRET}" ]]; then
  upsert_secret "piu-google-client-secret" "${GOOGLE_CLIENT_SECRET}"
else
  echo "Keeping existing piu-google-client-secret in Secret Manager."
fi

if ! gcloud secrets describe "piu-token-encryption-key" --project="${GCP_PROJECT_ID}" >/dev/null 2>&1; then
  ENC_KEY="$(openssl rand -hex 32)"
  upsert_secret "piu-token-encryption-key" "${ENC_KEY}"
fi

if ! gcloud secrets describe "piu-auto-update-secret" --project="${GCP_PROJECT_ID}" >/dev/null 2>&1; then
  UPD_SECRET="$(openssl rand -hex 32)"
  upsert_secret "piu-auto-update-secret" "${UPD_SECRET}"
fi

# Grant default Cloud Run compute service account access to secrets, Firestore, GCS,
# Artifact Registry (GHCR mirror), and self-service updates via Cloud Run Admin API.
PROJECT_NUM="$(gcloud projects describe "${GCP_PROJECT_ID}" --format='value(projectNumber)')"
RUN_SA="${PROJECT_NUM}-compute@developer.gserviceaccount.com"
for sec in piu-google-client-id piu-google-client-secret piu-token-encryption-key piu-auto-update-secret; do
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
gcloud artifacts repositories add-iam-policy-binding "${GHCR_AR_REPO}" \
  --location="${GCP_REGION}" \
  --member="serviceAccount:${RUN_SA}" \
  --role="roles/artifactregistry.reader" \
  --project="${GCP_PROJECT_ID}" >/dev/null
gcloud projects add-iam-policy-binding "${GCP_PROJECT_ID}" \
  --member="serviceAccount:${RUN_SA}" \
  --role="roles/run.developer" >/dev/null
gcloud iam service-accounts add-iam-policy-binding "${RUN_SA}" \
  --member="serviceAccount:${RUN_SA}" \
  --role="roles/iam.serviceAccountUser" \
  --project="${GCP_PROJECT_ID}" >/dev/null

resolve_latest_tag() {
  local api_url="https://api.github.com/repos/${GITHUB_REPO}/releases/latest"
  local body=""
  body="$(curl -fsSL -H "Accept: application/vnd.github+json" -H "User-Agent: piu-yt-uploader-deploy" "${api_url}" 2>/dev/null || true)"
  if [[ -z "${body}" ]]; then
    return 0
  fi
  local tag=""
  if command -v jq >/dev/null 2>&1; then
    tag="$(printf '%s' "${body}" | jq -r '.tag_name // empty' 2>/dev/null || true)"
  else
    tag="$(printf '%s' "${body}" | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)"
  fi
  if [[ "${tag}" =~ ^v[0-9A-Za-z._-]+$ && "${tag}" != *".."* ]]; then
    printf '%s' "${tag}"
  fi
}

if [[ "${DEPLOY_FROM_SOURCE}" != "true" && -z "${RELEASE_TAG}" ]]; then
  echo "=== Resolving latest GitHub release tag for ${GITHUB_REPO} ==="
  RELEASE_TAG="$(resolve_latest_tag || true)"
  if [[ -n "${RELEASE_TAG}" ]]; then
    echo "Found latest release tag: ${RELEASE_TAG}"
  else
    echo "Could not resolve latest release tag; falling back to building from local source (--source .)."
  fi
fi

DEPLOY_SOURCE_ARGS=(--source .)
if [[ "${DEPLOY_FROM_SOURCE}" != "true" && -n "${RELEASE_TAG}" ]]; then
  if [[ ! "${RELEASE_TAG}" =~ ^v[0-9A-Za-z._-]+$ || "${RELEASE_TAG}" == *".."* ]]; then
    echo "ERROR: Invalid RELEASE_TAG '${RELEASE_TAG}'." >&2
    exit 1
  fi
  GITHUB_REPO_LOWER="$(echo "${GITHUB_REPO}" | tr '[:upper:]' '[:lower:]')"
  IMAGE_URI="${GCP_REGION}-docker.pkg.dev/${GCP_PROJECT_ID}/${GHCR_AR_REPO}/${GITHUB_REPO_LOWER}:${RELEASE_TAG}"
  echo "=== Deploying ${SERVICE_NAME} from GHCR image ${IMAGE_URI} ==="
  DEPLOY_SOURCE_ARGS=(--image "${IMAGE_URI}")
else
  echo "=== Deploying ${SERVICE_NAME} from local source to Cloud Run (${GCP_REGION}) ==="
fi

gcloud run deploy "${SERVICE_NAME}" \
  "${DEPLOY_SOURCE_ARGS[@]}" \
  --region="${GCP_REGION}" \
  --project="${GCP_PROJECT_ID}" \
  --allow-unauthenticated \
  --min-instances=0 \
  --max-instances=3 \
  --memory=256Mi \
  --set-env-vars="^@^STORE_BACKEND=firestore@GCP_PROJECT_ID=${GCP_PROJECT_ID}@GCP_REGION=${GCP_REGION}@GCS_BUCKET=${GCS_BUCKET}@GHCR_AR_REPO=${GHCR_AR_REPO}@GITHUB_REPO=${GITHUB_REPO}@ADMIN_EMAILS=${ADMIN_EMAILS}@TIMEZONE=${TIMEZONE}" \
  --set-secrets="GOOGLE_CLIENT_ID=piu-google-client-id:latest,GOOGLE_CLIENT_SECRET=piu-google-client-secret:latest,ENCRYPTION_KEY_HEX=piu-token-encryption-key:latest,AUTO_UPDATE_SECRET=piu-auto-update-secret:latest"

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
if [[ "${AUTO_UPDATE}" == "true" ]]; then
  echo "  Auto-update:  Enabled (Cloud Scheduler '${SCHED_JOB}' runs daily at 4:00 AM ${TIMEZONE})"
else
  echo "  Auto-update:  Disabled (trigger manually from Admin tab or resume '${SCHED_JOB}')"
fi
echo ""
echo "Next steps:"
echo "  1. Open ${PUBLIC_URL}, sign in with Google, open the Admin tab, and create your first cab to get its cab_token."
echo "  2. Edit cab allowlists anytime in the Admin tab OR directly in Firestore Console (collection: cabs)."
echo "  3. Run scripts/install-agent.ps1 on your Windows OBS PC (or update server_url in piu-yt-agent.exe setup)."
