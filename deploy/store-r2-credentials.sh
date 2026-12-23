#!/usr/bin/env bash
set -euo pipefail

# Guided setup for Cloudflare R2 S3-compatible credentials used to store
# 24-hour 5-second timeline sprite sheets and private extracted MP4 clips.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
cd "${REPO_ROOT}"

DEFAULT_BUCKET="${R2_BUCKET:-stream-cab-previews}"

cat <<EOF
=== Stream Cab — Cloudflare R2 Media Storage Setup ===

Cloudflare R2 stores 24-hour 5-second timeline sprite sheets and private
extracted MP4 clips with zero egress fees.

1. Create an R2 bucket:
   - Open Cloudflare Dashboard -> R2 Object Storage -> "Create bucket"
   - Suggested name: ${DEFAULT_BUCKET}
   - Keep default location (Automatic) and Standard storage class.

2. Add a 1-day Object Lifecycle Rule (auto-deletes old sprite sheets & clips):
   - Open your bucket -> "Settings" -> "Object lifecycle rules" -> "Add rule"
   - Name: expire-media-24h
   - Action: Delete uploaded objects after 1 day (24 hours)
   - Save the rule.

3. Create a scoped R2 API Token:
   - Go to R2 Object Storage -> "Manage R2 API Tokens" -> "Create API token"
   - Permissions: Object Read & Write
   - Specify bucket(s): Apply to specific buckets only -> select your bucket
   - Create the token and copy the Account ID, Access Key ID, and Secret Access Key.

4. Enter the values below. They will be encrypted into fnox.toml:
   - R2_ACCOUNT_ID
   - R2_BUCKET
   - R2_ACCESS_KEY_ID
   - R2_SECRET_ACCESS_KEY

EOF

if [ ! -t 0 ]; then
  echo "ERROR: Interactive input required to enter Cloudflare R2 credentials." >&2
  exit 1
fi

read -r -p "Cloudflare Account ID: " INPUT_ACCOUNT_ID
INPUT_ACCOUNT_ID="$(printf '%s' "${INPUT_ACCOUNT_ID}" | tr -d '[:space:]')"
if [ -z "${INPUT_ACCOUNT_ID}" ]; then
  echo "ERROR: R2_ACCOUNT_ID cannot be empty." >&2
  exit 1
fi

read -r -p "R2 Bucket Name [${DEFAULT_BUCKET}]: " INPUT_BUCKET
INPUT_BUCKET="$(printf '%s' "${INPUT_BUCKET}" | tr -d '[:space:]')"
if [ -z "${INPUT_BUCKET}" ]; then
  INPUT_BUCKET="${DEFAULT_BUCKET}"
fi

read -r -p "R2 Access Key ID: " INPUT_ACCESS_KEY_ID
INPUT_ACCESS_KEY_ID="$(printf '%s' "${INPUT_ACCESS_KEY_ID}" | tr -d '[:space:]')"
if [ -z "${INPUT_ACCESS_KEY_ID}" ]; then
  echo "ERROR: R2_ACCESS_KEY_ID cannot be empty." >&2
  exit 1
fi

read -r -s -p "R2 Secret Access Key (hidden): " INPUT_SECRET_ACCESS_KEY
echo ""
INPUT_SECRET_ACCESS_KEY="$(printf '%s' "${INPUT_SECRET_ACCESS_KEY}" | tr -d '[:space:]')"
if [ -z "${INPUT_SECRET_ACCESS_KEY}" ]; then
  echo "ERROR: R2_SECRET_ACCESS_KEY cannot be empty." >&2
  exit 1
fi

echo "==> Encrypting R2_ACCOUNT_ID into fnox..."
printf '%s' "${INPUT_ACCOUNT_ID}" | fnox set R2_ACCOUNT_ID

echo "==> Encrypting R2_BUCKET into fnox..."
printf '%s' "${INPUT_BUCKET}" | fnox set R2_BUCKET

echo "==> Encrypting R2_ACCESS_KEY_ID into fnox..."
printf '%s' "${INPUT_ACCESS_KEY_ID}" | fnox set R2_ACCESS_KEY_ID

echo "==> Encrypting R2_SECRET_ACCESS_KEY into fnox..."
printf '%s' "${INPUT_SECRET_ACCESS_KEY}" | fnox set R2_SECRET_ACCESS_KEY

echo ""
echo "Done! Cloudflare R2 credentials are encrypted in fnox."
echo "Next step: mise run deploy"
