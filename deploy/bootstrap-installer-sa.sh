#!/usr/bin/env bash
set -euo pipefail

# Bootstrap a dedicated GCP deployer service account for hosting cmd/installer,
# mint a JSON key into a temporary 0600 file, encrypt it directly into fnox.toml
# as GOOGLE_APPLICATION_CREDENTIALS (age-encrypted), and remove the temp file.
#
# Run once after signing into hermetic gcloud:
#   mise run gcloud:auth
#   mise run installer:bootstrap-sa

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"

export CLOUDSDK_CONFIG="${CLOUDSDK_CONFIG:-${REPO_ROOT}/.gcloud}"
mkdir -p "${CLOUDSDK_CONFIG}"

trim() {
  local s="$1"
  s="${s#"${s%%[![:space:]]*}"}"
  s="${s%"${s##*[![:space:]]}"}"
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
  echo "       Before minting a service account key, run:" >&2
  echo "         mise run secrets:keygen" >&2
  echo "       Then paste the printed age1... public key into [providers.age].recipients in fnox.toml." >&2
  exit 1
fi

GCP_PROJECT_ID="$(trim "${GCP_PROJECT_ID:-${INSTALLER_GCP_PROJECT_ID:-}}")"
if [[ -z "${GCP_PROJECT_ID}" && -t 0 ]]; then
  default_proj="$(gcloud config get-value project 2>/dev/null || true)"
  if [[ "${default_proj}" == "(unset)" ]]; then default_proj=""; fi
  read -rp "Host GCP Project ID [${default_proj}]: " input_proj
  GCP_PROJECT_ID="$(trim "${input_proj:-${default_proj}}")"
fi
: "${GCP_PROJECT_ID:?Set INSTALLER_GCP_PROJECT_ID (via fnox) or GCP_PROJECT_ID}"

SA_NAME="${DEPLOYER_SA_NAME:-piu-installer-deployer}"
SA_EMAIL="${SA_NAME}@${GCP_PROJECT_ID}.iam.gserviceaccount.com"

echo "=== Enabling required bootstrap APIs on ${GCP_PROJECT_ID} ==="
gcloud services enable \
  iam.googleapis.com \
  cloudresourcemanager.googleapis.com \
  serviceusage.googleapis.com \
  compute.googleapis.com \
  cloudbuild.googleapis.com \
  --project="${GCP_PROJECT_ID}"

echo "=== Ensuring deployer service account ${SA_EMAIL} ==="
if ! gcloud iam service-accounts describe "${SA_EMAIL}" --project="${GCP_PROJECT_ID}" >/dev/null 2>&1; then
  gcloud iam service-accounts create "${SA_NAME}" \
    --display-name="PIU Replay Uploader Installer Deployer" \
    --project="${GCP_PROJECT_ID}"
  echo "Waiting for service account to propagate..."
  sleep 5
  for _ in $(seq 1 10); do
    if gcloud iam service-accounts describe "${SA_EMAIL}" --project="${GCP_PROJECT_ID}" >/dev/null 2>&1; then
      break
    fi
    sleep 2
  done
fi

ROLES=(
  roles/run.admin
  roles/cloudbuild.builds.editor
  roles/artifactregistry.admin
  roles/secretmanager.admin
  roles/serviceusage.serviceUsageAdmin
  roles/storage.admin
  roles/iam.serviceAccountUser
  roles/viewer
)

bind_project_role() {
  local member_sa="$1"
  local role="$2"
  local max_attempts=6
  local attempt=1
  local output=""
  while true; do
    if output="$(gcloud projects add-iam-policy-binding "${GCP_PROJECT_ID}" \
      --member="serviceAccount:${member_sa}" \
      --role="${role}" \
      --condition=None 2>&1)"; then
      return 0
    fi
    if [[ "${attempt}" -lt "${max_attempts}" && "${output}" == *"does not exist"* ]]; then
      echo "Waiting for service account propagation (attempt ${attempt}/${max_attempts})..."
      sleep $((attempt * 2))
      attempt=$((attempt + 1))
      continue
    fi
    echo "${output}" >&2
    return 1
  done
}

echo "=== Granting deployer IAM roles to ${SA_EMAIL} ==="
for role in "${ROLES[@]}"; do
  bind_project_role "${SA_EMAIL}" "${role}"
done

PROJECT_NUM="$(gcloud projects describe "${GCP_PROJECT_ID}" --format='value(projectNumber)')"
COMPUTE_SA="${PROJECT_NUM}-compute@developer.gserviceaccount.com"
CLOUD_BUILD_ROLES=(
  roles/cloudbuild.builds.builder
  roles/storage.objectViewer
  roles/artifactregistry.writer
  roles/logging.logWriter
)
echo "=== Granting Cloud Build execution roles to ${COMPUTE_SA} ==="
for role in "${CLOUD_BUILD_ROLES[@]}"; do
  bind_project_role "${COMPUTE_SA}" "${role}"
done

TMP_KEY=""
cleanup() {
  if [[ -n "${TMP_KEY}" && -f "${TMP_KEY}" ]]; then
    rm -f "${TMP_KEY}"
  fi
}
trap cleanup EXIT

TMP_KEY="$(mktemp)"
chmod 600 "${TMP_KEY}"

echo "=== Minting service account key and encrypting into fnox.toml ==="
gcloud iam service-accounts keys create "${TMP_KEY}" \
  --iam-account="${SA_EMAIL}" \
  --project="${GCP_PROJECT_ID}"

(cd "${REPO_ROOT}" && fnox set GOOGLE_APPLICATION_CREDENTIALS --from-file "${TMP_KEY}")

echo ""
echo "Done! Temporary key file deleted."
echo "GOOGLE_APPLICATION_CREDENTIALS is now age-encrypted in fnox.toml."
