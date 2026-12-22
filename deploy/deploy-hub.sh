#!/usr/bin/env bash
set -euo pipefail

# Deploys the Stream Cab Hub (cmd/hub) to Google Cloud Run using hermetic
# gcloud config and secrets injected via `fnox exec`.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
cd "${REPO_ROOT}"

export CLOUDSDK_CONFIG="${CLOUDSDK_CONFIG:-${REPO_ROOT}/.gcloud}"
export CLOUDSDK_COMPONENT_MANAGER_DISABLE_UPDATE_CHECK="true"
export CLOUDSDK_ACTIVE_CONFIG_NAME="default"
unset CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE \
  CLOUDSDK_CORE_ACCOUNT \
  CLOUDSDK_CORE_PROJECT \
  CLOUDSDK_CORE_QUOTA_PROJECT \
  CLOUDSDK_AUTH_IMPERSONATE_SERVICE_ACCOUNT \
  CLOUDSDK_PYTHON

USING_SA=false
ACTIVE_SA_EMAIL=""
if [ "${CI:-}" = "true" ] && [ -n "${GOOGLE_APPLICATION_CREDENTIALS:-}" ] && [ -f "${GOOGLE_APPLICATION_CREDENTIALS}" ]; then
  USING_SA=true
  CRED_TYPE=""
  if command -v jq >/dev/null 2>&1; then
    CRED_TYPE="$(jq -r '.type // empty' "${GOOGLE_APPLICATION_CREDENTIALS}" 2>/dev/null || true)"
    ACTIVE_SA_EMAIL="${HUB_DEPLOYER_SA:-$(jq -r '.client_email // empty' "${GOOGLE_APPLICATION_CREDENTIALS}" 2>/dev/null || true)}"
  else
    ACTIVE_SA_EMAIL="${HUB_DEPLOYER_SA:-}"
  fi
  if [ "${CRED_TYPE}" = "external_account" ]; then
    gcloud auth login --cred-file="${GOOGLE_APPLICATION_CREDENTIALS}" --quiet >/dev/null
  else
    export CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE="${GOOGLE_APPLICATION_CREDENTIALS}"
  fi
else
  unset GOOGLE_APPLICATION_CREDENTIALS
fi

PROJECT_ID="${HUB_GCP_PROJECT_ID:?Set HUB_GCP_PROJECT_ID in fnox.toml}"
REGION="${HUB_GCP_REGION:-us-central1}"
SERVICE_NAME="${HUB_SERVICE_NAME:-stream-cab-hub}"
GITHUB_REPO="${GITHUB_REPO:-kevinmost/stream-cab}"
HUB_ADMIN_EMAILS="${HUB_ADMIN_EMAILS:-}"
AR_REPO="cloud-run-source-deploy"
IMAGE_URI="${REGION}-docker.pkg.dev/${PROJECT_ID}/${AR_REPO}/${SERVICE_NAME}:latest"

USERS_BASE_URL="${HUB_USERS_BASE_URL:-}"
ADMIN_BASE_URL="${HUB_ADMIN_BASE_URL:-}"
USERS_BASE_URL="${USERS_BASE_URL%/}"
ADMIN_BASE_URL="${ADMIN_BASE_URL%/}"

if [ -z "${USERS_BASE_URL}" ] && [ -n "${ADMIN_BASE_URL}" ]; then
  USERS_BASE_URL="${ADMIN_BASE_URL}"
elif [ -z "${ADMIN_BASE_URL}" ] && [ -n "${USERS_BASE_URL}" ]; then
  ADMIN_BASE_URL="${USERS_BASE_URL}"
fi

ACTIVE_ACCOUNT="$(gcloud auth list --filter=status:ACTIVE --format='value(account)' 2>/dev/null || true)"
if [ "${USING_SA}" != "true" ] && [ -z "${ACTIVE_ACCOUNT}" ]; then
  echo "ERROR: No active gcloud account found in ${CLOUDSDK_CONFIG}." >&2
  echo "       Run 'mise run gcloud:auth' first." >&2
  exit 1
fi
echo "==> Active gcloud account: ${ACTIVE_ACCOUNT:-none}"
echo "==> Enabling required host APIs on ${PROJECT_ID}..."
gcloud services enable \
  run.googleapis.com \
  cloudbuild.googleapis.com \
  artifactregistry.googleapis.com \
  secretmanager.googleapis.com \
  cloudresourcemanager.googleapis.com \
  cloudbilling.googleapis.com \
  firestore.googleapis.com \
  --project="${PROJECT_ID}"

echo "==> Ensuring Artifact Registry repository ${AR_REPO} exists in ${REGION}..."
if gcloud artifacts repositories describe "${AR_REPO}" \
  --location="${REGION}" \
  --project="${PROJECT_ID}" >/dev/null 2>&1; then
  echo "    Repository already exists."
