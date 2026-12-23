export type ArcadeMode = "" | "player" | "admin";

export interface HubPageConfig {
  base_url: string;
  host: string;
  github_repo: string;
  version: string;
  slug: string;
  name: string;
  mode: ArcadeMode;
}

export interface RecentArcade {
  slug: string;
  name: string;
  lastVisited?: number;
}

export interface DirectoryEntry {
  slug: string;
  name: string;
}

export interface PlatformUser {
  email: string;
  name: string;
  picture: string;
}

export interface PlatformArcadeSummary {
  slug: string;
  name: string;
  timezone: string;
  title_prefix: string;
  has_custom_oauth: boolean;
  created_at?: string;
}

export interface PlatformMeResponse {
  authenticated: boolean;
  oauth_configured: boolean;
  user?: PlatformUser;
  is_super_admin: boolean;
  can_create_arcade: boolean;
  my_arcades: PlatformArcadeSummary[];
  approved_creators?: string[];
  all_arcades?: PlatformArcadeSummary[];
}

export interface SlugCheckResponse {
  available: boolean;
  error?: string;
}

export interface CreateArcadeRequest {
  name: string;
  slug: string;
  timezone: string;
  title_prefix: string;
  admin_emails: string[];
}

export interface CreateArcadeResponse {
  arcade: PlatformArcadeSummary;
}

export interface ApprovedCreatorsResponse {
  approved_creators: string[];
}

export interface ArcadeInfo {
  slug: string;
  name: string;
  timezone: string;
  title_prefix: string;
  has_custom_oauth: boolean;
}

export interface UserProfile {
  name: string;
  email: string;
  picture: string;
  is_global_admin: boolean;
  is_any_cab_admin: boolean;
  youtube_connected: boolean;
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
  arcade: ArcadeInfo;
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
  status_detail?: string;
  result_replay_id?: string;
  error_message?: string;
  created_at: string;
  updated_at: string;
  expires_at: string;
}

export interface AdminArcadeSettings {
  slug: string;
  name: string;
  owner_emails: string[];
  admin_emails: string[];
  timezone: string;
  title_prefix: string;
  has_custom_oauth: boolean;
  oauth_client_id: string;
  callback_url: string;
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
  arcade: AdminArcadeSettings;
  is_arcade_admin: boolean;
  server_version: string;
  desired_daemon_version: string;
  public_url: string;
  cabs: AdminCabSummary[];
  recent_users: AdminUserSummary[];
}

export interface UpdateArcadeSettingsRequest {
  name: string;
  admin_emails: string[];
  timezone: string;
  title_prefix: string;
  oauth_client_id?: string;
  oauth_client_secret?: string;
  oauth_json?: string;
  clear_custom_oauth?: boolean;
}

export interface UpdateArcadeSettingsResponse {
  arcade: AdminArcadeSettings;
}

export interface CreateCabResponse {
  cab: {
    id: string;
    name: string;
  };
  cab_token?: string;
  daemon_token?: string;
}

export interface RotateTokenResponse {
  cab_token?: string;
  daemon_token?: string;
}
