#!/usr/bin/env bash
set -euo pipefail

# Deploy the stateless PIU Replay Uploader web installer (cmd/installer) to
# your own Google Cloud Run project so other club admins can deploy their own
# instances from a browser with zero local installs and zero Cloud Shell.
#
# Preferred (hermetic mise + fnox + age):
#   mise install
#   mise run installer:deploy
#
# Direct invocation:
#   export GCP_PROJECT_ID="your-host-project"
#   export PUBLIC_BASE_URL="https://piu-yt-installer.example.com"   # optional
#   export GOOGLE_OAUTH_JSON="$HOME/Downloads/client_secret_xxx.json" # optional
#   bash deploy/deploy-installer.sh

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
# shellcheck source=deploy/oauth-setup.sh
source "${SCRIPT_DIR}/oauth-setup.sh"

# Keep gcloud state hermetic to the repo unless explicitly overridden.
export CLOUDSDK_CONFIG="${CLOUDSDK_CONFIG:-${REPO_ROOT}/.gcloud}"
mkdir -p "${CLOUDSDK_CONFIG}"

if [[ -n "${GOOGLE_APPLICATION_CREDENTIALS:-}" && -f "${GOOGLE_APPLICATION_CREDENTIALS}" ]]; then
  echo "=== Using hermetic gcloud credentials from GOOGLE_APPLICATION_CREDENTIALS ==="
  export CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE="${GOOGLE_APPLICATION_CREDENTIALS}"
  export CLOUDSDK_CORE_DISABLE_PROMPTS=1
fi
if [[ "${CI:-}" == "true" || ! -t 0 ]]; then
  export CLOUDSDK_CORE_DISABLE_PROMPTS=1
fi