else
  gcloud artifacts repositories create "${AR_REPO}" \
    --repository-format=docker \
    --location="${REGION}" \
    --description="Docker images for Cloud Run deployments" \
    --project="${PROJECT_ID}"
fi

VERSION="$(git rev-parse --short HEAD 2>/dev/null || echo dev)"
BUILD_CFG="$(mktemp)"
cleanup() {
  rm -f "${BUILD_CFG}"
}
trap cleanup EXIT

cat > "${BUILD_CFG}" <<EOF
steps:
  - name: "gcr.io/cloud-builders/docker"
    args:
      - "build"
      - "-f"
      - "Dockerfile.hub"
      - "--build-arg"
      - "VERSION=${VERSION}"
      - "-t"
      - "${IMAGE_URI}"
      - "."
images:
  - "${IMAGE_URI}"
EOF

echo "==> Building ${IMAGE_URI} via Cloud Build (Dockerfile.hub)..."
gcloud builds submit "${REPO_ROOT}" \
  --config="${BUILD_CFG}" \
  --project="${PROJECT_ID}" \
  --quiet

PROJECT_NUM="$(gcloud projects describe "${PROJECT_ID}" --format='value(projectNumber)')"
RUN_SA="${PROJECT_NUM}-compute@developer.gserviceaccount.com"

SECRET_CLIENT_ID="stream-cab-hub-google-client-id"
SECRET_CLIENT_SECRET="stream-cab-hub-google-client-secret"

upsert_secret() {
  local name="$1"
  local value="$2"
  if ! gcloud secrets describe "${name}" --project="${PROJECT_ID}" >/dev/null 2>&1; then
    gcloud secrets create "${name}" \
      --replication-policy=automatic \
      --project="${PROJECT_ID}" \
      --quiet
  fi
  printf '%s' "${value}" | gcloud secrets versions add "${name}" \
    --data-file=- \
    --project="${PROJECT_ID}" \
    --quiet
  gcloud secrets add-iam-policy-binding "${name}" \
    --member="serviceAccount:${RUN_SA}" \
    --role="roles/secretmanager.secretAccessor" \
    --condition=None \
    --project="${PROJECT_ID}" \
    --quiet >/dev/null
}

SECRET_ARGS=()
if [ -n "${HUB_GOOGLE_CLIENT_ID:-}" ] && [ -n "${HUB_GOOGLE_CLIENT_SECRET:-}" ]; then
  echo "==> Syncing Hub Google OAuth secrets to Secret Manager..."
  upsert_secret "${SECRET_CLIENT_ID}" "${HUB_GOOGLE_CLIENT_ID}"
  upsert_secret "${SECRET_CLIENT_SECRET}" "${HUB_GOOGLE_CLIENT_SECRET}"
  SECRET_ARGS+=(--set-secrets="GOOGLE_CLIENT_ID=${SECRET_CLIENT_ID}:latest,GOOGLE_CLIENT_SECRET=${SECRET_CLIENT_SECRET}:latest")
else
  echo "WARN: HUB_GOOGLE_CLIENT_ID / HUB_GOOGLE_CLIENT_SECRET not set; deploying without OAuth secrets." >&2
  echo "      Run 'mise run fnox:store-gcloud-api-credentials' and re-run 'mise run hub:deploy'." >&2
fi

ENV_PAIRS=(
  "HOST_GCP_PROJECT_ID=${PROJECT_ID}"
  "DEFAULT_REGION=${REGION}"
  "GITHUB_REPO=${GITHUB_REPO}"
  "HUB_ADMIN_EMAILS=${HUB_ADMIN_EMAILS}"
)
if [ -n "${USERS_BASE_URL}" ]; then
  ENV_PAIRS+=("USERS_BASE_URL=${USERS_BASE_URL}")
fi
if [ -n "${ADMIN_BASE_URL}" ]; then
  ENV_PAIRS+=("ADMIN_BASE_URL=${ADMIN_BASE_URL}")
fi

# Join with '|' using gcloud's custom delimiter syntax (^|^) so commas in
# HUB_ADMIN_EMAILS are preserved verbatim.
ENV_JOINED="^|^$(IFS='|'; echo "${ENV_PAIRS[*]}")"

echo "==> Deploying Cloud Run service ${SERVICE_NAME} in ${REGION}..."
gcloud run deploy "${SERVICE_NAME}" \
  --image="${IMAGE_URI}" \
  --region="${REGION}" \
  --project="${PROJECT_ID}" \
  --platform=managed \
  --allow-unauthenticated \
  --min-instances=0 \
  --max-instances=2 \
  --memory=128Mi \
  --set-env-vars="${ENV_JOINED}" \
  ${SECRET_ARGS[@]+"${SECRET_ARGS[@]}"} \
  --quiet

