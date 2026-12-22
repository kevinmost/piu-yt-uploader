#!/usr/bin/env bash
set -euo pipefail

# Bootstraps the Stream Cab Hub deployer service account, enables required GCP
# APIs, idempotently creates the (default) Firestore Native database, grants
# deployer + Cloud Build runtime IAM roles, and stores the SA JSON key
# encrypted inside fnox.toml.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
cd "${REPO_ROOT}"

export CLOUDSDK_CONFIG="${CLOUDSDK_CONFIG:-${REPO_ROOT}/.gcloud}"
export CLOUDSDK_COMPONENT_MANAGER_DISABLE_UPDATE_CHECK="true"

# Ensure an age recipient is configured before minting a service account key.
has_recipient=false
for cfg in fnox.toml fnox.local.toml; do
  if [ -f "${cfg}" ] && python3 -c '
import sys, tomllib
with open(sys.argv[1], "rb") as f:
    data = tomllib.load(f)
recipients = data.get("providers", {}).get("age", {}).get("recipients", [])
sys.exit(0 if recipients else 1)
' "${cfg}" 2>/dev/null; then
    has_recipient=true
    break
  fi
done

if [ "${has_recipient}" != "true" ]; then
  echo "ERROR: No age recipient found in fnox.toml or fnox.local.toml." >&2
  echo "       Run 'mise run secrets:keygen', add the printed age1... public key" >&2
  echo "       to [providers.age].recipients in fnox.toml, and re-run this script." >&2
  exit 1
fi

PROJECT_ID="${HUB_GCP_PROJECT_ID:-}"
if [ -z "${PROJECT_ID}" ]; then
  if [ -t 0 ]; then
    read -r -p "Host GCP Project ID for Stream Cab Hub: " PROJECT_ID
  else
    echo "ERROR: HUB_GCP_PROJECT_ID is required in non-interactive mode." >&2
    exit 1
  fi
fi
if [ -z "${PROJECT_ID}" ]; then
  echo "ERROR: Host GCP Project ID cannot be empty." >&2
  exit 1
fi

REGION="${HUB_GCP_REGION:-us-central1}"
SA_NAME="${HUB_DEPLOYER_SA_NAME:-stream-cab-hub-deployer}"
SA_EMAIL="${SA_NAME}@${PROJECT_ID}.iam.gserviceaccount.com"

# Require an interactive user account (not already overridden with a deployer SA) if unset.
ACTIVE_ACCOUNT="$(gcloud auth list --filter=status:ACTIVE --format='value(account)' 2>/dev/null || true)"
if [ -z "${ACTIVE_ACCOUNT}" ]; then
  echo "ERROR: No active gcloud account found in ${CLOUDSDK_CONFIG}." >&2
  echo "       Run 'mise run gcloud:auth' first." >&2
  exit 1
fi

echo "==> Using GCP project: ${PROJECT_ID} (region: ${REGION})"
echo "==> Active gcloud account: ${ACTIVE_ACCOUNT}"

echo "==> Enabling required APIs..."
gcloud services enable \
  iam.googleapis.com \
  cloudresourcemanager.googleapis.com \
  serviceusage.googleapis.com \
  compute.googleapis.com \
  cloudbuild.googleapis.com \
  firestore.googleapis.com \
  --project="${PROJECT_ID}"

echo "==> Ensuring (default) Firestore Native database exists in ${REGION}..."
if gcloud firestore databases describe --database="(default)" --project="${PROJECT_ID}" >/dev/null 2>&1; then
  echo "    Firestore (default) database already exists."
else
  gcloud firestore databases create \
    --database="(default)" \
    --location="${REGION}" \
    --type=firestore-native \
    --project="${PROJECT_ID}"
fi

PROJECT_NUM="$(gcloud projects describe "${PROJECT_ID}" --format='value(projectNumber)')"
COMPUTE_SA="${PROJECT_NUM}-compute@developer.gserviceaccount.com"

echo "==> Ensuring deployer service account exists: ${SA_EMAIL}"
if gcloud iam service-accounts describe "${SA_EMAIL}" --project="${PROJECT_ID}" >/dev/null 2>&1; then
  echo "    Service account already exists."
else
  gcloud iam service-accounts create "${SA_NAME}" \
    --display-name="Stream Cab Hub Deployer" \
    --project="${PROJECT_ID}"
  echo "    Waiting for service account propagation..."
  for i in $(seq 1 12); do
    if gcloud iam service-accounts describe "${SA_EMAIL}" --project="${PROJECT_ID}" >/dev/null 2>&1; then
      break
    fi
    sleep 5
  done
fi

grant_role_with_retry() {
  local member="$1"
  local role="$2"
  local attempt=1
  local max_attempts=6
  while true; do
    local output
    if output="$(gcloud projects add-iam-policy-binding "${PROJECT_ID}" \
      --member="${member}" \
      --role="${role}" \
      --condition=None \
      --quiet 2>&1)"; then
      echo "    Granted ${role} to ${member}"
      return 0
    fi
    if echo "${output}" | grep -qi "does not exist" && [ "${attempt}" -lt "${max_attempts}" ]; then
      echo "    Waiting for principal propagation before retrying ${role} (attempt ${attempt}/${max_attempts})..."
      sleep 5
      attempt=$((attempt + 1))
      continue
    fi
    echo "ERROR: Failed to grant ${role} to ${member}:" >&2
    echo "${output}" >&2
    return 1
  done
}

echo "==> Granting deployer IAM roles to ${SA_EMAIL}..."
DEPLOYER_ROLES=(
  "roles/run.admin"
  "roles/cloudbuild.builds.editor"
  "roles/artifactregistry.admin"
  "roles/secretmanager.admin"
  "roles/serviceusage.serviceUsageAdmin"
  "roles/storage.admin"
  "roles/iam.serviceAccountUser"
  "roles/viewer"
)
for role in "${DEPLOYER_ROLES[@]}"; do
  grant_role_with_retry "serviceAccount:${SA_EMAIL}" "${role}"
done

echo "==> Granting Cloud Build / runtime IAM roles to ${COMPUTE_SA}..."
COMPUTE_ROLES=(
  "roles/cloudbuild.builds.builder"
  "roles/storage.objectViewer"
  "roles/artifactregistry.writer"
  "roles/logging.logWriter"
  "roles/datastore.user"
)
for role in "${COMPUTE_ROLES[@]}"; do
  grant_role_with_retry "serviceAccount:${COMPUTE_SA}" "${role}"
done

TMP_KEY="$(mktemp)"
cleanup() {
  rm -f "${TMP_KEY}"
}
trap cleanup EXIT
chmod 600 "${TMP_KEY}"

echo "==> Creating temporary service account key and encrypting into fnox..."
gcloud iam service-accounts keys create "${TMP_KEY}" \
  --iam-account="${SA_EMAIL}" \
  --project="${PROJECT_ID}" \
  --quiet

fnox set GOOGLE_APPLICATION_CREDENTIALS --from-file "${TMP_KEY}"

echo ""
echo "Done! Deployer SA key encrypted into fnox (temporary file deleted)."
echo "Next steps:"
echo "  1. Set HUB_GCP_PROJECT_ID, HUB_USERS_BASE_URL, and HUB_ADMIN_BASE_URL with 'fnox set'."
echo "  2. Configure Hub Google OAuth with 'mise run fnox:store-gcloud-api-credentials'."
echo "  3. Deploy the Hub with 'mise run hub:deploy'."
