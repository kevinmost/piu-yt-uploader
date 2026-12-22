#!/usr/bin/env bash
set -euo pipefail

# Bootstraps the Stream Cab Hub deployer service account, enables required GCP
# APIs, idempotently creates the (default) Firestore Native database, grants
# deployer + Cloud Build runtime IAM roles, and configures keyless GitHub
# Actions Workload Identity Federation (no static service account JSON keys).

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

# Ensure an age recipient is configured before encrypting WIF config into fnox.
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
  iamcredentials.googleapis.com \
  sts.googleapis.com \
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

GITHUB_REPO="${HUB_GITHUB_REPO:-${GITHUB_REPO:-}}"
if [ -z "${GITHUB_REPO}" ]; then
  REMOTE_URL="$(git remote get-url origin 2>/dev/null || true)"
  if [ -n "${REMOTE_URL}" ]; then
    GITHUB_REPO="$(printf '%s' "${REMOTE_URL}" | sed -E 's#^(https?://github\.com/|git@github\.com:|ssh://git@github\.com/)##; s#\.git$##')"
  fi
fi
if [ -z "${GITHUB_REPO}" ]; then
  if [ -t 0 ]; then
    read -r -p "GitHub repository (owner/repo) for Workload Identity Federation: " GITHUB_REPO
  else
    echo "ERROR: Could not determine GITHUB_REPO (set HUB_GITHUB_REPO or configure git remote origin)." >&2
    exit 1
  fi
fi
if [ -z "${GITHUB_REPO}" ] || ! printf '%s' "${GITHUB_REPO}" | grep -Eq '^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$'; then
  echo "ERROR: Invalid GitHub repository '${GITHUB_REPO}' (expected owner/repo)." >&2
  exit 1
fi

WIF_POOL="github-actions"
WIF_PROVIDER_ID="github"

echo "==> Ensuring Workload Identity Pool '${WIF_POOL}' exists..."
if gcloud iam workload-identity-pools describe "${WIF_POOL}" \
  --project="${PROJECT_ID}" \
  --location="global" >/dev/null 2>&1; then
  echo "    Workload Identity Pool '${WIF_POOL}' already exists."
else
  gcloud iam workload-identity-pools create "${WIF_POOL}" \
    --project="${PROJECT_ID}" \
    --location="global" \
    --display-name="GitHub Actions"
fi

echo "==> Ensuring OIDC Provider '${WIF_PROVIDER_ID}' exists for ${GITHUB_REPO}..."
if gcloud iam workload-identity-pools providers describe "${WIF_PROVIDER_ID}" \
  --project="${PROJECT_ID}" \
  --location="global" \
  --workload-identity-pool="${WIF_POOL}" >/dev/null 2>&1; then
  echo "    OIDC Provider '${WIF_PROVIDER_ID}' already exists; syncing attribute condition for ${GITHUB_REPO}..."
  gcloud iam workload-identity-pools providers update-oidc "${WIF_PROVIDER_ID}" \
    --project="${PROJECT_ID}" \
    --location="global" \
    --workload-identity-pool="${WIF_POOL}" \
    --issuer-uri="https://token.actions.githubusercontent.com" \
    --attribute-mapping="google.subject=assertion.sub,attribute.actor=assertion.actor,attribute.repository=assertion.repository,attribute.ref=assertion.ref" \
    --attribute-condition="assertion.repository == '${GITHUB_REPO}'"
else
  gcloud iam workload-identity-pools providers create-oidc "${WIF_PROVIDER_ID}" \
    --project="${PROJECT_ID}" \
    --location="global" \
    --workload-identity-pool="${WIF_POOL}" \
    --display-name="GitHub Actions OIDC" \
    --issuer-uri="https://token.actions.githubusercontent.com" \
    --attribute-mapping="google.subject=assertion.sub,attribute.actor=assertion.actor,attribute.repository=assertion.repository,attribute.ref=assertion.ref" \
    --attribute-condition="assertion.repository == '${GITHUB_REPO}'"
fi

PRINCIPAL_SET="principalSet://iam.googleapis.com/projects/${PROJECT_NUM}/locations/global/workloadIdentityPools/${WIF_POOL}/attribute.repository/${GITHUB_REPO}"
echo "==> Allowing ${GITHUB_REPO} to impersonate ${SA_EMAIL} via Workload Identity Federation..."
gcloud iam service-accounts add-iam-policy-binding "${SA_EMAIL}" \
  --project="${PROJECT_ID}" \
  --role="roles/iam.workloadIdentityUser" \
  --member="${PRINCIPAL_SET}" \
  --condition=None \
  --quiet >/dev/null

WIF_PROVIDER="projects/${PROJECT_NUM}/locations/global/workloadIdentityPools/${WIF_POOL}/providers/${WIF_PROVIDER_ID}"

echo "==> Encrypting WIF provider and deployer SA email into fnox..."
printf '%s' "${WIF_PROVIDER}" | fnox set HUB_WIF_PROVIDER
printf '%s' "${SA_EMAIL}" | fnox set HUB_DEPLOYER_SA

echo ""
echo "Done! Keyless Workload Identity Federation configured (no static SA keys created)."
echo "Next steps:"
echo "  1. Ensure HUB_GCP_PROJECT_ID is set with 'fnox set' (and optionally HUB_BASE_URL for a custom domain)."
echo "  2. Configure Cloudflare R2 preview storage with 'mise run fnox:store-r2-credentials'."
echo "  3. Configure shared Google OAuth with 'mise run fnox:store-gcloud-api-credentials'."
echo "  4. Deploy Stream Cab with 'mise run deploy'."
echo "  5. Commit & push fnox.toml so GitHub Actions deploys automatically via OIDC."