RUN_URL="$(gcloud run services describe "${SERVICE_NAME}" \
  --region="${REGION}" \
  --project="${PROJECT_ID}" \
  --format='value(status.url)')"
echo ""
echo "==> Deployed: ${RUN_URL}"

extract_host() {
  local raw="$1"
  raw="${raw#https://}"
  raw="${raw#http://}"
  raw="${raw%%/*}"
  raw="${raw%%:*}"
  printf '%s' "${raw}"
}

is_apex_domain() {
  local host="$1"
  local dots
  dots="$(printf '%s' "${host}" | tr -cd '.' | wc -c | tr -d '[:space:]')"
  [ "${dots}" -eq 1 ]
}

USERS_DOMAIN=""
ADMIN_DOMAIN=""
[ -n "${USERS_BASE_URL}" ] && USERS_DOMAIN="$(extract_host "${USERS_BASE_URL}")"
[ -n "${ADMIN_BASE_URL}" ] && ADMIN_DOMAIN="$(extract_host "${ADMIN_BASE_URL}")"

check_or_map_domain() {
  local label="$1"
  local domain="$2"
  if [ -z "${domain}" ] || [[ "${domain}" == *.run.app ]] || [ "${domain}" = "localhost" ] || [ "${domain}" = "127.0.0.1" ]; then
    return 0
  fi

  echo ""
  echo "==> Checking Cloud Run domain mapping for ${label}: ${domain}"
  if gcloud beta run domain-mappings describe \
    --domain="${domain}" \
    --region="${REGION}" \
    --project="${PROJECT_ID}" >/dev/null 2>&1; then
    echo "    Domain mapping already exists for ${domain}."
  else
    if gcloud beta run domain-mappings create \
      --service="${SERVICE_NAME}" \
      --domain="${domain}" \
      --region="${REGION}" \
      --project="${PROJECT_ID}" \
      --quiet 2>&1; then
      echo "    Created domain mapping for ${domain}."
    else
      echo "    Could not create domain mapping automatically for ${domain}."
      if [ "${USING_SA}" = "true" ]; then
        echo "    (Running as service account${ACTIVE_SA_EMAIL:+ ${ACTIVE_SA_EMAIL}}; Google Search Console domain verification requires your personal Google account.)"
        echo "    Run this one-time command with your personal account:"
        echo "      mise x -- gcloud beta run domain-mappings create --service=\"${SERVICE_NAME}\" --domain=\"${domain}\" --region=\"${REGION}\" --project=\"${PROJECT_ID}\""
      else
        echo "    Verify ownership of the root domain in Google Search Console or run:"
        echo "      mise x -- gcloud domains verify <root-domain>"
        echo "    Then re-run:"
        echo "      mise x -- gcloud beta run domain-mappings create --service=\"${SERVICE_NAME}\" --domain=\"${domain}\" --region=\"${REGION}\" --project=\"${PROJECT_ID}\""
      fi
    fi
  fi

  if is_apex_domain "${domain}"; then
    cat <<EOF
    DNS records for apex domain (${domain}):
      Fetch the exact 4 A + 4 AAAA records assigned to your mapping:
        mise x -- gcloud beta run domain-mappings describe --domain="${domain}" --region="${REGION}" --project="${PROJECT_ID}" --format="yaml(status.resourceRecords)"
      Add all returned A and AAAA records at your DNS provider.
      Cloudflare users: set Proxy Status to DNS Only (Gray Cloud) during TLS cert provisioning.
EOF
  else
    local sub="${domain%%.*}"
    cat <<EOF
    DNS record for subdomain (${domain}):
      Type:  CNAME
      Name:  ${sub}
      Value: ghs.googlehosted.com
      Cloudflare users: set Proxy Status to DNS Only (Gray Cloud) during TLS cert provisioning.
      (If you later enable Orange Cloud proxying, set Cloudflare SSL/TLS mode to Full (strict).)
EOF
  fi
}

check_or_map_domain "USERS_DOMAIN" "${USERS_DOMAIN}"
if [ "${ADMIN_DOMAIN}" != "${USERS_DOMAIN}" ]; then
  check_or_map_domain "ADMIN_DOMAIN" "${ADMIN_DOMAIN}"
fi

if [ -n "${ADMIN_BASE_URL}" ]; then
  echo ""
  echo "OAuth Authorized redirect URI for ${SERVICE_NAME}:"
  echo "  ${ADMIN_BASE_URL}/auth/google/callback"
fi
