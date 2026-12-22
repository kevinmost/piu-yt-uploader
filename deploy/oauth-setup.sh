#!/usr/bin/env bash
# Shared single-pass Google OAuth setup helper sourced by deploy/gcp-deploy.sh
# and deploy/cloudrun-postcreate.sh.
#
# Because Cloud Run is deployed first (in setup-pending mode if OAuth secrets
# aren't present yet), this helper prints the ALREADY-KNOWN Authorized redirect
# URI alongside direct project-scoped Google Cloud Console deep-links so users
# only visit Google Auth Platform once.

oauth_secret_exists() {
  local project="$1"
  local name="$2"
  command -v gcloud >/dev/null 2>&1 && \
    gcloud secrets describe "${name}" --project="${project}" >/dev/null 2>&1
}

oauth_upsert_secret() {
  local project="$1"
  local name="$2"
  local value="$3"
  local run_sa="$4"
  if ! gcloud secrets describe "${name}" --project="${project}" >/dev/null 2>&1; then
    gcloud secrets create "${name}" --replication-policy="automatic" --project="${project}"
  fi
  printf '%s' "${value}" | gcloud secrets versions add "${name}" --data-file=- --project="${project}" >/dev/null
  gcloud secrets add-iam-policy-binding "${name}" \
    --member="serviceAccount:${run_sa}" \
    --role="roles/secretmanager.secretAccessor" \
    --project="${project}" >/dev/null
}

