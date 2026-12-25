#!/usr/bin/env bash
set -euo pipefail

# Deploys the multi-tenant Stream Cab server (cmd/server) to Google Cloud Run
# using hermetic gcloud config and secrets injected via `fnox exec`.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
cd "${REPO_ROOT}"

export CLOUDSDK_CONFIG="${CLOUDSDK_CONFIG:-${REPO_ROOT}/.gcloud}"
export CLOUDSDK_COMPONENT_MANAGER_DISABLE_UPDATE_CHECK="true"
unset CLOUDSDK_ACTIVE_CONFIG_NAME \
  CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE \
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
R2_BUCKET="${R2_BUCKET:-stream-cab-previews}"
AR_REPO="cloud-run-source-deploy"
IMAGE_URI="${REGION}-docker.pkg.dev/${PROJECT_ID}/${AR_REPO}/${SERVICE_NAME}:latest"

BASE_URL="${HUB_BASE_URL:-}"
BASE_URL="${BASE_URL%/}"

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
  youtube.googleapis.com \
  --project="${PROJECT_ID}"

echo "==> Checking (default) Firestore Native database in ${PROJECT_ID}..."
if gcloud firestore databases describe --database="(default)" --project="${PROJECT_ID}" >/dev/null 2>&1; then
  echo "    Firestore (default) database exists."
else
  echo "    WARN: (default) Firestore database not found (or not readable by deployer SA)." >&2
  echo "          Run 'mise run hub:bootstrap-sa' once with your personal account to create it." >&2
fi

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

VERSION="$(git describe --tags --always --match 'v*' 2>/dev/null || git rev-parse --short HEAD 2>/dev/null || echo dev)"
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
      - "Dockerfile"
      - "--build-arg"
      - "VERSION=${VERSION}"
      - "-t"
      - "${IMAGE_URI}"
      - "."
images:
  - "${IMAGE_URI}"
EOF

echo "==> Building ${IMAGE_URI} via Cloud Build (Dockerfile)..."
gcloud builds submit "${REPO_ROOT}" \
  --config="${BUILD_CFG}" \
  --project="${PROJECT_ID}" \
  --quiet

PROJECT_NUM="$(gcloud projects describe "${PROJECT_ID}" --format='value(projectNumber)')"
RUN_SA="${PROJECT_NUM}-compute@developer.gserviceaccount.com"

SECRET_ENC_KEY="stream-cab-encryption-key"
SECRET_CLIENT_ID="stream-cab-hub-google-client-id"
SECRET_CLIENT_SECRET="stream-cab-hub-google-client-secret"
SECRET_R2_ACCESS_KEY_ID="stream-cab-r2-access-key-id"
SECRET_R2_SECRET_ACCESS_KEY="stream-cab-r2-secret-access-key"

grant_secret_accessor() {
  local name="$1"
  gcloud secrets add-iam-policy-binding "${name}" \
    --member="serviceAccount:${RUN_SA}" \
    --role="roles/secretmanager.secretAccessor" \
    --condition=None \
    --project="${PROJECT_ID}" \
    --quiet >/dev/null
}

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
  grant_secret_accessor "${name}"
}

ensure_encryption_key_secret() {
  if ! gcloud secrets describe "${SECRET_ENC_KEY}" --project="${PROJECT_ID}" >/dev/null 2>&1; then
    echo "==> Creating persistent encryption key secret ${SECRET_ENC_KEY}..."
    local enc_key
    if command -v openssl >/dev/null 2>&1; then
      enc_key="$(openssl rand -hex 32)"
    else
      enc_key="$(python3 -c 'import secrets; print(secrets.token_hex(32))')"
    fi
    gcloud secrets create "${SECRET_ENC_KEY}" \
      --replication-policy=automatic \
      --project="${PROJECT_ID}" \
      --quiet
    printf '%s' "${enc_key}" | gcloud secrets versions add "${SECRET_ENC_KEY}" \
      --data-file=- \
      --project="${PROJECT_ID}" \
      --quiet
  else
    echo "==> Keeping existing encryption key secret ${SECRET_ENC_KEY} (never overwritten)."
  fi
  grant_secret_accessor "${SECRET_ENC_KEY}"
}

