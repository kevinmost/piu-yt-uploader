#!/usr/bin/env bash
set -euo pipefail

# Checks or sets the _dmarc TXT record on a Cloudflare-managed domain using
# HUB_BASE_URL and HUB_CLOUDFLARE_API_TOKEN from fnox.toml.
#
# Usage:
#   bash deploy/cf-dmarc.sh check                  # report DMARC, HSTS & security.txt status
#   bash deploy/cf-dmarc.sh apply                  # upsert _dmarc TXT (default: p=quarantine)
#   bash deploy/cf-dmarc.sh apply --policy reject  # upsert _dmarc TXT with p=reject

MODE="${1:-check}"
shift || true

POLICY="quarantine"
while [ "$#" -gt 0 ]; do
  case "$1" in
    --policy)
      POLICY="${2:-}"
      shift 2
      ;;
    --policy=*)
      POLICY="${1#--policy=}"
      shift
      ;;
    *)
      echo "ERROR: Unknown argument: $1" >&2
      exit 1
      ;;
  esac
done

case "${POLICY}" in
  none|quarantine|reject) ;;
  *)
    echo "ERROR: Invalid DMARC policy '${POLICY}' (expected none, quarantine, or reject)." >&2
    exit 1
    ;;
esac

if [ -z "${HUB_BASE_URL:-}" ]; then
  echo "INFO: HUB_BASE_URL is not set; skipping domain health checks."
  exit 0
fi

extract_host() {
  local raw="$1"
  raw="${raw#https://}"
  raw="${raw#http://}"
  raw="${raw%%/*}"
  raw="${raw%%:*}"
  printf '%s' "${raw}"
}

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

DOMAIN="$(extract_host "${HUB_BASE_URL}")"
if [ -z "${DOMAIN}" ] || [[ "${DOMAIN}" == *.run.app ]] || [ "${DOMAIN}" = "localhost" ] || [ "${DOMAIN}" = "127.0.0.1" ]; then
  echo "INFO: ${DOMAIN:-<empty>} is not a custom domain; skipping DMARC check."
  exit 0
fi

CF_ZONE="$(detect_cloudflare_apex "${DOMAIN}" || true)"
APEX="${CF_ZONE:-${DOMAIN}}"
DMARC_NAME="_dmarc.${APEX}"

lookup_dmarc_txt() {
  local resp
  resp="$(curl -fsS --max-time 5 \
    -H "Accept: application/dns-json" \
    "https://cloudflare-dns.com/dns-query?name=${DMARC_NAME}&type=TXT" 2>/dev/null || true)"
  if [ -z "${resp}" ]; then
    return 0
  fi
  printf '%s' "${resp}" | jq -r '.Answer[]? | select(.type == 16) | .data' 2>/dev/null | sed 's/^"//; s/"$//' | grep -i '^v=DMARC1' | head -n 1 || true
}

build_dmarc_value() {
  local policy="$1"
  if [ -n "${HUB_CONTACT_EMAIL:-}" ]; then
    printf 'v=DMARC1; p=%s; rua=mailto:%s' "${policy}" "${HUB_CONTACT_EMAIL}"
  else
    printf 'v=DMARC1; p=%s' "${policy}"
  fi
}