# Parses a Google OAuth downloaded client_secret_*.json file path OR raw JSON
# string into PARSED_CLIENT_ID and PARSED_CLIENT_SECRET.
oauth_parse_json_file_or_string() {
  local raw="$1"
  PARSED_CLIENT_ID=""
  PARSED_CLIENT_SECRET=""

  # Trim outer whitespace.
  raw="${raw#"${raw%%[![:space:]]*}"}"
  raw="${raw%"${raw##*[![:space:]]}"}"
  # Strip matching surrounding quotes (helpful when dragging/dropping paths).
  if [[ "${raw}" == \"*\" && "${raw}" == *\" ]]; then
    raw="${raw#\"}"
    raw="${raw%\"}"
  elif [[ "${raw}" == \'*\' && "${raw}" == *\' ]]; then
    raw="${raw#\'}"
    raw="${raw%\'}"
  fi
  # Expand leading ~/.
  case "${raw}" in
    "~/"*) raw="${HOME}/${raw#\~/}" ;;
  esac

  local json=""
  if [[ -f "${raw}" ]]; then
    json="$(cat "${raw}")"
  elif [[ "${raw}" == "{"* ]]; then
    json="${raw}"
  else
    return 1
  fi

  if command -v jq >/dev/null 2>&1; then
    PARSED_CLIENT_ID="$(printf '%s' "${json}" | jq -r '.web.client_id // .installed.client_id // empty' 2>/dev/null || true)"
    PARSED_CLIENT_SECRET="$(printf '%s' "${json}" | jq -r '.web.client_secret // .installed.client_secret // empty' 2>/dev/null || true)"
  elif command -v python3 >/dev/null 2>&1; then
    local parsed=""
    parsed="$(printf '%s' "${json}" | python3 -c '
import json, sys
try:
    d = json.load(sys.stdin)
except Exception:
    sys.exit(1)
obj = d.get("web") or d.get("installed") or {}
print(obj.get("client_id", ""))
print(obj.get("client_secret", ""))
' 2>/dev/null || true)"
    PARSED_CLIENT_ID="$(printf '%s\n' "${parsed}" | sed -n '1p')"
    PARSED_CLIENT_SECRET="$(printf '%s\n' "${parsed}" | sed -n '2p')"
  else
    echo "WARNING: Neither jq nor python3 is installed to parse OAuth JSON." >&2
    return 1
  fi

  [[ -n "${PARSED_CLIENT_ID}" && -n "${PARSED_CLIENT_SECRET}" ]]
}

# Ensures Google OAuth credentials exist in Secret Manager (reusing existing
# secrets on re-runs, parsing GOOGLE_OAUTH_JSON, or walking the user through
# a single-pass Console setup with the already-known callback URL).
#
# Sets:
#   OAUTH_SECRETS_READY ("true" if both secrets are ready in Secret Manager)
oauth_ensure_credentials() {
  local project="$1"
  local public_url="$2"
  local run_sa="$3"
  local interactive="${INTERACTIVE:-false}"
  interactive="$(echo "${interactive}" | tr '[:upper:]' '[:lower:]')"

  OAUTH_SECRETS_READY="false"
  local has_cid="false"
  local has_csec="false"
  if oauth_secret_exists "${project}" "piu-google-client-id"; then has_cid="true"; fi
  if oauth_secret_exists "${project}" "piu-google-client-secret"; then has_csec="true"; fi
  if [[ "${has_cid}" == "true" && "${has_csec}" == "true" ]]; then
    OAUTH_SECRETS_READY="true"
  fi

  local cid="${GOOGLE_CLIENT_ID:-}"
  local csec="${GOOGLE_CLIENT_SECRET:-}"
  local oauth_json="${GOOGLE_OAUTH_JSON:-}"

  if [[ -n "${oauth_json}" ]]; then
    if oauth_parse_json_file_or_string "${oauth_json}"; then
      cid="${PARSED_CLIENT_ID}"
      csec="${PARSED_CLIENT_SECRET}"
      echo "Loaded Google OAuth credentials from GOOGLE_OAUTH_JSON."
    else
      echo "ERROR: Could not parse client_id/client_secret from GOOGLE_OAUTH_JSON." >&2
      return 1
    fi
  fi

  if [[ ( -z "${cid}" || -z "${csec}" ) && "${OAUTH_SECRETS_READY}" != "true" ]]; then
    echo ""
    echo "========================================================================"
    echo "  One-time Google OAuth Setup (single pass — your URL is ready!)"
    echo "========================================================================"
    echo "  1. Consent screen (first time only — choose External, add scopes:"
    echo "     openid, email, profile, https://www.googleapis.com/auth/youtube.upload):"
    echo "     https://console.cloud.google.com/auth/overview?project=${project}"
    echo ""
    echo "  2. Create an OAuth 2.0 Web Client and paste these URIs right away:"
    echo "     https://console.cloud.google.com/auth/clients/create?project=${project}"
    echo ""
    echo "     Authorized JavaScript origin:"
    echo "       ${public_url}"
    echo "     Authorized redirect URI:"
    echo "       ${public_url}/auth/google/callback"
    echo "========================================================================"
    echo ""

    if [[ "${interactive}" == "true" || -t 0 ]]; then
      local answer=""
      while true; do
        read -rp "Paste OAuth Client ID, or path to client_secret_*.json (Enter to finish later): " answer || true
        answer="${answer#"${answer%%[![:space:]]*}"}"
        answer="${answer%"${answer##*[![:space:]]}"}"

        if [[ -z "${answer}" ]]; then
          echo "Skipping OAuth for now. Cloud Run will stay in setup-pending mode until configured."
          echo "Re-run this script anytime (or set GOOGLE_CLIENT_ID / GOOGLE_CLIENT_SECRET) to finish."
          break
        fi

        # Check if user provided a JSON file path (or JSON string).
        local unquoted="${answer}"
        if [[ "${unquoted}" == \"*\" && "${unquoted}" == *\" ]]; then
          unquoted="${unquoted#\"}"
          unquoted="${unquoted%\"}"
        elif [[ "${unquoted}" == \'*\' && "${unquoted}" == *\' ]]; then
          unquoted="${unquoted#\'}"
          unquoted="${unquoted%\'}"
        fi
        case "${unquoted}" in
          "~/"*) unquoted="${HOME}/${unquoted#\~/}" ;;
        esac

        if [[ -f "${unquoted}" || "${unquoted}" == "{"* ]]; then
          if oauth_parse_json_file_or_string "${answer}"; then
            cid="${PARSED_CLIENT_ID}"
            csec="${PARSED_CLIENT_SECRET}"
            echo "Loaded Client ID and Secret from JSON."
            break
          fi
          echo "  Could not read client_id and client_secret from that JSON. Please try again."
          continue
        fi

        cid="${answer}"
        read -rsp "Paste OAuth Client Secret: " csec || true
        echo ""
        csec="${csec#"${csec%%[![:space:]]*}"}"
        csec="${csec%"${csec##*[![:space:]]}"}"
        if [[ -z "${csec}" ]]; then
          echo "  Client Secret cannot be empty. Please try again."
          cid=""
          continue
        fi
        break
      done
    else
      echo "Non-interactive run without OAuth credentials: Cloud Run will stay in setup-pending mode."
      echo "Re-run with GOOGLE_OAUTH_JSON=<path> or GOOGLE_CLIENT_ID/GOOGLE_CLIENT_SECRET to enable sign-in."
    fi
  elif [[ -z "${cid}" && -z "${csec}" && "${OAUTH_SECRETS_READY}" == "true" ]]; then
    echo "Keeping existing piu-google-client-id and piu-google-client-secret in Secret Manager."
  fi

  if [[ -n "${cid}" && -n "${csec}" ]]; then
    echo "=== Storing Google OAuth credentials in Secret Manager ==="
    oauth_upsert_secret "${project}" "piu-google-client-id" "${cid}" "${run_sa}"
    oauth_upsert_secret "${project}" "piu-google-client-secret" "${csec}" "${run_sa}"
    OAUTH_SECRETS_READY="true"
  fi
}