SECRET_PAIRS=()
ensure_encryption_key_secret
SECRET_PAIRS+=("ENCRYPTION_KEY_HEX=${SECRET_ENC_KEY}:latest")

if [ -n "${HUB_GOOGLE_CLIENT_ID:-}" ] && [ -n "${HUB_GOOGLE_CLIENT_SECRET:-}" ]; then
  echo "==> Syncing shared Google OAuth secrets to Secret Manager..."
  upsert_secret "${SECRET_CLIENT_ID}" "${HUB_GOOGLE_CLIENT_ID}"
  upsert_secret "${SECRET_CLIENT_SECRET}" "${HUB_GOOGLE_CLIENT_SECRET}"
  SECRET_PAIRS+=(
    "GOOGLE_CLIENT_ID=${SECRET_CLIENT_ID}:latest"
    "GOOGLE_CLIENT_SECRET=${SECRET_CLIENT_SECRET}:latest"
  )
else
  echo "WARN: HUB_GOOGLE_CLIENT_ID / HUB_GOOGLE_CLIENT_SECRET not set; deploying without OAuth secrets." >&2
  echo "      Run 'mise run fnox:store-gcloud-api-credentials' and re-run 'mise run deploy'." >&2
fi

if [ -z "${BASE_URL}" ]; then
  EXISTING_RUN_URL="$(gcloud run services describe "${SERVICE_NAME}" \
    --region="${REGION}" \
    --project="${PROJECT_ID}" \
    --format='value(status.url)' 2>/dev/null || true)"
  if [ -n "${EXISTING_RUN_URL}" ]; then
    BASE_URL="${EXISTING_RUN_URL%/}"
  fi
fi

ENV_PAIRS=(
  "STORE_BACKEND=firestore"
  "GCP_PROJECT_ID=${PROJECT_ID}"
  "GITHUB_REPO=${GITHUB_REPO}"
)
if [ -n "${BASE_URL}" ]; then
  ENV_PAIRS+=("PUBLIC_BASE_URL=${BASE_URL}")
fi
if [ -n "${HUB_CONTACT_EMAIL:-}" ]; then
  ENV_PAIRS+=("CONTACT_EMAIL=${HUB_CONTACT_EMAIL}")
fi

if [ -n "${R2_ACCOUNT_ID:-}" ] && [ -n "${R2_ACCESS_KEY_ID:-}" ] && [ -n "${R2_SECRET_ACCESS_KEY:-}" ]; then
  echo "==> Syncing Cloudflare R2 credentials to Secret Manager..."
  upsert_secret "${SECRET_R2_ACCESS_KEY_ID}" "${R2_ACCESS_KEY_ID}"
  upsert_secret "${SECRET_R2_SECRET_ACCESS_KEY}" "${R2_SECRET_ACCESS_KEY}"
  SECRET_PAIRS+=(
    "R2_ACCESS_KEY_ID=${SECRET_R2_ACCESS_KEY_ID}:latest"
    "R2_SECRET_ACCESS_KEY=${SECRET_R2_SECRET_ACCESS_KEY}:latest"
  )
  ENV_PAIRS+=(
    "R2_ACCOUNT_ID=${R2_ACCOUNT_ID}"
    "R2_BUCKET=${R2_BUCKET}"
  )
else
  echo "WARN: R2_ACCOUNT_ID / R2_ACCESS_KEY_ID / R2_SECRET_ACCESS_KEY are not all set." >&2
  echo "      Sprite sheets and clips will fall back to ephemeral /tmp/data-server/blobs until you run:" >&2
  echo "        mise run fnox:store-r2-credentials" >&2
fi

# Join with '|' using gcloud's custom delimiter syntax (^|^) so special chars are preserved verbatim.
ENV_JOINED="^|^$(IFS='|'; echo "${ENV_PAIRS[*]}")"
SECRET_ARGS=()
if [ "${#SECRET_PAIRS[@]}" -gt 0 ]; then
  SECRET_JOINED="$(IFS=','; echo "${SECRET_PAIRS[*]}")"
  SECRET_ARGS+=(--set-secrets="${SECRET_JOINED}")
fi

