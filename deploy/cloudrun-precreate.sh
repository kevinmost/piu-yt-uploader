#!/usr/bin/env bash
set -euo pipefail

# Precreate hook for the "Run on Google Cloud" button (app.json).
# Idempotently enables required GCP APIs, provisions Firestore, the
# auto-expiring GCS preview bucket, the Artifact Registry remote repository
# mirroring ghcr.io, stores OAuth + encryption + auto-update secrets in Secret
# Manager, and grants least-privilege runtime IAM bindings to Cloud Run.

GCP_PROJECT_ID="${GOOGLE_CLOUD_PROJECT:?GOOGLE_CLOUD_PROJECT must be set}"
GCP_REGION="${GOOGLE_CLOUD_REGION:-us-central1}"
GCS_BUCKET="${GCS_BUCKET:-${GCP_PROJECT_ID}-piu-previews}"
GHCR_AR_REPO="${GHCR_AR_REPO:-ghcr}"

: "${GOOGLE_CLIENT_ID:?GOOGLE_CLIENT_ID is required}"
: "${GOOGLE_CLIENT_SECRET:?GOOGLE_CLIENT_SECRET is required}"

echo "=== Enabling required GCP APIs on ${GCP_PROJECT_ID} ==="
gcloud services enable \
  run.googleapis.com \
  cloudbuild.googleapis.com \
  artifactregistry.googleapis.com \
  cloudscheduler.googleapis.com \
  firestore.googleapis.com \
  storage.googleapis.com \
  secretmanager.googleapis.com \
  youtube.googleapis.com \
  --project="${GCP_PROJECT_ID}"

echo "=== Ensuring Firestore Native database exists (${GCP_REGION}) ==="
if ! gcloud firestore databases describe --database="(default)" --project="${GCP_PROJECT_ID}" >/dev/null 2>&1; then
  gcloud firestore databases create \
    --database="(default)" \
    --location="${GCP_REGION}" \
    --type=firestore-native \
    --project="${GCP_PROJECT_ID}"
fi

echo "=== Ensuring Artifact Registry remote repo '${GHCR_AR_REPO}' -> https://ghcr.io ==="
if ! gcloud artifacts repositories describe "${GHCR_AR_REPO}" \
  --location="${GCP_REGION}" \
  --project="${GCP_PROJECT_ID}" >/dev/null 2>&1; then
  gcloud artifacts repositories create "${GHCR_AR_REPO}" \
    --repository-format=docker \
    --mode=remote-repository \
    --remote-docker-repo=https://ghcr.io \
    --location="${GCP_REGION}" \
    --project="${GCP_PROJECT_ID}"
fi

echo "=== Ensuring GCS bucket gs://${GCS_BUCKET} exists with 2-day auto-expiry ==="
if ! gcloud storage buckets describe "gs://${GCS_BUCKET}" --project="${GCP_PROJECT_ID}" >/dev/null 2>&1; then
  gcloud storage buckets create "gs://${GCS_BUCKET}" \
    --location="${GCP_REGION}" \
    --uniform-bucket-level-access \
    --project="${GCP_PROJECT_ID}"
fi

LIFECYCLE_JSON="$(mktemp)"
trap 'rm -f "${LIFECYCLE_JSON}"' EXIT
cat > "${LIFECYCLE_JSON}" <<'EOF'
{
  "rule": [
    {
      "action": {"type": "Delete"},
      "condition": {"age": 2}
    }
  ]
}
EOF
gcloud storage buckets update "gs://${GCS_BUCKET}" \
  --lifecycle-file="${LIFECYCLE_JSON}" \
  --project="${GCP_PROJECT_ID}"

upsert_secret() {
  local name="$1"
  local value="$2"
  if ! gcloud secrets describe "${name}" --project="${GCP_PROJECT_ID}" >/dev/null 2>&1; then
    gcloud secrets create "${name}" --replication-policy="automatic" --project="${GCP_PROJECT_ID}"
  fi
  printf '%s' "${value}" | gcloud secrets versions add "${name}" --data-file=- --project="${GCP_PROJECT_ID}" >/dev/null
}

echo "=== Storing OAuth, encryption & auto-update secrets in Secret Manager ==="
upsert_secret "piu-google-client-id" "${GOOGLE_CLIENT_ID}"
upsert_secret "piu-google-client-secret" "${GOOGLE_CLIENT_SECRET}"

if ! gcloud secrets describe "piu-token-encryption-key" --project="${GCP_PROJECT_ID}" >/dev/null 2>&1; then
  ENC_KEY="$(openssl rand -hex 32)"
  upsert_secret "piu-token-encryption-key" "${ENC_KEY}"
fi

if ! gcloud secrets describe "piu-auto-update-secret" --project="${GCP_PROJECT_ID}" >/dev/null 2>&1; then
  UPD_SECRET="$(openssl rand -hex 32)"
  upsert_secret "piu-auto-update-secret" "${UPD_SECRET}"
fi

# Grant default Cloud Run compute service account access to secrets, Firestore, GCS,
# Artifact Registry (GHCR mirror), and self-service updates via Cloud Run Admin API.
PROJECT_NUM="$(gcloud projects describe "${GCP_PROJECT_ID}" --format='value(projectNumber)')"
RUN_SA="${PROJECT_NUM}-compute@developer.gserviceaccount.com"
for sec in piu-google-client-id piu-google-client-secret piu-token-encryption-key piu-auto-update-secret; do
  gcloud secrets add-iam-policy-binding "${sec}" \
    --member="serviceAccount:${RUN_SA}" \
    --role="roles/secretmanager.secretAccessor" \
    --project="${GCP_PROJECT_ID}" >/dev/null
done
gcloud projects add-iam-policy-binding "${GCP_PROJECT_ID}" \
  --member="serviceAccount:${RUN_SA}" \
  --role="roles/datastore.user" >/dev/null
gcloud storage buckets add-iam-policy-binding "gs://${GCS_BUCKET}" \
  --member="serviceAccount:${RUN_SA}" \
  --role="roles/storage.objectAdmin" >/dev/null
gcloud artifacts repositories add-iam-policy-binding "${GHCR_AR_REPO}" \
  --location="${GCP_REGION}" \
  --member="serviceAccount:${RUN_SA}" \
  --role="roles/artifactregistry.reader" \
  --project="${GCP_PROJECT_ID}" >/dev/null
gcloud projects add-iam-policy-binding "${GCP_PROJECT_ID}" \
  --member="serviceAccount:${RUN_SA}" \
  --role="roles/run.developer" >/dev/null
gcloud iam service-accounts add-iam-policy-binding "${RUN_SA}" \
  --member="serviceAccount:${RUN_SA}" \
  --role="roles/iam.serviceAccountUser" \
  --project="${GCP_PROJECT_ID}" >/dev/null

echo "=== Precreate complete ==="