trim() {
  local s="$1"
  s="${s#"${s%%[![:space:]]*}"}"
  s="${s%"${s##*[![:space:]]}"}"
  printf '%s' "${s}"
}

GCP_PROJECT_ID="$(trim "${GCP_PROJECT_ID:-${INSTALLER_GCP_PROJECT_ID:-}}")"
GCP_REGION="$(trim "${GCP_REGION:-${INSTALLER_GCP_REGION:-us-central1}}")"
SERVICE_NAME="$(trim "${SERVICE_NAME:-${INSTALLER_SERVICE_NAME:-piu-yt-installer}}")"
PUBLIC_BASE_URL="$(trim "${PUBLIC_BASE_URL:-${INSTALLER_PUBLIC_BASE_URL:-}}")"
INSTALLER_DOMAIN="$(trim "${INSTALLER_DOMAIN:-}")"
GITHUB_REPO="$(trim "${GITHUB_REPO:-kevinmost/piu-yt-uploader}")"
GOOGLE_CLIENT_ID="$(trim "${GOOGLE_CLIENT_ID:-${INSTALLER_GOOGLE_CLIENT_ID:-}}")"
GOOGLE_CLIENT_SECRET="$(trim "${GOOGLE_CLIENT_SECRET:-${INSTALLER_GOOGLE_CLIENT_SECRET:-}}")"

PUBLIC_BASE_URL="${PUBLIC_BASE_URL%/}"
INSTALLER_DOMAIN="${INSTALLER_DOMAIN#https://}"
INSTALLER_DOMAIN="${INSTALLER_DOMAIN#http://}"
INSTALLER_DOMAIN="${INSTALLER_DOMAIN%/}"

if [[ -z "${INSTALLER_DOMAIN}" && -n "${PUBLIC_BASE_URL}" ]]; then
  host="${PUBLIC_BASE_URL#https://}"
  host="${host#http://}"
  host="${host%%/*}"
  host="${host%%:*}"
  if [[ -n "${host}" && "${host}" != "localhost" && "${host}" != "127.0.0.1" && "${host}" != *.run.app ]]; then
    INSTALLER_DOMAIN="${host}"
  fi
fi

if [[ -z "${GCP_PROJECT_ID}" && -t 0 ]]; then
  default_proj="$(gcloud config get-value project 2>/dev/null || true)"
  if [[ "${default_proj}" == "(unset)" ]]; then default_proj=""; fi
  read -rp "Host GCP Project ID [${default_proj}]: " input_proj
  GCP_PROJECT_ID="$(trim "${input_proj:-${default_proj}}")"
fi
: "${GCP_PROJECT_ID:?Set INSTALLER_GCP_PROJECT_ID (via fnox) or GCP_PROJECT_ID}"

TMP_CB=""
cleanup() {
  if [[ -n "${TMP_CB}" ]]; then
    rm -f "${TMP_CB}"
  fi
}
trap cleanup EXIT

echo "=== Enabling APIs on host project ${GCP_PROJECT_ID} ==="
gcloud services enable \
  run.googleapis.com \
  cloudbuild.googleapis.com \
  artifactregistry.googleapis.com \
  secretmanager.googleapis.com \
  cloudresourcemanager.googleapis.com \
  cloudbilling.googleapis.com \
  --project="${GCP_PROJECT_ID}"

PROJECT_NUM="$(gcloud projects describe "${GCP_PROJECT_ID}" --format='value(projectNumber)')"
RUN_SA="${PROJECT_NUM}-compute@developer.gserviceaccount.com"

BUILD_VERSION="$(git -C "${REPO_ROOT}" describe --tags --always --dirty 2>/dev/null || echo dev)"

echo "=== Building & deploying ${SERVICE_NAME} (${BUILD_VERSION}) from Dockerfile.installer ==="
STAGING_IMAGE="${GCP_REGION}-docker.pkg.dev/${GCP_PROJECT_ID}/cloud-run-source-deploy/${SERVICE_NAME}:latest"
if ! gcloud artifacts repositories describe cloud-run-source-deploy \
  --location="${GCP_REGION}" --project="${GCP_PROJECT_ID}" >/dev/null 2>&1; then
  gcloud artifacts repositories create cloud-run-source-deploy \
    --repository-format=docker \
    --location="${GCP_REGION}" \
    --project="${GCP_PROJECT_ID}"
fi

TMP_CB="$(mktemp)"
cat > "${TMP_CB}" <<EOF
steps:
  - name: 'gcr.io/cloud-builders/docker'
    args: ['build', '-f', 'Dockerfile.installer', '--build-arg', 'VERSION=${BUILD_VERSION}', '-t', '${STAGING_IMAGE}', '.']
images:
  - '${STAGING_IMAGE}'
EOF
gcloud builds submit "${REPO_ROOT}" --config="${TMP_CB}" --project="${GCP_PROJECT_ID}"

gcloud run deploy "${SERVICE_NAME}" \
  --image="${STAGING_IMAGE}" \
  --region="${GCP_REGION}" \
  --project="${GCP_PROJECT_ID}" \
  --allow-unauthenticated \
  --min-instances=0 \
  --max-instances=2 \
  --memory=128Mi \
  --set-env-vars="^@^DEFAULT_REGION=${GCP_REGION}@GITHUB_REPO=${GITHUB_REPO}"

SERVICE_URL="$(gcloud run services describe "${SERVICE_NAME}" \
  --region="${GCP_REGION}" \
  --project="${GCP_PROJECT_ID}" \
  --format='value(status.url)')"

if [[ -n "${PUBLIC_BASE_URL}" ]]; then
  PUBLIC_URL="${PUBLIC_BASE_URL}"
elif [[ -n "${INSTALLER_DOMAIN}" ]]; then
  PUBLIC_URL="https://${INSTALLER_DOMAIN}"
else
  PUBLIC_URL="${SERVICE_URL}"
fi

CID="${GOOGLE_CLIENT_ID}"
CSEC="${GOOGLE_CLIENT_SECRET}"
if [[ -n "${GOOGLE_OAUTH_JSON:-}" ]]; then
  oauth_parse_json_file_or_string "${GOOGLE_OAUTH_JSON}"
  CID="${PARSED_CLIENT_ID}"
  CSEC="${PARSED_CLIENT_SECRET}"
fi

HAS_CID=false
HAS_CSEC=false
if oauth_secret_exists "${GCP_PROJECT_ID}" "piu-installer-google-client-id"; then HAS_CID=true; fi
if oauth_secret_exists "${GCP_PROJECT_ID}" "piu-installer-google-client-secret"; then HAS_CSEC=true; fi
READY=false
if [[ "${HAS_CID}" == "true" && "${HAS_CSEC}" == "true" ]]; then READY=true; fi

if [[ ( -z "${CID}" || -z "${CSEC}" ) && "${READY}" != "true" ]]; then
  echo ""
  echo "========================================================================"
  echo "  One-time Installer OAuth Setup"
  echo "========================================================================"
  echo "  1. Consent screen (add scopes: openid, email, profile,"
  echo "     https://www.googleapis.com/auth/cloud-platform):"
  echo "     https://console.cloud.google.com/auth/overview?project=${GCP_PROJECT_ID}"
  echo "  2. Create an OAuth 2.0 Web Client with:"
  echo "     https://console.cloud.google.com/auth/clients/create?project=${GCP_PROJECT_ID}"
  echo "     Authorized JavaScript origin: ${PUBLIC_URL}"
  echo "     Authorized redirect URI:      ${PUBLIC_URL}/auth/google/callback"
  echo "  3. Store them encrypted with fnox (recommended):"
  echo "     mise run fnox:store-gcloud-api-credentials"
  echo "========================================================================"
  if [[ -t 0 && "${CI:-}" != "true" ]]; then
    read -rp "Paste OAuth Client ID or client_secret_*.json path (Enter to finish later): " ans || true
    if [[ -n "${ans}" ]]; then
      if oauth_parse_json_file_or_string "${ans}"; then
        CID="${PARSED_CLIENT_ID}"
        CSEC="${PARSED_CLIENT_SECRET}"
      else
        CID="${ans}"
        read -rsp "Paste OAuth Client Secret: " CSEC || true
        echo ""
      fi
    fi
  fi
fi

if [[ -n "${CID}" && -n "${CSEC}" ]]; then
  echo "=== Syncing installer OAuth credentials to Secret Manager ==="
  oauth_upsert_secret "${GCP_PROJECT_ID}" "piu-installer-google-client-id" "${CID}" "${RUN_SA}"
  oauth_upsert_secret "${GCP_PROJECT_ID}" "piu-installer-google-client-secret" "${CSEC}" "${RUN_SA}"
  READY=true
fi

UPDATE_ARGS=(--update-env-vars="PUBLIC_BASE_URL=${PUBLIC_URL}")
if [[ "${READY}" == "true" ]]; then
  UPDATE_ARGS+=(--set-secrets="GOOGLE_CLIENT_ID=piu-installer-google-client-id:latest,GOOGLE_CLIENT_SECRET=piu-installer-google-client-secret:latest")
fi
gcloud run services update "${SERVICE_NAME}" \
  --region="${GCP_REGION}" \
  --project="${GCP_PROJECT_ID}" \
  "${UPDATE_ARGS[@]}"

ROOT_DOMAIN=""
if [[ -n "${INSTALLER_DOMAIN}" ]]; then
  ROOT_DOMAIN="$(awk -F. '{if (NF>=2) print $(NF-1)"."$NF; else print $0}' <<< "${INSTALLER_DOMAIN}")"
  echo "=== Ensuring Cloud Run domain mapping for ${INSTALLER_DOMAIN} ==="
  if gcloud beta run domain-mappings describe \
    --domain="${INSTALLER_DOMAIN}" \
    --region="${GCP_REGION}" \
    --project="${GCP_PROJECT_ID}" >/dev/null 2>&1; then
    echo "Domain mapping for ${INSTALLER_DOMAIN} already exists."
  else
    if ! gcloud beta run domain-mappings create \
      --service="${SERVICE_NAME}" \
      --domain="${INSTALLER_DOMAIN}" \
      --region="${GCP_REGION}" \
      --project="${GCP_PROJECT_ID}"; then
      echo ""
      echo "WARNING: Could not create Cloud Run domain mapping for ${INSTALLER_DOMAIN}."
      echo "         If ${ROOT_DOMAIN} is not verified with Google yet, verify ownership once with:"
      echo "           gcloud domains verify ${ROOT_DOMAIN}"
      echo "         When deploying via a service account, either add the service account as a"
      echo "         verified owner of ${ROOT_DOMAIN} in Google Search Console, or run this"
      echo "         one-time command as your signed-in user account:"
      echo "           mise x -- gcloud beta run domain-mappings create --service=${SERVICE_NAME} --domain=${INSTALLER_DOMAIN} --region=${GCP_REGION} --project=${GCP_PROJECT_ID}"
      echo "         Then re-run mise run installer:deploy."
    fi
  fi
fi

echo ""
echo "Installer deployed!"
echo "  Live URL:      ${PUBLIC_URL}"
echo "  Cloud Run URL: ${SERVICE_URL}"
echo "  Callback URL:  ${PUBLIC_URL}/auth/google/callback"
if [[ -n "${INSTALLER_DOMAIN}" ]]; then
  if [[ "${INSTALLER_DOMAIN}" == "${ROOT_DOMAIN}" ]]; then
    DNS_NAME="@"
  else
    DNS_NAME="${INSTALLER_DOMAIN%.${ROOT_DOMAIN}}"
  fi
  echo ""
  echo "  DNS Record to configure at your DNS provider:"
  echo "    Type:   CNAME"
  echo "    Name:   ${DNS_NAME}  (for ${INSTALLER_DOMAIN})"
  echo "    Target: ghs.googlehosted.com"
  echo "    Cloudflare: set Proxy Status to DNS Only (Gray Cloud) so Google can issue TLS."
fi
if [[ "${READY}" != "true" ]]; then
  echo ""
  echo "Next steps (OAuth pending):"
  echo "  1. Run: mise run fnox:store-gcloud-api-credentials"
  echo "  2. Re-run: mise run installer:deploy"
fi
