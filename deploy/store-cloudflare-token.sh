#!/usr/bin/env bash
set -euo pipefail

# Guided setup for an optional scoped Cloudflare API token used by
# deploy/deploy-hub.sh to automatically create/update Cloud Run custom domain
# DNS records (in DNS Only mode) when a domain uses Cloudflare nameservers.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
cd "${REPO_ROOT}"

extract_host() {
  local raw="$1"
  raw="${raw#https://}"
  raw="${raw#http://}"
  raw="${raw%%/*}"
  raw="${raw%%:*}"
  printf '%s' "${raw}"
}

USERS_HOST=""
ADMIN_HOST=""
if [ -n "${HUB_USERS_BASE_URL:-}" ]; then
  USERS_HOST="$(extract_host "${HUB_USERS_BASE_URL}")"
fi
if [ -n "${HUB_ADMIN_BASE_URL:-}" ]; then
  ADMIN_HOST="$(extract_host "${HUB_ADMIN_BASE_URL}")"
fi

DISPLAY_DOMAIN="${USERS_HOST:-${ADMIN_HOST:-example.com}}"
if [ -n "${USERS_HOST}" ] && [ -n "${ADMIN_HOST}" ] && [ "${USERS_HOST}" != "${ADMIN_HOST}" ]; then
  DOMAINS_LABEL="${USERS_HOST}, ${ADMIN_HOST}"
else
  DOMAINS_LABEL="${DISPLAY_DOMAIN}"
fi

cat <<EOF
=== Stream Cab Hub — Cloudflare DNS Token Setup ===

Configured host(s): ${DOMAINS_LABEL}

1. Open Cloudflare API Tokens:
   https://dash.cloudflare.com/profile/api-tokens

2. Click "Create Token" -> "Edit zone DNS" template
   (or create a Custom token with permission: Zone -> DNS -> Edit).

3. Under "Zone Resources", select:
   Include -> Specific zone -> <your root domain for ${DISPLAY_DOMAIN}>

4. Create the token and paste it below. It will be verified with Cloudflare
   and encrypted into fnox.toml as HUB_CLOUDFLARE_API_TOKEN.

EOF

if [ ! -t 0 ]; then
  echo "ERROR: Interactive input required to enter the Cloudflare API token." >&2
  exit 1
fi

read -r -s -p "Cloudflare API Token (hidden): " CF_TOKEN
echo ""
CF_TOKEN="$(printf '%s' "${CF_TOKEN}" | tr -d '[:space:]')"

if [ -z "${CF_TOKEN}" ]; then
  echo "ERROR: Cloudflare API token cannot be empty." >&2
  exit 1
fi

echo "==> Verifying token with Cloudflare..."
VERIFY_JSON="$(curl -fsS --max-time 10 \
  -H "Authorization: Bearer ${CF_TOKEN}" \
  "https://api.cloudflare.com/client/v4/user/tokens/verify" 2>/dev/null || true)"

if [ -z "${VERIFY_JSON}" ] || [ "$(printf '%s' "${VERIFY_JSON}" | jq -r '.success // false')" != "true" ]; then
  ERR_MSG="$(printf '%s' "${VERIFY_JSON}" | jq -r '[.errors[]?.message] | join("; ")' 2>/dev/null || true)"
  echo "ERROR: Cloudflare token verification failed${ERR_MSG:+: ${ERR_MSG}}." >&2
  exit 1
fi

TOKEN_STATUS="$(printf '%s' "${VERIFY_JSON}" | jq -r '.result.status // empty')"
if [ -n "${TOKEN_STATUS}" ] && [ "${TOKEN_STATUS}" != "active" ]; then
  echo "ERROR: Cloudflare token status is '${TOKEN_STATUS}' (expected 'active')." >&2
  exit 1
fi

echo "==> Encrypting HUB_CLOUDFLARE_API_TOKEN into fnox..."
printf '%s' "${CF_TOKEN}" | fnox set HUB_CLOUDFLARE_API_TOKEN

echo ""
echo "Done! Cloudflare DNS token verified and encrypted in fnox."
echo "Next step: mise run hub:deploy"
