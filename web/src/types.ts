export type ArcadeMode = "" | "player" | "admin";

export interface HubArcadeMeta {
  api_base: string;
  arcade_slug: string;
  arcade_name: string;
  mode: ArcadeMode;
  users_base_url: string;
  admin_base_url: string;
}

export interface HubPageConfig {
  users_base_url: string;
  admin_base_url: string;
  users_host: string;
  admin_host: string;
  single_host: boolean;
  github_repo: string;
  default_region: string;
  version: string;
}

export interface RecentArcade {
  slug: string;
  name: string;
  api_url: string;
  lastVisited?: number;
}

export interface UserProfile {
  name: string;
  email: string;
  picture: string;
  is_admin: boolean;
  is_global_admin: boolean;
  needs_reconnect: boolean;
}

export interface CabView {
  id: string;
  name: string;
  online: boolean;
  obs_connected: boolean;
  replay_buffer_active: boolean;
  last_seen_at: string;
  can_trigger: boolean;
  can_admin: boolean;
}

export interface ReplayItem {
  id: string;
  cab_id: string;
  filename: string;
  size_bytes: number;
  duration_sec: number;
  recorded_at: string;
  has_thumb: boolean;
  has_timelapse: boolean;
  created_at: string;
  thumb_url?: string;
  timelapse_url?: string;
}

export type JobStatus = "queued" | "trimming" | "uploading" | "done" | "failed";

export interface JobItem {
  id: string;
  cab_id: string;
  cab_name?: string;
  replay_id: string;
  user_sub: string;
  user_email?: string;
  title: string;
  status: JobStatus;
  status_detail: string;
  bytes_uploaded: number;
  bytes_total: number;
  trimmed: boolean;
  duration_sec: number;
  youtube_video_id?: string;
  error_code?: string;
  error_message?: string;
  can_retry: boolean;
  created_at: string;
  updated_at: string;
}

export interface MeResponse {
  authenticated: boolean;
  oauth_configured: boolean;
  user?: UserProfile;
  cabs?: CabView[];
  jobs?: JobItem[];
}

export interface CabReplaysResponse {
  cab: CabView;
  replays: ReplayItem[];
}

export type CommandStatusValue = "pending" | "running" | "done" | "failed";

export interface CommandStatus {
  id: string;
  cab_id: string;
  type: string;
  requested_by: string;
  status: CommandStatusValue;
  result_replay_id?: string;
  error_message?: string;
  created_at: string;
  updated_at: string;
  expires_at: string;
}

export interface AdminCabSummary {
  id: string;
  name: string;
  allowed_emails: string[];
  trigger_emails: string[];
  admin_emails: string[];
  online: boolean;
  obs_connected: boolean;
  replay_buffer_active: boolean;
  obs_version?: string;
  daemon_version?: string;
  last_seen_at: string;
  recent_replays_count: number;
  can_delete: boolean;
}

export interface AdminUserSummary {
  google_sub: string;
  email: string;
  name: string;
  picture: string;
  created_at: string;
  updated_at: string;
}

export interface AdminOverviewResponse {
  is_global_admin: boolean;
  server_version: string;
  desired_daemon_version: string;
  release_repo: string;
  can_self_update: boolean;
  cabs: AdminCabSummary[];
  recent_users: AdminUserSummary[];
}

export interface ServerVersionResponse {
  server_version: string;
  desired_daemon_version: string;
  latest_version: string;
  update_available: boolean;
  can_self_update: boolean;
  release_repo: string;
  check_error?: string;
}

export interface ServerUpdateResponse {
  ok: boolean;
  updated: boolean;
  from_version: string;
  to_version: string;
  image?: string;
}

export interface CreateCabResponse {
  cab: {
    id: string;
    name: string;
  };
  cab_token: string;
}

export interface RotateTokenResponse {
  cab_token: string;
}

export interface HubMeResponse {
  authenticated: boolean;
  oauth_configured: boolean;
  default_region?: string;
  github_repo?: string;
  version?: string;
  users_base_url?: string;
  admin_base_url?: string;
  single_host?: boolean;
  email?: string;
  name?: string;
  picture?: string;
  expires_at?: string;
  deploying?: boolean;
  last_deploy?: DeployResult;
}

export interface ProjectSummary {
  project_id: string;
  project_number: string;
  name: string;
}

export interface BillingStatus {
  project_id: string;
  billing_enabled: boolean | null;
  message?: string;
}

export interface DirectoryCheckResponse {
  available: boolean;
  owned_by_you: boolean;
  error?: string;
}

export interface PublicArcadeEntry {
  slug: string;
  name: string;
  api_url: string;
}

export interface DirectoryRegisterResponse {
  slug: string;
  name: string;
  api_url: string;
  player_url: string;
  admin_url: string;
}

export interface DeployRequest {
  slug: string;
  arcade_name: string;
  project_id: string;
  region: string;
  service_name: string;
  admin_emails: string;
  timezone: string;
  title_prefix: string;
  auto_update: boolean;
  release_tag?: string;
}

export interface DeployProgressEvent {
  step: string;
  status: "running" | "done" | "warning" | "error";
  message: string;
}

export interface DeployResult {
  slug?: string;
  arcade_name?: string;
  player_url?: string;
  admin_url?: string;
  project_id: string;
  project_number: string;
  region: string;
  service_name: string;
  service_url: string;
  public_url: string;
  release_tag: string;
  auto_update: boolean;
  scheduler_job: string;
  oauth_ready: boolean;
  callback_url: string;
  consent_url: string;
  create_oauth_url: string;
}

export interface ConfigureOAuthRequest {
  project_id: string;
  region: string;
  service_name: string;
  public_url: string;
  oauth_json?: string;
  client_id?: string;
  client_secret?: string;
}
