#!/usr/bin/env bash
set -euo pipefail

# Guided setup for Stream Cab's shared Google OAuth 2.0 Web Client.
# Prints project-scoped Google Auth Platform links, required scopes, branding
# URLs, and exact callback URI, reads either a downloaded client_secret_*.json
# file or pasted credentials, and encrypts them into fnox via stdin.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
cd "${REPO_ROOT}"

export CLOUDSDK_CONFIG="${CLOUDSDK_CONFIG:-${REPO_ROOT}/.gcloud}"
export CLOUDSDK_COMPONENT_MANAGER_DISABLE_UPDATE_CHECK="true"
unset GOOGLE_APPLICATION_CREDENTIALS \
  CLOUDSDK_ACTIVE_CONFIG_NAME \
  CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE \
  CLOUDSDK_CORE_ACCOUNT \
  CLOUDSDK_CORE_PROJECT \
  CLOUDSDK_CORE_QUOTA_PROJECT \
  CLOUDSDK_AUTH_IMPERSONATE_SERVICE_ACCOUNT \
  CLOUDSDK_PYTHON

PROJECT_ID="${HUB_GCP_PROJECT_ID:-}"
REGION="${HUB_GCP_REGION:-us-central1}"
SERVICE_NAME="${HUB_SERVICE_NAME:-stream-cab-hub}"
BASE_URL="${HUB_BASE_URL:-}"
BASE_URL="${BASE_URL%/}"

if [ -z "${PROJECT_ID}" ]; then
  echo "ERROR: HUB_GCP_PROJECT_ID is not set." >&2
  echo "       Run: fnox set HUB_GCP_PROJECT_ID" >&2
  exit 1
fi
if [ -z "${BASE_URL}" ]; then
  BASE_URL="$(gcloud run services describe "${SERVICE_NAME}" \
    --region="${REGION}" \
    --project="${PROJECT_ID}" \
    --format='value(status.url)' 2>/dev/null || true)"
  BASE_URL="${BASE_URL%/}"
fi
if [ -z "${BASE_URL}" ]; then
  echo "ERROR: HUB_BASE_URL is not set and Cloud Run service '${SERVICE_NAME}' is not deployed yet." >&2
  echo "       Either set a custom domain with:" >&2
  echo "         fnox set HUB_BASE_URL   (e.g. https://example.com)" >&2
  echo "       Or deploy first on *.run.app with:" >&2
  echo "         mise run deploy" >&2
  echo "       Then re-run 'mise run fnox:store-gcloud-api-credentials' and 'mise run deploy'." >&2
  exit 1
fi

CALLBACK_URL="${BASE_URL}/auth/google/callback"

cat <<EOF
=== Stream Cab — Google OAuth Setup ===

Project: ${PROJECT_ID}

1. Open Google Auth Platform overview & configure the consent screen (if not done yet):
   https://console.cloud.google.com/auth/overview?project=${PROJECT_ID}

   Branding links:
     - Application home page:           ${BASE_URL}
     - Application privacy policy link: ${BASE_URL}/privacy
     - Application terms of service:    ${BASE_URL}/terms

   Data Access scopes (add ONLY these two — do NOT add email or profile; zero Google PII is requested):
     - openid
     - https://www.googleapis.com/auth/youtube.upload

2. Publish App on the Audience screen:
   https://console.cloud.google.com/auth/audience?project=${PROJECT_ID}

   - Click "Publish App" and confirm so your app is "In production".
     Leaving the app in "Testing" blocks players with Error 403: access_denied.
   - Optional (recommended for public instances): complete Google's free
     Sensitive Scope verification for youtube.upload to remove the 100-user cap,
     skip the unverified-app warning screen, and enable YouTube Brand Accounts.

3. Create an OAuth 2.0 Web application client:
   https://console.cloud.google.com/auth/clients/create?project=${PROJECT_ID}

   Application type: Web application
   Authorized JavaScript origins:
     ${BASE_URL}
   Authorized redirect URIs:
     ${CALLBACK_URL}

EOF

if [ ! -t 0 ]; then
  echo "ERROR: Interactive input required to enter OAuth credentials." >&2
  exit 1
fi

CLIENT_ID=""
CLIENT_SECRET=""

read -r -p "Path to downloaded client_secret_*.json (leave blank to paste ID & secret): " JSON_PATH
if [ -n "${JSON_PATH}" ]; then
  # Expand leading ~ safely.
  JSON_PATH="${JSON_PATH/#\~/${HOME}}"
  if [ ! -f "${JSON_PATH}" ]; then
    echo "ERROR: File not found: ${JSON_PATH}" >&2
    exit 1
  fi
  if command -v jq >/dev/null 2>&1; then
    CLIENT_ID="$(jq -r '(.web.client_id // .installed.client_id // .client_id // empty)' "${JSON_PATH}")"
    CLIENT_SECRET="$(jq -r '(.web.client_secret // .installed.client_secret // .client_secret // empty)' "${JSON_PATH}")"
  elif command -v python3 >/dev/null 2>&1; then
    read -r CLIENT_ID CLIENT_SECRET < <(python3 -c '
import json, sys
with open(sys.argv[1], "r", encoding="utf-8") as f:
    doc = json.load(f)
block = doc.get("web") or doc.get("installed") or doc
print(block.get("client_id", ""), block.get("client_secret", ""))
' "${JSON_PATH}")
  else
    echo "ERROR: Neither jq nor python3 is available to parse ${JSON_PATH}." >&2
    exit 1
  fi
else
  read -r -p "OAuth Client ID: " CLIENT_ID
  read -r -s -p "OAuth Client Secret (hidden): " CLIENT_SECRET
  echo ""
fi

CLIENT_ID="$(printf '%s' "${CLIENT_ID}" | tr -d '[:space:]')"
CLIENT_SECRET="$(printf '%s' "${CLIENT_SECRET}" | tr -d '[:space:]')"

if [ -z "${CLIENT_ID}" ] || [ -z "${CLIENT_SECRET}" ]; then
  echo "ERROR: Both client ID and client secret are required." >&2
  exit 1
fi

echo "==> Encrypting HUB_GOOGLE_CLIENT_ID into fnox..."
printf '%s' "${CLIENT_ID}" | fnox set HUB_GOOGLE_CLIENT_ID

echo "==> Encrypting HUB_GOOGLE_CLIENT_SECRET into fnox..."
printf '%s' "${CLIENT_SECRET}" | fnox set HUB_GOOGLE_CLIENT_SECRET

echo ""
echo "Done! Shared Google OAuth credentials are encrypted in fnox."
echo "Next step: mise run deploy"
