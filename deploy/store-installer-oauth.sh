#!/usr/bin/env bash
set -euo pipefail

# Guided helper that prints project-scoped Google Auth Platform instructions
# (with exact origin/redirect URIs interpolated from fnox/env), interactively
# accepts either a Client ID + Secret or a downloaded client_secret_*.json file,
# and encrypts both values directly into fnox.toml via stdin.
#
# Run via mise:
#   mise run fnox:store-gcloud-api-credentials

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
# shellcheck source=deploy/oauth-setup.sh
source "${SCRIPT_DIR}/oauth-setup.sh"

export CLOUDSDK_CONFIG="${CLOUDSDK_CONFIG:-${REPO_ROOT}/.gcloud}"
if [[ -n "${GOOGLE_APPLICATION_CREDENTIALS:-}" && -f "${GOOGLE_APPLICATION_CREDENTIALS}" ]]; then
  export CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE="${GOOGLE_APPLICATION_CREDENTIALS}"
fi

trim() {
  local s="$1"
  s="${s#"${s%%[![:space:]]*}"}"
  s="${s%"${s##*[![:space:]]}"}"
  printf '%s' "${s}"
}

strip_quotes() {
  local s="$1"
  if [[ "${s}" == \"*\" && "${s}" == *\" ]]; then
    s="${s#\"}"
    s="${s%\"}"
  elif [[ "${s}" == \'*\' && "${s}" == *\' ]]; then
    s="${s#\'}"
    s="${s%\'}"
  fi
  printf '%s' "${s}"
}

has_age_recipient() {
  local f
  for f in "${REPO_ROOT}/fnox.toml" "${REPO_ROOT}/fnox.local.toml"; do
    if [[ -f "${f}" ]] && grep -Ev '^[[:space:]]*#' "${f}" | grep -Eq '"(age1|ssh-)'; then
      return 0
    fi
  done
  return 1
}

if ! has_age_recipient; then
  echo "ERROR: No age recipient found in fnox.toml or fnox.local.toml." >&2
  echo "       Run 'mise run secrets:keygen' first, then paste the printed public key" >&2
  echo "       into [providers.age].recipients in fnox.toml." >&2
  exit 1
fi

PROJECT_ID="$(trim "${INSTALLER_GCP_PROJECT_ID:-${GCP_PROJECT_ID:-}}")"
GCP_REGION="$(trim "${INSTALLER_GCP_REGION:-${GCP_REGION:-us-central1}}")"
SERVICE_NAME="$(trim "${INSTALLER_SERVICE_NAME:-${SERVICE_NAME:-piu-yt-installer}}")"
PUBLIC_URL="$(trim "${INSTALLER_PUBLIC_BASE_URL:-${PUBLIC_BASE_URL:-}}")"

if [[ -z "${PROJECT_ID}" ]]; then
  default_proj=""
  if command -v gcloud >/dev/null 2>&1; then
    default_proj="$(trim "$(gcloud config get-value project 2>/dev/null || true)")"
    if [[ "${default_proj}" == "(unset)" ]]; then default_proj=""; fi
  fi
  if [[ ! -t 0 ]]; then
    echo "ERROR: INSTALLER_GCP_PROJECT_ID is not set." >&2
    exit 1
  fi
  while [[ -z "${PROJECT_ID}" ]]; do
    if [[ -n "${default_proj}" ]]; then
      read -rp "Host GCP Project ID [${default_proj}]: " input_proj || true
      PROJECT_ID="$(trim "${input_proj:-${default_proj}}")"
    else
      read -rp "Host GCP Project ID: " input_proj || true
      PROJECT_ID="$(trim "${input_proj:-}")"
    fi
    if [[ -z "${PROJECT_ID}" ]]; then
      echo "  Project ID is required."
    fi
  done
  printf '%s' "${PROJECT_ID}" | (cd "${REPO_ROOT}" && fnox set INSTALLER_GCP_PROJECT_ID)
fi

if [[ -z "${PUBLIC_URL}" ]]; then
  default_url=""
  if command -v gcloud >/dev/null 2>&1; then
    default_url="$(trim "$(gcloud run services describe "${SERVICE_NAME}" \
      --region="${GCP_REGION}" \
      --project="${PROJECT_ID}" \
      --format='value(status.url)' 2>/dev/null || true)")"
  fi
  if [[ ! -t 0 && -z "${default_url}" ]]; then
    echo "ERROR: INSTALLER_PUBLIC_BASE_URL is not set." >&2
    exit 1
  fi
  if [[ -n "${default_url}" ]]; then
    read -rp "Installer Public Base URL [${default_url}]: " input_url || true
    PUBLIC_URL="$(trim "${input_url:-${default_url}}")"
  else
    read -rp "Installer Public Base URL (e.g. https://piu-yt-installer.example.com; blank to deploy first): " input_url || true
    PUBLIC_URL="$(trim "${input_url:-}")"
  fi
  if [[ -z "${PUBLIC_URL}" ]]; then
    echo ""
    echo "No URL set yet. Run 'mise run installer:deploy' first to get a *.run.app URL,"
    echo "then re-run 'mise run fnox:store-gcloud-api-credentials'."
    exit 0
  fi
  if [[ "${PUBLIC_URL}" != http://* && "${PUBLIC_URL}" != https://* ]]; then
    PUBLIC_URL="https://${PUBLIC_URL}"
  fi
  PUBLIC_URL="${PUBLIC_URL%/}"
  printf '%s' "${PUBLIC_URL}" | (cd "${REPO_ROOT}" && fnox set INSTALLER_PUBLIC_BASE_URL)
else
  if [[ "${PUBLIC_URL}" != http://* && "${PUBLIC_URL}" != https://* ]]; then
    PUBLIC_URL="https://${PUBLIC_URL}"
  fi
  PUBLIC_URL="${PUBLIC_URL%/}"
fi

cat <<EOF

========================================================================
  Installer Google OAuth Setup (${PROJECT_ID})
========================================================================
  Google doesn't expose an API or gcloud command to create/read External
  OAuth 2.0 Web Clients, so do these two quick steps in the Console:

  1. Consent screen (skip if already set up on ${PROJECT_ID}):
     https://console.cloud.google.com/auth/overview?project=${PROJECT_ID}
     - Audience: External
     - Data Access / Scopes:
         openid
         email
         profile
         https://www.googleapis.com/auth/cloud-platform
     - Audience -> Test users: add your Google email (and anyone else
       you want to allow while in Testing mode)

  2. Create the OAuth 2.0 Web Client:
     https://console.cloud.google.com/auth/clients/create?project=${PROJECT_ID}
     - Application type: Web application
     - Authorized JavaScript origin:
         ${PUBLIC_URL}
     - Authorized redirect URI:
         ${PUBLIC_URL}/auth/google/callback
     - Click Create, then copy Client ID & Client Secret
       (or download client_secret_*.json).
========================================================================

EOF

CID=""
CSEC=""
while true; do
  if ! read -rp "Paste OAuth Client ID, or path to client_secret_*.json (Ctrl+C to cancel): " answer; then
    echo ""
    echo "Cancelled before saving credentials." >&2
    exit 1
  fi
  answer="$(trim "${answer}")"
  if [[ -z "${answer}" ]]; then
    echo "  Please enter a Client ID or path to client_secret_*.json."
    continue
  fi

  unquoted="$(strip_quotes "${answer}")"
  case "${unquoted}" in
    "~/"*) unquoted="${HOME}/${unquoted#\~/}" ;;
  esac

  if [[ -f "${unquoted}" || "${unquoted}" == "{"* ]]; then
    if oauth_parse_json_file_or_string "${answer}"; then
      CID="${PARSED_CLIENT_ID}"
      CSEC="${PARSED_CLIENT_SECRET}"
      echo "Loaded Client ID and Secret from JSON."
      break
    fi
    echo "  Could not read client_id and client_secret from that JSON. Please try again."
    continue
  fi

  CID="${answer}"
  if ! read -rsp "Paste OAuth Client Secret: " CSEC; then
    echo ""
    echo "Cancelled before saving credentials." >&2
    exit 1
  fi
  echo ""
  CSEC="$(trim "${CSEC}")"
  if [[ -z "${CSEC}" ]]; then
    echo "  Client Secret cannot be empty. Please try again."
    CID=""
    continue
  fi
  break
done

echo "=== Encrypting OAuth credentials into fnox.toml ==="
printf '%s' "${CID}" | (cd "${REPO_ROOT}" && fnox set INSTALLER_GOOGLE_CLIENT_ID)
printf '%s' "${CSEC}" | (cd "${REPO_ROOT}" && fnox set INSTALLER_GOOGLE_CLIENT_SECRET)

echo ""
echo "Done! Stored INSTALLER_GOOGLE_CLIENT_ID and INSTALLER_GOOGLE_CLIENT_SECRET in fnox.toml."
echo "Next step: run 'mise run installer:deploy' to sync them to Secret Manager and enable Google Sign-In."