# Cab tunnels live in one instance's memory, so run a single instance. Cloud Run also counts a
# tunnel as one long request: 3600s is the maximum timeout, after which daemons reconnect.
echo "==> Deploying Cloud Run service ${SERVICE_NAME} in ${REGION}..."
gcloud run deploy "${SERVICE_NAME}" \
  --image="${IMAGE_URI}" \
  --region="${REGION}" \
  --project="${PROJECT_ID}" \
  --platform=managed \
  --allow-unauthenticated \
  --min-instances=0 \
  --max-instances=1 \
  --timeout=3600 \
  --memory=256Mi \
  --set-env-vars="${ENV_JOINED}" \
  ${SECRET_ARGS[@]+"${SECRET_ARGS[@]}"} \
  --quiet

PUBLIC_ACCESS_BLOCKED=false
PUBLIC_ACCESS_ERR=""
iam_json="$(gcloud run services get-iam-policy "${SERVICE_NAME}" \
  --region="${REGION}" \
  --project="${PROJECT_ID}" \
  --format=json 2>/dev/null || true)"
has_public="$(printf '%s' "${iam_json}" | jq -r 'any(.bindings[]?; .role == "roles/run.invoker" and ((.members // []) | index("allUsers") != null))' 2>/dev/null || echo "false")"
if [ "${has_public}" = "true" ]; then
  echo "==> Public access verified (allUsers -> roles/run.invoker)."
else
  if bind_out="$(gcloud run services add-iam-policy-binding "${SERVICE_NAME}" \
    --region="${REGION}" \
    --project="${PROJECT_ID}" \
    --member="allUsers" \
    --role="roles/run.invoker" \
    --quiet 2>&1)"; then
    echo "==> Granted public access (allUsers -> roles/run.invoker)."
  else
    PUBLIC_ACCESS_BLOCKED=true
    PUBLIC_ACCESS_ERR="${bind_out}"
  fi
fi

RUN_URL="$(gcloud run services describe "${SERVICE_NAME}" \
  --region="${REGION}" \
  --project="${PROJECT_ID}" \
  --format='value(status.url)')"
if [ -z "${BASE_URL}" ] && [ -n "${RUN_URL}" ]; then
  BASE_URL="${RUN_URL%/}"
  echo "==> No custom domain set; configuring PUBLIC_BASE_URL on ${BASE_URL}..."
  gcloud run services update "${SERVICE_NAME}" \
    --region="${REGION}" \
    --project="${PROJECT_ID}" \
    --update-env-vars="^|^PUBLIC_BASE_URL=${BASE_URL}" \
    --quiet
fi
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

HUB_DOMAIN=""
[ -n "${BASE_URL}" ] && HUB_DOMAIN="$(extract_host "${BASE_URL}")"

detect_cloudflare_apex() {
  local candidate="$1"
  while [[ "${candidate}" == *.* ]]; do
    local resp
    resp="$(curl -fsS --max-time 5 \
      -H "Accept: application/dns-json" \
      "https://cloudflare-dns.com/dns-query?name=${candidate}&type=NS" 2>/dev/null || true)"
    if [ -z "${resp}" ]; then
      return 1
    fi
    local ns_list
    ns_list="$(printf '%s' "${resp}" | jq -r '.Answer[]? | select(.type == 2) | .data' 2>/dev/null || true)"
    if [ -n "${ns_list}" ]; then
      if printf '%s\n' "${ns_list}" | grep -Eiq '\.ns\.cloudflare\.com\.?$'; then
        printf '%s' "${candidate}"
        return 0
      fi
      return 1
    fi
    candidate="${candidate#*.}"
  done
  return 1
}

print_manual_dns_records() {
  local domain="$1"
  local records_tsv="$2"
  local is_cf="$3"
  local cf_zone="$4"

  local display_name
  if [ -n "${cf_zone}" ] && [ "${domain}" = "${cf_zone}" ]; then
    display_name="@"
  elif is_apex_domain "${domain}"; then
    display_name="@"
  elif [ -n "${cf_zone}" ] && [[ "${domain}" == *.${cf_zone} ]]; then
    display_name="${domain%.${cf_zone}}"
  else
    display_name="${domain%%.*}"
  fi

  echo "    DNS records to configure for ${domain}:"
  printf "      %-6s %-20s %s\n" "TYPE" "NAME" "VALUE"
  while IFS=$'\t' read -r rtype rdata; do
    [ -z "${rtype}" ] && continue
    rdata="${rdata%.}"
    printf "      %-6s %-20s %s\n" "${rtype}" "${display_name}" "${rdata}"
  done <<< "${records_tsv}"

  if [ "${is_cf}" = "true" ]; then
    echo ""
    echo "    Cloudflare: set Proxy Status to DNS Only (Gray Cloud) during TLS cert provisioning."
    echo "    Detected Cloudflare DNS for ${cf_zone}."
    echo "    To configure these records automatically next time, run:"
    echo "      mise run fnox:store-cloudflare-token"
    echo "      mise run deploy"
  fi
}