if [ "${MODE}" = "check" ]; then
  WARNINGS=0
  echo "==> Checking security posture for ${HUB_BASE_URL}"

  # 1. DMARC TXT record
  DMARC_VAL="$(lookup_dmarc_txt)"
  if [ -z "${DMARC_VAL}" ]; then
    echo "    WARN: Missing DMARC TXT record at ${DMARC_NAME}."
    echo "          Fix: mise run cf:dmarc   (sets p=quarantine)"
    echo "               or: mise run cf:dmarc -- --policy reject"
    WARNINGS=$((WARNINGS + 1))
  elif printf '%s' "${DMARC_VAL}" | grep -Eiq 'p=(quarantine|reject)'; then
    echo "    ✓ DMARC (${DMARC_NAME}): ${DMARC_VAL}"
  else
    echo "    WARN: DMARC at ${DMARC_NAME} does not enforce quarantine/reject: ${DMARC_VAL}"
    echo "          Fix: mise run cf:dmarc"
    WARNINGS=$((WARNINGS + 1))
  fi

  # 2. HSTS header
  BASE_TRIMMED="${HUB_BASE_URL%/}"
  if [[ "${BASE_TRIMMED}" == https://* ]]; then
    HSTS="$(curl -fsSI --max-time 8 "${BASE_TRIMMED}/" 2>/dev/null | tr -d '\r' | grep -i '^strict-transport-security:' | head -n 1 || true)"
    if [ -n "${HSTS}" ]; then
      echo "    ✓ HSTS: ${HSTS}"
    else
      echo "    WARN: Strict-Transport-Security header not yet returned by ${BASE_TRIMMED}/"
      WARNINGS=$((WARNINGS + 1))
    fi
  fi

  # 3. /.well-known/security.txt
  SEC_CODE="$(curl -sS -o /dev/null -w '%{http_code}' --max-time 8 "${BASE_TRIMMED}/.well-known/security.txt" 2>/dev/null || echo "000")"
  if [ "${SEC_CODE}" = "200" ]; then
    echo "    ✓ security.txt: ${BASE_TRIMMED}/.well-known/security.txt (HTTP 200)"
  else
    echo "    WARN: ${BASE_TRIMMED}/.well-known/security.txt returned HTTP ${SEC_CODE}"
    WARNINGS=$((WARNINGS + 1))
  fi

  if [ "${WARNINGS}" -gt 0 ]; then
    echo ""
    echo "${WARNINGS} check(s) need attention."
  else
    echo ""
    echo "All domain security checks passed."
  fi
  exit 0
fi

if [ "${MODE}" = "check-dmarc" ]; then
  DMARC_VAL="$(lookup_dmarc_txt)"
  [ -n "${DMARC_VAL}" ] && printf '%s' "${DMARC_VAL}" | grep -Eiq 'p=(quarantine|reject)'
  exit $?
fi

if [ "${MODE}" = "check-hsts" ]; then
  BASE_TRIMMED="${HUB_BASE_URL%/}"
  if [[ "${BASE_TRIMMED}" != https://* ]]; then
    exit 0
  fi
  HSTS="$(curl -fsSI --max-time 8 "${BASE_TRIMMED}/" 2>/dev/null | tr -d '\r' | grep -i '^strict-transport-security:' | head -n 1 || true)"
  [ -n "${HSTS}" ]
  exit $?
fi

if [ "${MODE}" = "check-security-txt" ]; then
  BASE_TRIMMED="${HUB_BASE_URL%/}"
  SEC_CODE="$(curl -sS -o /dev/null -w '%{http_code}' --max-time 8 "${BASE_TRIMMED}/.well-known/security.txt" 2>/dev/null || echo "000")"
  [ "${SEC_CODE}" = "200" ]
  exit $?
fi

if [ "${MODE}" != "apply" ]; then
  echo "ERROR: Unknown mode '${MODE}' (expected check or apply)." >&2
  exit 1
fi

if [ -z "${CF_ZONE}" ]; then
  echo "ERROR: ${DOMAIN} does not appear to use Cloudflare nameservers." >&2
  echo "       Add TXT record ${DMARC_NAME} manually at your DNS provider:" >&2
  echo "         $(build_dmarc_value "${POLICY}")" >&2
  exit 1
fi

if [ -z "${HUB_CLOUDFLARE_API_TOKEN:-}" ]; then
  echo "ERROR: HUB_CLOUDFLARE_API_TOKEN is not set in fnox.toml." >&2
  echo "       Run 'mise run fnox:store-cloudflare-token' first." >&2
  exit 1
fi

ZONE_RESP="$(curl -sS --max-time 15 \
  -H "Authorization: Bearer ${HUB_CLOUDFLARE_API_TOKEN}" \
  -H "Content-Type: application/json" \
  "https://api.cloudflare.com/client/v4/zones?name=${CF_ZONE}&status=active")"
ZONE_ID="$(printf '%s' "${ZONE_RESP}" | jq -r '.result[0].id // empty')"
if [ -z "${ZONE_ID}" ]; then
  echo "ERROR: Could not find active Cloudflare zone '${CF_ZONE}' with HUB_CLOUDFLARE_API_TOKEN." >&2
  exit 1
fi

DESIRED_VAL="$(build_dmarc_value "${POLICY}")"
EXISTING_RESP="$(curl -sS --max-time 15 \
  -H "Authorization: Bearer ${HUB_CLOUDFLARE_API_TOKEN}" \
  -H "Content-Type: application/json" \
  "https://api.cloudflare.com/client/v4/zones/${ZONE_ID}/dns_records?type=TXT&name=${DMARC_NAME}&per_page=100")"
EXISTING_ID="$(printf '%s' "${EXISTING_RESP}" | jq -r '[.result[]? | select((.content // "" | ascii_downcase | startswith("v=dmarc1"))) | .id][0] // empty')"

PAYLOAD="$(jq -n --arg name "${DMARC_NAME}" --arg content "\"${DESIRED_VAL}\"" \
  '{type: "TXT", name: $name, content: $content, ttl: 1}')"

if [ -n "${EXISTING_ID}" ]; then
  API_RESP="$(curl -sS --max-time 15 -X PUT \
    -H "Authorization: Bearer ${HUB_CLOUDFLARE_API_TOKEN}" \
    -H "Content-Type: application/json" \
    --data "${PAYLOAD}" \
    "https://api.cloudflare.com/client/v4/zones/${ZONE_ID}/dns_records/${EXISTING_ID}")"
  ACTION="Updated"
else
  API_RESP="$(curl -sS --max-time 15 -X POST \
    -H "Authorization: Bearer ${HUB_CLOUDFLARE_API_TOKEN}" \
    -H "Content-Type: application/json" \
    --data "${PAYLOAD}" \
    "https://api.cloudflare.com/client/v4/zones/${ZONE_ID}/dns_records")"
  ACTION="Created"
fi

if [ "$(printf '%s' "${API_RESP}" | jq -r '.success // false')" != "true" ]; then
  ERR="$(printf '%s' "${API_RESP}" | jq -r '[.errors[]?.message] | join("; ")' 2>/dev/null || true)"
  echo "ERROR: Failed to upsert ${DMARC_NAME}${ERR:+: ${ERR}}" >&2
  exit 1
fi

echo "✓ ${ACTION} Cloudflare TXT record ${DMARC_NAME} -> ${DESIRED_VAL}"