cf_api_error() {
  printf '%s' "$1" | jq -r '[.errors[]?.message] | join("; ")' 2>/dev/null || true
}

sync_cloudflare_dns() {
  local cf_zone="$1"
  local domain="$2"
  local records_tsv="$3"

  local zone_resp
  zone_resp="$(curl -sS --max-time 15 \
    -H "Authorization: Bearer ${HUB_CLOUDFLARE_API_TOKEN}" \
    -H "Content-Type: application/json" \
    "https://api.cloudflare.com/client/v4/zones?name=${cf_zone}&status=active" 2>/dev/null || true)"

  if [ -z "${zone_resp}" ] || [ "$(printf '%s' "${zone_resp}" | jq -r '.success // false')" != "true" ]; then
    local err
    err="$(cf_api_error "${zone_resp}")"
    echo "    WARN: Cloudflare zone lookup failed for ${cf_zone}${err:+: ${err}}" >&2
    return 1
  fi

  local zone_id
  zone_id="$(printf '%s' "${zone_resp}" | jq -r '.result[0].id // empty')"
  if [ -z "${zone_id}" ]; then
    echo "    WARN: Cloudflare zone '${cf_zone}' not found or not accessible with HUB_CLOUDFLARE_API_TOKEN." >&2
    return 1
  fi

  local existing_resp
  existing_resp="$(curl -sS --max-time 15 \
    -H "Authorization: Bearer ${HUB_CLOUDFLARE_API_TOKEN}" \
    -H "Content-Type: application/json" \
    "https://api.cloudflare.com/client/v4/zones/${zone_id}/dns_records?name=${domain}&per_page=100" 2>/dev/null || true)"

  if [ -z "${existing_resp}" ] || [ "$(printf '%s' "${existing_resp}" | jq -r '.success // false')" != "true" ]; then
    local err
    err="$(cf_api_error "${existing_resp}")"
    echo "    WARN: Cloudflare DNS record listing failed for ${domain}${err:+: ${err}}" >&2
    return 1
  fi

  local req_has_addr=false
  local req_has_cname=false
  while IFS=$'\t' read -r rtype rdata; do
    [ -z "${rtype}" ] && continue
    case "${rtype}" in
      A|AAAA) req_has_addr=true ;;
      CNAME) req_has_cname=true ;;
    esac
  done <<< "${records_tsv}"

  local existing_has_addr existing_has_cname
  existing_has_addr="$(printf '%s' "${existing_resp}" | jq -r 'any(.result[]?; .type == "A" or .type == "AAAA")')"
  existing_has_cname="$(printf '%s' "${existing_resp}" | jq -r 'any(.result[]?; .type == "CNAME")')"

  if [ "${req_has_addr}" = "true" ] && [ "${existing_has_cname}" = "true" ]; then
    echo "    WARN: Cloudflare already has a CNAME record on ${domain}, which conflicts with required A/AAAA records." >&2
    echo "          Remove the conflicting CNAME in Cloudflare and re-run 'mise run deploy'." >&2
    return 1
  fi
  if [ "${req_has_cname}" = "true" ] && [ "${existing_has_addr}" = "true" ]; then
    echo "    WARN: Cloudflare already has A/AAAA record(s) on ${domain}, which conflict with the required CNAME record." >&2
    echo "          Remove the conflicting A/AAAA record(s) in Cloudflare and re-run 'mise run deploy'." >&2
    return 1
  fi

  local req_json="[]"
  while IFS=$'\t' read -r rtype rdata; do
    [ -z "${rtype}" ] && continue
    rdata="${rdata%.}"
    req_json="$(printf '%s' "${req_json}" | jq --arg t "${rtype}" --arg v "${rdata}" '. + [{type: $t, content: $v}]')"

    local norm_rdata
    norm_rdata="$(printf '%s' "${rdata}" | tr '[:upper:]' '[:lower:]')"
    local match_id match_proxied
    read -r match_id match_proxied < <(printf '%s' "${existing_resp}" | jq -r --arg t "${rtype}" --arg v "${norm_rdata}" '
      [.result[]? | select(.type == $t and ((.content // "" | sub("\\.$"; "") | ascii_downcase) == $v))][0]
      | if . then "\(.id) \(.proxied)" else "" end
    ')

    if [ -n "${match_id:-}" ] && [ "${match_proxied:-}" = "false" ]; then
      echo "    ✓ Cloudflare DNS already has ${rtype} ${domain} -> ${rdata} (DNS Only)"
      continue
    fi

    local payload
    payload="$(jq -n --arg t "${rtype}" --arg n "${domain}" --arg c "${rdata}" \
      '{type: $t, name: $n, content: $c, ttl: 1, proxied: false}')"

    local update_id=""
    local action_label="+ Created"
    if [ -n "${match_id:-}" ]; then
      update_id="${match_id}"
      action_label="~ Updated"
    elif [ "${rtype}" = "CNAME" ]; then
      update_id="$(printf '%s' "${existing_resp}" | jq -r '[.result[]? | select(.type == "CNAME") | .id][0] // empty')"
      if [ -n "${update_id}" ]; then
        action_label="~ Updated"
      fi
    fi

    local api_resp
    if [ -n "${update_id}" ]; then
      api_resp="$(curl -sS --max-time 15 -X PUT \
        -H "Authorization: Bearer ${HUB_CLOUDFLARE_API_TOKEN}" \
        -H "Content-Type: application/json" \
        --data "${payload}" \
        "https://api.cloudflare.com/client/v4/zones/${zone_id}/dns_records/${update_id}" 2>/dev/null || true)"
    else
      api_resp="$(curl -sS --max-time 15 -X POST \
        -H "Authorization: Bearer ${HUB_CLOUDFLARE_API_TOKEN}" \
        -H "Content-Type: application/json" \
        --data "${payload}" \
        "https://api.cloudflare.com/client/v4/zones/${zone_id}/dns_records" 2>/dev/null || true)"
    fi

    if [ -z "${api_resp}" ] || [ "$(printf '%s' "${api_resp}" | jq -r '.success // false')" != "true" ]; then
      local err
      err="$(cf_api_error "${api_resp}")"
      echo "    WARN: Failed to upsert Cloudflare DNS ${rtype} ${domain} -> ${rdata}${err:+: ${err}}" >&2
      return 1
    fi
    echo "    ${action_label} Cloudflare DNS ${rtype} ${domain} -> ${rdata} (DNS Only)"
  done <<< "${records_tsv}"

  local extra_records
  extra_records="$(printf '%s' "${existing_resp}" | jq -r --argjson req "${req_json}" '
    .result[]?
    | select(.type == "A" or .type == "AAAA")
    | . as $rec
    | select(($req | any(.type == $rec.type and ((.content | ascii_downcase) == (($rec.content // "") | sub("\\.$"; "") | ascii_downcase)))) | not)
    | "      \(.type) \(.name) -> \(.content)"
  ')"
  if [ -n "${extra_records}" ]; then
    echo "    WARN: Extra A/AAAA record(s) exist on ${domain} that are not in Cloud Run's mapping (not deleted):" >&2
    printf '%s\n' "${extra_records}" >&2
  fi

  echo "    Cloudflare DNS synced for ${domain} (DNS Only). Google-managed TLS provisioning typically takes 5–15 minutes."
  return 0
}

check_or_map_domain() {
  local label="$1"
  local domain="$2"
  if [ -z "${domain}" ] || [[ "${domain}" == *.run.app ]] || [ "${domain}" = "localhost" ] || [ "${domain}" = "127.0.0.1" ]; then
    return 0
  fi

  echo ""
  echo "==> Checking Cloud Run domain mapping for ${label}: ${domain}"
  if ! gcloud beta run domain-mappings describe \
    --domain="${domain}" \
    --region="${REGION}" \
    --project="${PROJECT_ID}" >/dev/null 2>&1; then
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
      return 0
    fi
  fi

  local mapping_json
  mapping_json="$(gcloud beta run domain-mappings describe \
    --domain="${domain}" \
    --region="${REGION}" \
    --project="${PROJECT_ID}" \
    --format=json 2>/dev/null || true)"

  local ready_status
  ready_status="$(printf '%s' "${mapping_json}" | jq -r '[.status.conditions[]? | select(.type == "Ready") | .status][0] // empty' 2>/dev/null || true)"
  if [ "${ready_status}" = "True" ]; then
    echo "    ✓ ${domain} is mapped and TLS certificate is Ready."
    return 0
  fi

  local records_tsv
  records_tsv="$(printf '%s' "${mapping_json}" | jq -r '.status.resourceRecords[]? | [.type, (.rrdata // "" | sub("\\.$"; ""))] | @tsv' 2>/dev/null || true)"
  if [ -z "${records_tsv}" ]; then
    echo "    Cloud Run is still preparing DNS records for ${domain}; re-run 'mise run deploy' in a minute."
    return 0
  fi

  local cf_zone
  cf_zone="$(detect_cloudflare_apex "${domain}" || true)"
  if [ -n "${cf_zone}" ] && [ -n "${HUB_CLOUDFLARE_API_TOKEN:-}" ]; then
    sync_cloudflare_dns "${cf_zone}" "${domain}" "${records_tsv}" \
      || print_manual_dns_records "${domain}" "${records_tsv}" "true" "${cf_zone}"
  elif [ -n "${cf_zone}" ]; then
    print_manual_dns_records "${domain}" "${records_tsv}" "true" "${cf_zone}"
  else
    print_manual_dns_records "${domain}" "${records_tsv}" "false" ""
  fi
}

check_or_map_domain "HUB_DOMAIN" "${HUB_DOMAIN}"

if [ -n "${BASE_URL}" ]; then
  echo ""
  echo "OAuth Authorized redirect URI for ${SERVICE_NAME}:"
  echo "  ${BASE_URL}/auth/google/callback"
fi

ADMIN_URL="${BASE_URL:-${RUN_URL:-<BASE_URL>}}/admin"
echo ""
echo "First-time super-admin setup (if no super-admin has been configured yet):"
echo "  1. Run: mise run hub:bootstrap-code"
echo "  2. Copy the one-time SC-XXXX-XXXX bootstrap invite code."
echo "  3. Visit ${ADMIN_URL}, sign in with Google, and redeem it under 'Redeem Admin Invite'."

if [ "${PUBLIC_ACCESS_BLOCKED}" = "true" ]; then
  echo "" >&2
  if printf '%s' "${PUBLIC_ACCESS_ERR}" | grep -Eiq 'allowedPolicyMemberDomains|permitted customer|FAILED_PRECONDITION'; then
    cat >&2 <<EOF
ERROR: Google Workspace's Domain Restricted Sharing org policy
       (constraints/iam.allowedPolicyMemberDomains) blocked granting
       allUsers -> roles/run.invoker on ${SERVICE_NAME}.
       Until relaxed for project '${PROJECT_ID}', Stream Cab will return HTTP 403 Forbidden.

       Fix in Google Cloud Console:
         https://console.cloud.google.com/iam-admin/orgpolicies/iam-allowedPolicyMemberDomains?project=${PROJECT_ID}

         1. Click "Manage policy" (if greyed out, grant yourself Organization Policy Administrator on the org node first).
         2. Select "Override parent's policy" -> "Allow all" -> "Save".
         3. Re-run:
              mise x -- gcloud run services add-iam-policy-binding ${SERVICE_NAME} --region=${REGION} --project=${PROJECT_ID} --member=allUsers --role=roles/run.invoker
            (or re-run 'mise run deploy').
EOF
  else
    cat >&2 <<EOF
ERROR: Could not grant public access (allUsers -> roles/run.invoker) on ${SERVICE_NAME}.
       Stream Cab will return HTTP 403 Forbidden until public access is granted.

${PUBLIC_ACCESS_ERR}

       Retry manually with:
         mise x -- gcloud run services add-iam-policy-binding ${SERVICE_NAME} --region=${REGION} --project=${PROJECT_ID} --member=allUsers --role=roles/run.invoker
EOF
  fi
  exit 1
fi
